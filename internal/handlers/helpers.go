package handlers

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"

	"github.com/shridarpatil/whatomate/internal/audit"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/schedule"
)

// errEnvelopeSent is a sentinel returned by helpers after they have already
// written an error envelope to the response. Callers should return nil to the framework.
var errEnvelopeSent = errors.New("error envelope sent")

// errAuditWrite marks a failed audit-log write inside a change's transaction.
// The change rolls back with it (SEC-34); handlers that map service errors to
// 4xx responses check for it first so a failed audit write reads as a server
// error rather than as a problem with the request.
var errAuditWrite = errors.New("audit log write failed")

// parsePathUUID extracts a UUID from a path parameter. On failure, it sends a
// 400 error envelope and returns uuid.Nil plus an error.
func parsePathUUID(r *fastglue.Request, param, label string) (uuid.UUID, error) {
	idStr, _ := r.RequestCtx.UserValue(param).(string)
	id, err := uuid.Parse(idStr)
	if err != nil {
		_ = r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid "+label+" ID", nil, "")
		return uuid.Nil, errEnvelopeSent
	}
	return id, nil
}

// Pagination holds parsed pagination parameters.
type Pagination struct {
	Page   int
	Limit  int
	Offset int
}

// Apply adds Offset and Limit to a GORM query.
func (pg Pagination) Apply(query *gorm.DB) *gorm.DB {
	return query.Offset(pg.Offset).Limit(pg.Limit)
}

// parsePagination extracts page-based pagination from query params with
// default limit=50 and max limit=100.
func parsePagination(r *fastglue.Request) Pagination {
	return parsePaginationWithDefaults(r, 50, 100)
}

// parsePaginationWithDefaults extracts page-based pagination with custom defaults.
func parsePaginationWithDefaults(r *fastglue.Request, defaultLimit, maxLimit int) Pagination {
	page, _ := strconv.Atoi(string(r.RequestCtx.QueryArgs().Peek("page")))
	limit, _ := strconv.Atoi(string(r.RequestCtx.QueryArgs().Peek("limit")))

	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > maxLimit {
		limit = defaultLimit
	}
	return Pagination{
		Page:   page,
		Limit:  limit,
		Offset: (page - 1) * limit,
	}
}

// dateRange reads two query parameters as an inclusive range of the
// organization's calendar days (review COR-12, DUP-10).
//
// Either end may be absent (nil). A bare date covers the whole of that day in
// the organization's zone; a full timestamp is used as the instant it names.
// An unreadable end returns schedule.ErrInvalidFrom or schedule.ErrInvalidTo,
// whose text is fit to send back to the client.
func (a *App) dateRange(r *fastglue.Request, orgID uuid.UUID, fromKey, toKey string) (from, to *time.Time, err error) {
	args := r.RequestCtx.QueryArgs()
	return schedule.DateRange(string(args.Peek(fromKey)), string(args.Peek(toKey)), a.OrgLocation(orgID))
}

// requiredDateRange resolves a range whose two ends the caller has already
// checked are present. It returns the instants, or a message for a 400.
func requiredDateRange(fromStr, toStr string, loc *time.Location) (start, end time.Time, errMsg string) {
	from, to, err := schedule.DateRange(fromStr, toStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err.Error()
	}
	if from == nil {
		return time.Time{}, time.Time{}, schedule.ErrInvalidFrom.Error()
	}
	if to == nil {
		return time.Time{}, time.Time{}, schedule.ErrInvalidTo.Error()
	}
	return *from, *to, ""
}

// findByIDAndOrg fetches a single record scoped by ID and organization.
// Sends a 404 error envelope on failure and returns the error.
func findByIDAndOrg[T any](db *gorm.DB, r *fastglue.Request, id, orgID uuid.UUID, label string) (*T, error) {
	var model T
	if err := db.Where("id = ? AND organization_id = ?", id, orgID).First(&model).Error; err != nil {
		_ = r.SendErrorEnvelope(fasthttp.StatusNotFound, label+" not found", nil, "")
		return nil, errEnvelopeSent
	}
	return &model, nil
}

// logAuditSummary records an audit-log entry for work that has no single
// transaction to join: a summary of many changes that each committed on their
// own, by design, so one bad row does not undo the rest. The contact import is
// the one caller — it applies every row in its own transaction and then
// records what the import did as a whole.
//
// Anything that changes data in one transaction uses logAuditTx inside it
// instead (SEC-34). A failure here cannot be rolled back with the change, so
// it is logged at error level with the resource it describes.
func (a *App) logAuditSummary(orgID, userID uuid.UUID, resourceType string, resourceID uuid.UUID, action models.AuditAction, oldData, newData any, extraChanges ...map[string]any) {
	if err := a.logAuditTx(a.DB, orgID, userID, resourceType, resourceID, action, oldData, newData, extraChanges...); err != nil {
		a.Log.Error("Audit log write failed; the changes it summarises were made without it",
			"error", err, "organization_id", orgID, "user_id", userID,
			"resource_type", resourceType, "resource_id", resourceID, "action", action)
	}
}

// logAuditTx records an audit-log entry in the transaction that makes the
// change, so the two commit or roll back together (SEC-34). Its error should
// be returned from the transaction: a change that cannot be audited is not
// made.
func (a *App) logAuditTx(tx *gorm.DB, orgID, userID uuid.UUID, resourceType string, resourceID uuid.UUID, action models.AuditAction, oldData, newData any, extraChanges ...map[string]any) error {
	if err := audit.Write(tx, orgID, userID, audit.GetUserName(tx, userID), resourceType, resourceID, action, oldData, newData, extraChanges...); err != nil {
		return fmt.Errorf("%w for %s %s: %w", errAuditWrite, resourceType, resourceID, err)
	}
	return nil
}

// sendAuditFailure answers a request whose change was rolled back because its
// audit row could not be written (SEC-34). Handlers whose other failures are
// the caller's fault (4xx) check errors.Is(err, errAuditWrite) and send this
// instead, so a server-side failure is not reported as a bad request.
func (a *App) sendAuditFailure(r *fastglue.Request, err error, msg string) error {
	a.Log.Error(msg, "error", err)
	return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, msg, nil, "")
}

// listEnvelope builds the standard paginated list response payload used across
// list handlers: {<key>: items, total, page, limit}.
func listEnvelope(key string, items, total any, pg Pagination) map[string]any {
	return map[string]any{
		key:     items,
		"total": total,
		"page":  pg.Page,
		"limit": pg.Limit,
	}
}

// boolParam reads a query parameter as a flag.
//
// Accepts the spellings a browser and a curl user each reach for first —
// "?peek=1", "?peek=true" and the bare "?peek" — because a flag that silently
// means false when spelled the other way is worse than no flag.
func boolParam(r *fastglue.Request, name string) bool {
	args := r.RequestCtx.QueryArgs()
	if !args.Has(name) {
		return false
	}
	switch strings.ToLower(string(args.Peek(name))) {
	case "", "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
