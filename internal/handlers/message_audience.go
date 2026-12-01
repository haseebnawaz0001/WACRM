package handlers

import (
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/models"
)

// FilterUsersWhoCanSeeContact narrows a list of users to those allowed to see a
// contact's conversation (plan 10, S10).
//
// `new_message` was broadcast to the whole organization, payload included: the
// contact's name and the full text of the message. Every connected client
// received every customer message in the org, whatever the sender's permissions
// or the receiver's — a support agent who could not open a contact in the list
// still had that contact's messages arriving in their socket, and the same
// leak fed the toast notifications. The visibility rules already existed; the
// realtime layer simply was not consulting them.
//
// It takes the candidate list rather than reading the hub so the rule can be
// tested without a socket, and answers with one query regardless of how many
// users are online.
func (a *App) FilterUsersWhoCanSeeContact(orgID uuid.UUID, contact *models.Contact, candidates []uuid.UUID) []uuid.UUID {
	if contact == nil {
		return nil
	}
	return a.UsersWhoCanSeeContact(orgID, contact.ID, candidates)
}

// UsersWhoCanSeeContact is FilterUsersWhoCanSeeContact keyed by id. It is the
// same rule the contact list applies (contactquery, review DUP-08), so whoever
// is told about a contact over the socket can also open it (COR-31).
//
// A failed query answers with only the users who can see everything: an
// unsent update is recoverable, a leaked one is not.
func (a *App) UsersWhoCanSeeContact(orgID, contactID uuid.UUID, candidates []uuid.UUID) []uuid.UUID {
	if len(candidates) == 0 {
		return nil
	}
	out, err := contactquery.UsersWhoCanSee(a.DB, orgID, contactID, candidates, func(userID uuid.UUID) bool {
		return a.HasPermission(userID, models.ResourceContacts, models.ActionRead, orgID)
	})
	if err != nil {
		a.Log.Error("contact audience query failed", "error", err, "contact_id", contactID)
	}
	return out
}
