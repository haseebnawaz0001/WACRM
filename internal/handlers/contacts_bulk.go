package handlers

import (
	"context"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/membership"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// MaxBulkContacts is how many contacts one bulk action may touch.
//
// A thousand is a working day's worth of cleanup and small enough that the
// request finishes inside an HTTP timeout. Anything larger is a data migration
// and belongs in an import, where it can be staged and checked.
const MaxBulkContacts = 1000

// BulkContactUpdateRequest is a change applied to a set of contacts.
//
// Every field is optional and nil means "leave it alone". Tags are add/remove
// rather than replace, because a bulk edit that replaced the tag list would
// silently strip tags the selected contacts had for other reasons.
type BulkContactUpdateRequest struct {
	ContactIDs []string `json:"contact_ids"`

	AddTags    []string `json:"add_tags"`
	RemoveTags []string `json:"remove_tags"`

	// AssignedUserID sets the relationship owner. The empty string clears it,
	// which a nil pointer cannot express.
	AssignedUserID *string `json:"assigned_user_id"`

	// Fields sets typed custom field values (plan 01).
	Fields map[string]any `json:"fields"`
}

// BulkUpdateContacts applies one change to many contacts (plan 01).
//
// The list page could select rows and do nothing with them, so retagging fifty
// contacts after an import meant fifty round trips through the detail page —
// which is why people did it in a spreadsheet and re-imported instead, losing
// everything the record had accumulated.
func (a *App) BulkUpdateContacts(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceContacts, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req BulkContactUpdateRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	ids, err := parseContactIDs(req.ContactIDs)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	if len(ids) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "contact_ids is required", nil, "")
	}
	if len(ids) > MaxBulkContacts {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
			"Too many contacts in one request", map[string]any{"max": MaxBulkContacts}, "")
	}

	// Only contacts this viewer may actually edit. Selecting rows they cannot
	// see is not possible through the UI, but the ids arrive in a request body
	// and a bulk endpoint is exactly where that matters.
	var contacts []models.Contact
	scoped := a.scopeAssignedContact(
		a.DB.Where("id IN ? AND organization_id = ?", ids, orgID), userID, orgID)
	if err := scoped.Find(&contacts).Error; err != nil {
		a.Log.Error("Failed to load contacts for bulk update", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update contacts", nil, "")
	}

	var owner *uuid.UUID
	if req.AssignedUserID != nil && *req.AssignedUserID != "" {
		parsed, parseErr := uuid.Parse(*req.AssignedUserID)
		if parseErr != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid assigned_user_id", nil, "")
		}
		// A contact cannot be owned by somebody outside the organization
		// (review SEC-16: the same check every assign path uses).
		if err := membership.ValidateUser(context.Background(), a.DB, orgID, parsed); err != nil {
			if membership.IsForeign(err) {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "That user is not in this organization", nil, "")
			}
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update contacts", nil, "")
		}
		owner = &parsed
	}

	updated := 0
	for i := range contacts {
		if a.applyBulkChange(orgID, userID, &contacts[i], req, owner) {
			updated++
		}
	}

	return r.SendEnvelope(map[string]any{
		"updated": updated,
		// The difference between requested and updated is contacts the viewer
		// cannot see. Reporting it is honest; silently updating fewer rows than
		// asked is how people lose confidence in a bulk action.
		"skipped": len(ids) - updated,
	})
}

// applyBulkChange applies the request to one contact, returning whether
// anything changed.
//
// Per contact rather than one bulk UPDATE because each change emits its own
// events — a tag added to forty contacts is forty timeline entries and forty
// automation triggers, which is what the people who set those rules up expect.
// Each contact's edit is one transaction through the shared mutator (review
// DUP-05): the row is locked, tags match case-insensitively, and the events
// commit with the change.
func (a *App) applyBulkChange(orgID, userID uuid.UUID, contact *models.Contact, req BulkContactUpdateRequest, owner *uuid.UUID) bool {
	actor := crmevents.UserActor(userID, "")
	op := contacts.Op{OrgID: orgID, ContactID: contact.ID, Actor: actor}
	mutator := contacts.NewMutator(a.DB)

	changed := false
	err := a.DB.WithContext(context.Background()).Transaction(func(tx *gorm.DB) error {
		if len(req.AddTags) > 0 || len(req.RemoveTags) > 0 {
			add, remove := req.AddTags, req.RemoveTags
			res, err := mutator.TagsTx(tx, op, func(current []string) []string {
				return contacts.EditTagList(current, add, remove)
			})
			if err != nil {
				return err
			}
			changed = changed || res.Changed()
		}
		if req.AssignedUserID != nil {
			res, err := mutator.SetOwnerTx(tx, op, owner)
			if err != nil {
				return err
			}
			changed = changed || res.Changed
		}
		if len(req.Fields) > 0 {
			changes, err := customfields.New(tx).Set(tx, orgID, contact.ID,
				models.FieldEntityContact, req.Fields, &userID, customfields.SetOptions{Actor: actor})
			if err != nil {
				return err
			}
			changed = changed || len(changes) > 0
		}
		return nil
	})
	if err != nil {
		a.Log.Error("Failed to apply bulk contact update", "error", err, "contact_id", contact.ID)
		return false
	}
	return changed
}

// parseContactIDs converts the request's ids, refusing the whole request on a
// malformed one rather than silently editing a subset.
func parseContactIDs(raw []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(raw))
	for _, value := range raw {
		id, err := uuid.Parse(value)
		if err != nil {
			return nil, errBadContactID
		}
		out = append(out, id)
	}
	return out, nil
}

var errBadContactID = &bulkError{"contact_ids contains a value that is not an id"}

type bulkError struct{ msg string }

func (e *bulkError) Error() string { return e.msg }
