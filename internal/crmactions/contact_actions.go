package crmactions

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/membership"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

func init() {
	register(addTags{})
	register(removeTags{})
	register(setField{})
	register(setContactOwner{})
}

// --- Tags ---

type addTags struct{}

func (addTags) Type() string { return TypeAddTags }

func (addTags) Validate(cfg Config) error {
	if len(cfg.Strings("tags")) == 0 {
		return fmt.Errorf("crmactions: add_tags needs at least one tag")
	}
	return nil
}

func (addTags) Execute(ctx context.Context, d Deps, rc RunContext, cfg Config) (map[string]any, error) {
	contact, err := loadContact(ctx, d, rc)
	if err != nil {
		return nil, err
	}

	current := tagStrings(contact.Tags)
	added := missingTags(current, cfg.Strings("tags"))
	if len(added) == 0 {
		// Already tagged is a success, not a failure: a rule that runs twice
		// should not start reporting errors on the second pass.
		return map[string]any{"added": []string{}}, nil
	}
	if rc.DryRun {
		return map[string]any{"added": added}, nil
	}

	// Through the shared mutator (review DUP-05): a row lock, case-insensitive
	// matching, missing tags created, events in the same transaction.
	res, err := contacts.NewMutator(d.DB).AddTags(ctx, contactOp(rc), cfg.Strings("tags"))
	if err != nil {
		return nil, Retryable{err}
	}
	added = res.Added
	if added == nil {
		added = []string{}
	}
	return map[string]any{"added": added}, nil
}

type removeTags struct{}

func (removeTags) Type() string { return TypeRemoveTags }

func (removeTags) Validate(cfg Config) error {
	if len(cfg.Strings("tags")) == 0 {
		return fmt.Errorf("crmactions: remove_tags needs at least one tag")
	}
	return nil
}

func (removeTags) Execute(ctx context.Context, d Deps, rc RunContext, cfg Config) (map[string]any, error) {
	contact, err := loadContact(ctx, d, rc)
	if err != nil {
		return nil, err
	}

	drop := map[string]bool{}
	for _, tag := range cfg.Strings("tags") {
		drop[strings.ToLower(tag)] = true
	}

	current := tagStrings(contact.Tags)
	removed := make([]string, 0, len(current))
	for _, tag := range current {
		if drop[strings.ToLower(tag)] {
			removed = append(removed, tag)
		}
	}
	if len(removed) == 0 || rc.DryRun {
		return map[string]any{"removed": removed}, nil
	}

	res, err := contacts.NewMutator(d.DB).RemoveTags(ctx, contactOp(rc), cfg.Strings("tags"))
	if err != nil {
		return nil, Retryable{err}
	}
	removed = res.Removed
	if removed == nil {
		removed = []string{}
	}
	return map[string]any{"removed": removed}, nil
}

// contactOp is the mutator call for this run. The rule's Origin travels on
// ctx (Execute wraps it with crmevents.WithOrigin), so PublishTx stamps it.
func contactOp(rc RunContext) contacts.Op {
	return contacts.Op{OrgID: rc.OrgID, ContactID: rc.ContactID, Actor: rc.Actor}
}

// tagStrings reads a contact's tag column, which is stored as a loose JSON
// array and so arrives as []any.
func tagStrings(raw models.JSONBArray) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// missingTags returns the wanted tags the contact does not already carry,
// compared case-insensitively so "vip" does not become a second "VIP".
func missingTags(current []string, wanted []string) []string {
	have := make(map[string]bool, len(current))
	for _, tag := range current {
		have[strings.ToLower(tag)] = true
	}

	out := make([]string, 0, len(wanted))
	for _, tag := range wanted {
		key := strings.ToLower(tag)
		if have[key] {
			continue
		}
		have[key] = true
		out = append(out, tag)
	}
	return out
}

// --- Fields ---

type setField struct{}

func (setField) Type() string { return TypeSetField }

func (setField) Validate(cfg Config) error {
	if cfg.Str("field") == "" {
		return fmt.Errorf("crmactions: set_field needs a field key")
	}
	if _, present := cfg["value"]; !present {
		return fmt.Errorf("crmactions: set_field needs a value")
	}
	return nil
}

func (setField) Execute(ctx context.Context, d Deps, rc RunContext, cfg Config) (map[string]any, error) {
	key := cfg.Str("field")

	value := cfg["value"]
	if text, isText := value.(string); isText {
		value = render(text, rc.Vars)
	}

	if rc.DryRun {
		return map[string]any{"field": key, "value": value}, nil
	}

	// customfields.Set announces each change (field_changed, and
	// lifecycle_stage_changed for the stage) in this transaction, with the
	// old value, so this action and a hand edit emit the same events. The
	// rule's Origin rides on the context for loop protection.
	var changed []string
	err := d.DB.WithContext(crmevents.WithOrigin(ctx, rc.Origin)).Transaction(func(tx *gorm.DB) error {
		changes, setErr := customfields.New(d.DB).Set(tx, rc.OrgID, rc.ContactID,
			models.FieldEntityContact, map[string]any{key: value}, rc.Actor.ID,
			customfields.SetOptions{Actor: rc.Actor})
		for _, c := range changes {
			changed = append(changed, c.Key)
		}
		return setErr
	})
	if err != nil {
		// A value the field rejects is the rule author's mistake, and no
		// amount of retrying will make "banana" a valid date.
		return nil, Permanent{err}
	}
	return map[string]any{"field": key, "value": value, "changed": changed}, nil
}

// --- Owner ---

type setContactOwner struct{}

func (setContactOwner) Type() string { return TypeSetContactOwner }

func (setContactOwner) Validate(cfg Config) error {
	switch cfg.Str("mode") {
	case "user":
		if _, ok := cfg.UUID("user_id"); !ok {
			return fmt.Errorf("crmactions: set_contact_owner in user mode needs a user_id")
		}
	case "conversation_assignee", "unassign":
	default:
		return fmt.Errorf("crmactions: set_contact_owner needs mode user, conversation_assignee or unassign")
	}
	return nil
}

func (setContactOwner) Execute(ctx context.Context, d Deps, rc RunContext, cfg Config) (map[string]any, error) {
	var owner *uuid.UUID

	switch cfg.Str("mode") {
	case "user":
		id, _ := cfg.UUID("user_id")
		owner = &id
	case "conversation_assignee":
		var conversation models.Conversation
		err := d.DB.WithContext(ctx).
			Where("organization_id = ? AND contact_id = ? AND status <> ?",
				rc.OrgID, rc.ContactID, models.ConversationResolved).
			Order("created_at DESC").First(&conversation).Error
		if err != nil || conversation.AssigneeID == nil {
			return nil, Permanent{fmt.Errorf("crmactions: no conversation assignee to copy")}
		}
		owner = conversation.AssigneeID
	}

	if owner != nil {
		// Assigning to somebody who has left is the same as assigning to
		// nobody, except harder to notice. Membership, not home org (SEC-16).
		if err := membership.ValidateUser(ctx, d.DB, rc.OrgID, *owner); err != nil {
			if membership.IsForeign(err) {
				return nil, Permanent{fmt.Errorf("crmactions: that owner is not an active user")}
			}
			return nil, Retryable{err}
		}
	}

	if rc.DryRun {
		return map[string]any{"owner_id": owner}, nil
	}

	if _, err := contacts.NewMutator(d.DB).SetOwner(ctx, contactOp(rc), owner); err != nil {
		if membership.IsForeign(err) {
			return nil, Permanent{err}
		}
		return nil, Retryable{err}
	}
	return map[string]any{"owner_id": owner}, nil
}
