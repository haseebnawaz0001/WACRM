package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/deals"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// Deals returns the deal service.
func (a *App) Deals() *deals.Service { return deals.New(a.DB) }

// DealResponse is the API shape of a deal.
type DealResponse struct {
	ID                string     `json:"id"`
	PipelineID        string     `json:"pipeline_id"`
	StageID           string     `json:"stage_id"`
	StageName         string     `json:"stage_name,omitempty"`
	ContactID         string     `json:"contact_id"`
	ContactName       string     `json:"contact_name,omitempty"`
	ContactPhone      string     `json:"contact_phone,omitempty"`
	ConversationID    string     `json:"conversation_id,omitempty"`
	Title             string     `json:"title"`
	Value             float64    `json:"value"`
	Currency          string     `json:"currency"`
	OwnerID           string     `json:"owner_id,omitempty"`
	ExpectedCloseDate *time.Time `json:"expected_close_date,omitempty"`
	Status            string     `json:"status"`
	LostReason        string     `json:"lost_reason,omitempty"`
	StageEnteredAt    time.Time  `json:"stage_entered_at"`
	BoardPosition     string     `json:"board_position"`
	ClosedAt          *time.Time `json:"closed_at,omitempty"`
	// Rotting is computed on read, never stored: a stored flag is wrong from
	// the moment a card goes stale until the next job tick.
	Rotting   bool      `json:"rotting"`
	CreatedAt time.Time `json:"created_at"`
}

// toDealResponse needs the org so it can apply phone masking: the deals list
// showed full phone numbers to organizations that had masking on (plan 10, S9).
func (a *App) toDealResponse(orgID uuid.UUID, d models.Deal) DealResponse {
	out := DealResponse{
		ID:                d.ID.String(),
		PipelineID:        d.PipelineID.String(),
		StageID:           d.StageID.String(),
		ContactID:         d.ContactID.String(),
		Title:             d.Title,
		Value:             d.Value,
		Currency:          d.Currency,
		ExpectedCloseDate: d.ExpectedCloseDate,
		Status:            d.Status,
		LostReason:        d.LostReason,
		StageEnteredAt:    d.StageEnteredAt,
		BoardPosition:     d.BoardPosition,
		ClosedAt:          d.ClosedAt,
		CreatedAt:         d.CreatedAt,
	}
	if d.OwnerID != nil {
		out.OwnerID = d.OwnerID.String()
	}
	if d.ConversationID != nil {
		out.ConversationID = d.ConversationID.String()
	}
	if d.Contact != nil {
		out.ContactName = d.Contact.ProfileName
		out.ContactPhone = a.maskPhone(orgID, d.Contact.PhoneNumber)
	}
	if d.Stage != nil {
		out.StageName = d.Stage.Name
		out.Rotting = d.IsRotting(*d.Stage, time.Now().UTC())
	}
	return out
}

// dealScope restricts a query to the deals the caller may see.
func (a *App) dealScope(orgID, userID uuid.UUID) func(*gorm.DB) *gorm.DB {
	return deals.VisibleTo(userID, a.HasPermission(userID, models.ResourceContacts, models.ActionRead, orgID))
}

// visibleDeal answers 404 unless the caller may see this deal, by the same
// rule as the board and the list (plan 10, S9).
//
// Every by-id route looked the deal up by organization alone, so an agent the
// board hides a deal from could still open it, edit it, move it, delete it or
// read its history by putting its id in the URL.
func (a *App) visibleDeal(r *fastglue.Request, orgID, userID, dealID uuid.UUID) bool {
	query := a.DB.Model(&models.Deal{}).
		Where("deals.id = ? AND deals.organization_id = ?", dealID, orgID)
	if scope := a.dealScope(orgID, userID); scope != nil {
		query = scope(query)
	}
	var found int64
	if err := query.Count(&found).Error; err != nil || found == 0 {
		_ = r.SendErrorEnvelope(fasthttp.StatusNotFound, "Deal not found", nil, "")
		return false
	}
	return true
}

// broadcastDeal tells open boards that a card changed.
//
// The payload is ids and positions, not the deal: boards are shared and a
// viewer who cannot see this deal must not learn its title from a broadcast.
// Clients refetch what they are allowed to read.
func (a *App) broadcastDeal(orgID uuid.UUID, deal *models.Deal) {
	if a.WSHub == nil || deal == nil {
		return
	}
	msg := websocket.WSMessage{
		Type: websocket.TypeDealUpdated,
		Payload: map[string]any{
			"deal_id":        deal.ID.String(),
			"pipeline_id":    deal.PipelineID.String(),
			"stage_id":       deal.StageID.String(),
			"board_position": deal.BoardPosition,
			"status":         deal.Status,
		},
	}

	// The board watching this pipeline, and the organization at large.
	//
	// The topic is what an open board subscribes to (plan 10, S10), so a card
	// moved by a colleague lands without a reload. The org-wide send stays for
	// clients that predate topics — a board that hears about the move twice
	// refetches twice, which is cheap; one that never hears is stale.
	a.WSHub.BroadcastToTopic(orgID, websocket.BoardTopic(deal.PipelineID.String()), msg)
	a.WSHub.BroadcastToOrg(orgID, msg)
}

// ListDeals returns deals for the list/table view.
func (a *App) ListDeals(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}

	args := r.RequestCtx.QueryArgs()
	opts := deals.ListOpts{Status: strings.ToLower(string(args.Peek("status")))}
	if id, ok := optionalUUIDArg(args, "pipeline_id"); ok {
		opts.PipelineID = id
	}
	if id, ok := optionalUUIDArg(args, "contact_id"); ok {
		opts.ContactID = id
	}
	if id, ok := optionalUUIDArg(args, "owner_id"); ok {
		opts.OwnerID = id
	}
	opts.Scope = a.dealScope(orgID, userID)

	rows, err := a.Deals().List(context.Background(), orgID, opts)
	if err != nil {
		a.Log.Error("Failed to list deals", "error", err, "org_id", orgID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load deals", nil, "")
	}

	items := make([]DealResponse, 0, len(rows))
	for _, row := range rows {
		items = append(items, a.toDealResponse(orgID, row))
	}
	return r.SendEnvelope(map[string]any{"deals": items, "total": len(items)})
}

type createDealRequest struct {
	ContactID         string     `json:"contact_id"`
	PipelineID        string     `json:"pipeline_id"`
	StageID           string     `json:"stage_id"`
	ConversationID    string     `json:"conversation_id"`
	Title             string     `json:"title"`
	Value             float64    `json:"value"`
	Currency          string     `json:"currency"`
	OwnerID           string     `json:"owner_id"`
	ExpectedCloseDate *time.Time `json:"expected_close_date"`
}

// CreateDeal adds an opportunity.
func (a *App) CreateDeal(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionWrite)
	if err != nil {
		return err
	}

	var req createDealRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	contactID, err := uuid.Parse(req.ContactID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact id", nil, "")
	}
	// A contact the caller cannot open gets the answer a contact that does
	// not exist gets; anything else confirms it is there.
	if !a.canSeeContact(orgID, userID, contactID) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Contact not found", nil, "")
	}

	in := deals.CreateInput{
		OrgID:     orgID,
		ContactID: contactID,
		Title:     strings.TrimSpace(req.Title),
		Value:     req.Value,
		Currency:  strings.ToUpper(req.Currency),
		CreatedBy: &userID,
	}
	if parsed, parseErr := uuid.Parse(req.PipelineID); parseErr == nil {
		in.PipelineID = &parsed
	}
	if parsed, parseErr := uuid.Parse(req.StageID); parseErr == nil {
		in.StageID = &parsed
	}
	if parsed, parseErr := uuid.Parse(req.OwnerID); parseErr == nil {
		in.OwnerID = &parsed
	}
	if parsed, parseErr := uuid.Parse(req.ConversationID); parseErr == nil {
		in.ConversationID = &parsed
	}
	in.ExpectedCloseDate = req.ExpectedCloseDate

	var deal *models.Deal
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if deal, err = deals.New(tx).Create(context.Background(), in); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourceDeals, deal.ID, models.AuditActionCreated, nil,
			map[string]any{"title": deal.Title, "value": deal.Value, "stage_id": deal.StageID})
	})
	if err != nil {
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to create deal")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	a.broadcastDeal(orgID, deal)
	return r.SendEnvelope(map[string]any{"deal": a.toDealResponse(orgID, *deal)})
}

// GetDeal returns one deal.
func (a *App) GetDeal(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}
	dealID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid deal id", nil, "")
	}
	if !a.visibleDeal(r, orgID, userID, dealID) {
		return nil
	}

	deal, err := a.Deals().Get(context.Background(), orgID, dealID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Deal not found", nil, "")
	}
	return r.SendEnvelope(map[string]any{"deal": a.toDealResponse(orgID, *deal)})
}

type updateDealRequest struct {
	Title             *string    `json:"title"`
	Value             *float64   `json:"value"`
	Currency          *string    `json:"currency"`
	OwnerID           *string    `json:"owner_id"`
	ExpectedCloseDate *time.Time `json:"expected_close_date"`
	// ClearCloseDate distinguishes "no date given" from "remove the date":
	// a null expected_close_date in JSON is indistinguishable from an absent one.
	ClearCloseDate bool    `json:"clear_close_date"`
	LostReason     *string `json:"lost_reason"`
}

// UpdateDeal edits a deal's details.
func (a *App) UpdateDeal(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionWrite)
	if err != nil {
		return err
	}
	dealID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid deal id", nil, "")
	}
	if !a.visibleDeal(r, orgID, userID, dealID) {
		return nil
	}

	var req updateDealRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	in := deals.UpdateInput{
		Title:      req.Title,
		Value:      req.Value,
		Currency:   req.Currency,
		LostReason: req.LostReason,
	}
	if req.OwnerID != nil {
		var owner *uuid.UUID
		if *req.OwnerID != "" {
			parsed, parseErr := uuid.Parse(*req.OwnerID)
			if parseErr != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid owner id", nil, "")
			}
			owner = &parsed
		}
		in.OwnerID = &owner
	}
	switch {
	case req.ClearCloseDate:
		var none *time.Time
		in.ExpectedCloseDate = &none
	case req.ExpectedCloseDate != nil:
		in.ExpectedCloseDate = &req.ExpectedCloseDate
	}

	var deal *models.Deal
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if deal, err = deals.New(tx).Update(context.Background(), orgID, dealID, in, crmActorForUser(userID)); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourceDeals, deal.ID, models.AuditActionUpdated, nil,
			map[string]any{"title": deal.Title, "value": deal.Value})
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Deal not found", nil, "")
		}
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to update deal")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	a.broadcastDeal(orgID, deal)
	return r.SendEnvelope(map[string]any{"deal": a.toDealResponse(orgID, *deal)})
}

// DeleteDeal removes a deal.
func (a *App) DeleteDeal(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionDelete)
	if err != nil {
		return err
	}
	dealID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid deal id", nil, "")
	}
	if !a.visibleDeal(r, orgID, userID, dealID) {
		return nil
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := deals.New(tx).Delete(context.Background(), orgID, dealID, crmActorForUser(userID)); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourceDeals, dealID, models.AuditActionDeleted, nil, nil)
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Deal not found", nil, "")
		}
		a.Log.Error("Failed to delete deal", "error", err, "deal_id", dealID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete deal", nil, "")
	}
	return r.SendEnvelope(map[string]any{"deleted": true})
}

type moveDealRequest struct {
	StageID    string `json:"stage_id"`
	BeforeID   string `json:"before_id"`
	AfterID    string `json:"after_id"`
	LostReason string `json:"lost_reason"`
}

// MoveDeal handles a drag-and-drop between or within columns.
func (a *App) MoveDeal(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionWrite)
	if err != nil {
		return err
	}
	dealID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid deal id", nil, "")
	}
	if !a.visibleDeal(r, orgID, userID, dealID) {
		return nil
	}

	var req moveDealRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}
	stageID, err := uuid.Parse(req.StageID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid stage id", nil, "")
	}

	in := deals.MoveInput{StageID: stageID, LostReason: req.LostReason}
	if parsed, parseErr := uuid.Parse(req.BeforeID); parseErr == nil {
		in.BeforeID = &parsed
	}
	if parsed, parseErr := uuid.Parse(req.AfterID); parseErr == nil {
		in.AfterID = &parsed
	}

	var deal *models.Deal
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if deal, err = deals.New(tx).Move(context.Background(), orgID, dealID, in, crmActorForUser(userID)); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourceDeals, deal.ID, models.AuditActionUpdated, nil,
			map[string]any{"stage_id": deal.StageID, "status": deal.Status})
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Deal not found", nil, "")
		}
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to move deal")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	a.broadcastDeal(orgID, deal)
	return r.SendEnvelope(map[string]any{"deal": a.toDealResponse(orgID, *deal)})
}

// DealHistory returns every stage move for a deal.
func (a *App) DealHistory(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}
	dealID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid deal id", nil, "")
	}
	if !a.visibleDeal(r, orgID, userID, dealID) {
		return nil
	}

	history, err := a.Deals().History(context.Background(), orgID, dealID)
	if err != nil {
		a.Log.Error("Failed to load deal history", "error", err, "deal_id", dealID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load history", nil, "")
	}
	return r.SendEnvelope(map[string]any{"history": history})
}

// ContactDeals returns one contact's deals for the profile panel.
func (a *App) ContactDeals(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}
	contactID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact id", nil, "")
	}

	status := strings.ToLower(string(r.RequestCtx.QueryArgs().Peek("status")))
	if status == "" {
		status = "all"
	}

	rows, err := a.Deals().List(context.Background(), orgID, deals.ListOpts{
		ContactID: &contactID,
		Status:    status,
		Scope:     a.dealScope(orgID, userID),
	})
	if err != nil {
		a.Log.Error("Failed to load contact deals", "error", err, "contact_id", contactID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load deals", nil, "")
	}

	items := make([]DealResponse, 0, len(rows))
	for _, row := range rows {
		items = append(items, a.toDealResponse(orgID, row))
	}
	return r.SendEnvelope(map[string]any{"deals": items})
}

// optionalUUIDArg reads a uuid query argument, reporting whether it was given.
func optionalUUIDArg(args *fasthttp.Args, key string) (*uuid.UUID, bool) {
	raw := strings.TrimSpace(string(args.Peek(key)))
	if raw == "" {
		return nil, false
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return nil, false
	}
	return &parsed, true
}

// optionalIntArg reads an integer query argument.
func optionalIntArg(args *fasthttp.Args, key string) (int, bool) {
	raw := strings.TrimSpace(string(args.Peek(key)))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}
