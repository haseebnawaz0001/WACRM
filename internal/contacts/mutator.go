package contacts

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/membership"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Mutator is the one way a contact's tags and owner change (review DUP-05,
// COR-30).
//
// The single-contact editor, bulk edits and the automation/chatbot actions
// each had their own read-modify-write of the tag array: one compared tags
// case-sensitively, the others did not, and none held a lock, so an agent and
// an automation tagging at the same moment lost one of the changes. Every
// path now goes through here, which
//
//   - locks the contact row for the read-modify-write, so concurrent edits
//     serialise instead of overwriting each other;
//   - compares tags case-insensitively ("VIP" and "vip" are one tag);
//   - creates tags the organization has not used yet;
//   - publishes contact.tag_added / tag_removed / assigned in the same
//     transaction (PublishTx), so the change and its announcement commit
//     together and carry an automation's Origin from the context.
//
// Custom fields are written through customfields.Set, which announces its own
// changes the same way.
type Mutator struct {
	DB *gorm.DB
}

// NewMutator builds a Mutator.
func NewMutator(db *gorm.DB) *Mutator { return &Mutator{DB: db} }

// ErrContactNotFound: the contact is not in the organization.
var ErrContactNotFound = errors.New("contacts: contact not found")

// Op identifies the contact being changed and who is changing it.
type Op struct {
	OrgID     uuid.UUID
	ContactID uuid.UUID
	Actor     crmevents.Actor

	// InTx, when set, runs inside the mutation's transaction after the change
	// with the contact as it was and as it is now — for an audit row that must
	// commit or roll back with the change (review SEC-34).
	InTx func(tx *gorm.DB, before, after *models.Contact) error
}

// TagResult says what a tag edit did.
type TagResult struct {
	Added   []string
	Removed []string
	Tags    []string
}

// Changed reports whether any tag moved.
func (r TagResult) Changed() bool { return len(r.Added) > 0 || len(r.Removed) > 0 }

// SetTags replaces the contact's tags with tags.
func (m *Mutator) SetTags(ctx context.Context, op Op, tags []string) (TagResult, error) {
	return m.tags(ctx, op, func(current []string) []string { return DedupeTags(tags) })
}

// AddTags adds tags the contact does not already carry.
func (m *Mutator) AddTags(ctx context.Context, op Op, tags []string) (TagResult, error) {
	return m.tags(ctx, op, func(current []string) []string {
		return DedupeTags(append(append([]string{}, current...), tags...))
	})
}

// RemoveTags removes tags, matched case-insensitively.
func (m *Mutator) RemoveTags(ctx context.Context, op Op, tags []string) (TagResult, error) {
	drop := make(map[string]bool, len(tags))
	for _, t := range tags {
		drop[tagKey(t)] = true
	}
	return m.tags(ctx, op, func(current []string) []string {
		kept := make([]string, 0, len(current))
		for _, t := range current {
			if !drop[tagKey(t)] {
				kept = append(kept, t)
			}
		}
		return kept
	})
}

// EditTags adds and removes in one change (bulk edit).
func (m *Mutator) EditTags(ctx context.Context, op Op, add, remove []string) (TagResult, error) {
	return m.tags(ctx, op, func(current []string) []string { return EditTagList(current, add, remove) })
}

// EditTagList is current plus add, minus remove, case-insensitively.
func EditTagList(current, add, remove []string) []string {
	drop := make(map[string]bool, len(remove))
	for _, t := range remove {
		drop[tagKey(t)] = true
	}
	next := DedupeTags(append(append([]string{}, current...), add...))
	kept := next[:0]
	for _, t := range next {
		if !drop[tagKey(t)] {
			kept = append(kept, t)
		}
	}
	return kept
}

func (m *Mutator) tags(ctx context.Context, op Op, next func(current []string) []string) (TagResult, error) {
	var result TagResult
	err := m.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = m.TagsTx(tx, op, next)
		return err
	})
	return result, err
}

// TagsTx applies a tag edit inside the caller's transaction. next receives the
// current tags (read under a row lock) and returns the wanted ones.
func (m *Mutator) TagsTx(tx *gorm.DB, op Op, next func(current []string) []string) (TagResult, error) {
	before, err := lockContact(tx, op.OrgID, op.ContactID)
	if err != nil {
		return TagResult{}, err
	}
	current := TagStrings(before.Tags)
	wanted := next(current)
	added, removed := TagDiff(current, wanted)
	result := TagResult{Added: added, Removed: removed, Tags: wanted}
	if !result.Changed() && sameOrder(current, wanted) {
		result.Tags = current
		return result, nil
	}

	if len(added) > 0 {
		if err := EnsureTags(tx, op.OrgID, added); err != nil {
			return result, err
		}
	}
	if err := tx.Model(&models.Contact{}).Where("id = ?", op.ContactID).
		Update("tags", tagArray(wanted)).Error; err != nil {
		return result, err
	}
	for _, tag := range added {
		if err := publish(tx, op, "contact.tag_added", map[string]any{"tag": tag}); err != nil {
			return result, err
		}
	}
	for _, tag := range removed {
		if err := publish(tx, op, "contact.tag_removed", map[string]any{"tag": tag}); err != nil {
			return result, err
		}
	}
	return result, runInTx(tx, op, before)
}

// OwnerResult says what an owner change did.
type OwnerResult struct {
	Changed bool
	From    *uuid.UUID
	To      *uuid.UUID
}

// SetOwner sets (or, with nil, clears) the contact's owner. The new owner must
// be an active member of the organization (membership.Validate, SEC-16).
func (m *Mutator) SetOwner(ctx context.Context, op Op, owner *uuid.UUID) (OwnerResult, error) {
	var result OwnerResult
	err := m.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = m.SetOwnerTx(tx, op, owner)
		return err
	})
	return result, err
}

// SetOwnerTx is SetOwner inside the caller's transaction.
func (m *Mutator) SetOwnerTx(tx *gorm.DB, op Op, owner *uuid.UUID) (OwnerResult, error) {
	if owner != nil && *owner == uuid.Nil {
		owner = nil
	}
	if owner != nil {
		if err := membership.ValidateUser(tx.Statement.Context, tx, op.OrgID, *owner); err != nil {
			return OwnerResult{}, err
		}
	}
	before, err := lockContact(tx, op.OrgID, op.ContactID)
	if err != nil {
		return OwnerResult{}, err
	}
	result := OwnerResult{From: before.AssignedUserID, To: owner}
	if sameID(before.AssignedUserID, owner) {
		return result, nil
	}
	if err := tx.Model(&models.Contact{}).Where("id = ?", op.ContactID).
		Update("assigned_user_id", owner).Error; err != nil {
		return result, err
	}
	data := map[string]any{}
	if owner != nil {
		data["to"] = owner.String()
	}
	if before.AssignedUserID != nil {
		data["from"] = before.AssignedUserID.String()
	}
	if err := publish(tx, op, "contact.assigned", data); err != nil {
		return result, err
	}
	result.Changed = true
	return result, runInTx(tx, op, before)
}

func runInTx(tx *gorm.DB, op Op, before *models.Contact) error {
	if op.InTx == nil {
		return nil
	}
	var after models.Contact
	if err := tx.Where("id = ?", op.ContactID).First(&after).Error; err != nil {
		return err
	}
	return op.InTx(tx, before, &after)
}

func publish(tx *gorm.DB, op Op, eventType string, data map[string]any) error {
	actor := op.Actor
	if actor.Type == "" {
		actor = crmevents.SystemActor()
	}
	return crmevents.PublishTx(tx, crmevents.New(op.OrgID, eventType, actor, data).ForContact(op.ContactID))
}

// lockContact reads the contact under a row lock, so two edits of the same
// contact take turns instead of each writing over the other's read.
func lockContact(tx *gorm.DB, orgID, contactID uuid.UUID) (*models.Contact, error) {
	var c models.Contact
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND organization_id = ?", contactID, orgID).First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrContactNotFound
	}
	return &c, err
}

// EnsureTags creates any tag the organization has not seen before.
func EnsureTags(tx *gorm.DB, orgID uuid.UUID, names []string) error {
	if len(names) == 0 {
		return nil
	}
	rows := make([]models.Tag, 0, len(names))
	for _, name := range names {
		rows = append(rows, models.Tag{OrganizationID: orgID, Name: name, Color: "gray"})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

// TagStrings reads a contact's tag column, which arrives as []any.
func TagStrings(raw models.JSONBArray) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// TagDiff reports which tags a change adds and removes, case-insensitively:
// "VIP" → "vip" is neither.
func TagDiff(before, after []string) (added, removed []string) {
	had := make(map[string]bool, len(before))
	for _, t := range before {
		had[tagKey(t)] = true
	}
	wants := make(map[string]bool, len(after))
	for _, t := range after {
		wants[tagKey(t)] = true
		if !had[tagKey(t)] {
			added = append(added, t)
		}
	}
	for _, t := range before {
		if !wants[tagKey(t)] {
			removed = append(removed, t)
		}
	}
	return added, removed
}

func tagKey(t string) string { return strings.ToLower(strings.TrimSpace(t)) }

// DedupeTags trims, drops blanks and keeps the first spelling of each tag.
func DedupeTags(tags []string) []string {
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" || seen[tagKey(t)] {
			continue
		}
		seen[tagKey(t)] = true
		out = append(out, t)
	}
	return out
}

func sameOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func tagArray(tags []string) models.JSONBArray {
	out := make(models.JSONBArray, 0, len(tags))
	for _, t := range tags {
		out = append(out, t)
	}
	return out
}

func sameID(a, b *uuid.UUID) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}
