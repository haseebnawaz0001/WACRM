package contactquery

import (
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file is the one definition of "who can see this contact" (review
// DUP-08). It used to exist three times — the contacts handler's scope, Scope
// below, and the WebSocket audience filter — and they disagreed: the audience
// also let a conversation's assignee in, the SQL scopes did not, so an assignee
// watched messages arrive live and then got a 404 opening the contact
// (COR-31).
//
// The rule is written once, as SQL over a `contacts` row with the viewer left
// as a placeholder. Scope fills the placeholder with a bound parameter (lists,
// loads, counts); UsersWhoCanSee fills it with a column from a set of candidate
// users (broadcast audiences). The two answer from the same text, so they
// cannot drift.

// userSlot marks where the viewer goes in restrictedVisibility.
const userSlot = "{{user}}"

// restrictedVisibility is what a viewer without "see every contact" may see:
//
//   - contacts they own;
//   - contacts with an active transfer assigned to them;
//   - contacts whose open conversation is assigned to them;
//   - contacts waiting in a queue they can pick from — an open conversation
//     nobody holds, not held by the bot, in the general queue or one of their
//     teams' queues. Visibility is contact ∪ conversation: the inbox's
//     Unassigned view exists so agents can take work nobody owns yet.
const restrictedVisibility = `(contacts.assigned_user_id = {{user}} OR EXISTS (
	SELECT 1 FROM agent_transfers t
	WHERE t.contact_id = contacts.id
	  AND t.organization_id = contacts.organization_id
	  AND t.status = 'active'
	  AND t.agent_id = {{user}}
	  AND t.deleted_at IS NULL
) OR EXISTS (
	SELECT 1 FROM conversations c
	WHERE c.contact_id = contacts.id
	  AND c.organization_id = contacts.organization_id
	  AND c.status <> 'resolved'
	  AND c.deleted_at IS NULL
	  AND (
	    c.assignee_id = {{user}}
	    OR (c.assignee_id IS NULL
	        AND c.handling <> 'bot'
	        AND (c.team_id IS NULL OR c.team_id IN (
	              SELECT tm.team_id FROM team_members tm
	              WHERE tm.user_id = {{user}} AND tm.deleted_at IS NULL)))
	  )))`

// visibilityFor returns the predicate with the viewer slot filled by expr,
// and how many times expr appears (so a bound parameter can be repeated).
func visibilityFor(expr string) (string, int) {
	return strings.ReplaceAll(restrictedVisibility, userSlot, expr),
		strings.Count(restrictedVisibility, userSlot)
}

// Scope restricts a query over `contacts` to the contacts a viewer may see.
//
// Every contact-bearing surface — list, single load, timeline, tasks, deals,
// notes, messages, media, export — uses this, so none of them can disagree
// with the list about what an agent can reach.
func Scope(v Viewer) Compiled {
	if v.CanSeeAllContacts {
		return Compiled{}
	}
	sql, n := visibilityFor("?")
	args := make([]any, n)
	for i := range args {
		args[i] = v.UserID
	}
	return Compiled{SQL: sql, Args: args}
}

// UsersWhoCanSee narrows candidates to the users who may see one contact.
//
// canSeeAll reports whether a user's role sees every contact (contacts:read);
// those pass without a query. Everybody else is checked against the same SQL
// Scope uses, in one query however many candidates there are, because this
// runs on every broadcast and a query per connected user would not.
//
// A soft-deleted contact is still answered for, so the people who could see
// it hear that it was deleted or merged away.
func UsersWhoCanSee(db *gorm.DB, orgID, contactID uuid.UUID, candidates []uuid.UUID, canSeeAll func(uuid.UUID) bool) ([]uuid.UUID, error) {
	if len(candidates) == 0 {
		return nil, nil
	}

	out := make([]uuid.UUID, 0, len(candidates))
	restricted := make([]uuid.UUID, 0, len(candidates))
	seen := make(map[uuid.UUID]bool, len(candidates))
	for _, id := range candidates {
		if seen[id] {
			continue
		}
		seen[id] = true
		if canSeeAll != nil && canSeeAll(id) {
			out = append(out, id)
			continue
		}
		restricted = append(restricted, id)
	}
	if len(restricted) == 0 {
		return out, nil
	}

	pred, _ := visibilityFor("u.id")
	var visible []uuid.UUID
	err := db.Raw(`SELECT u.id FROM users u
		WHERE u.id IN ?
		  AND EXISTS (
		    SELECT 1 FROM contacts
		    WHERE contacts.id = ? AND contacts.organization_id = ?
		      AND `+pred+`)`, restricted, contactID, orgID).
		Scan(&visible).Error
	if err != nil {
		return out, err
	}
	return append(out, visible...), nil
}
