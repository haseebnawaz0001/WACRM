// Package contacts owns the lifecycle of a contact record: how one is found,
// created, deleted and restored (plan 10, S2).
//
// Before this package, every code path that touched a phone number called
// a GetOrCreateContact helper (since deleted), which restored soft-deleted contacts
// unconditionally. That made deletion meaningless: a campaign send, a reaction,
// a message echo or an inbound call would silently resurrect a contact an admin
// had deleted, and — once merging exists — resurrect one that had been merged
// away. Restoring is a decision that depends on who is asking and why, so it
// belongs to one service that every caller goes through.
package contacts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/chatbot"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/phoneutil"
	"github.com/shridarpatil/whatomate/internal/transfers"
	"gorm.io/gorm"
)

// Outcome describes what Resolve did.
type Outcome string

const (
	// OutcomeFound matched a live contact.
	OutcomeFound Outcome = "found"
	// OutcomeCreated inserted a new contact.
	OutcomeCreated Outcome = "created"
	// OutcomeRestored undid a soft delete.
	OutcomeRestored Outcome = "restored"
	// OutcomeFollowedMerge resolved to the contact this number was merged into.
	OutcomeFollowedMerge Outcome = "followed_merge"
)

// Source values record how a contact first reached the product.
const (
	SourceInbound         = "inbound"
	SourceImport          = "import"
	SourceCampaign        = "campaign"
	SourceAPI             = "api"
	SourceManual          = "manual"
	SourceCall            = "call"
	SourceAddressBookSync = "address_book_sync"
)

// Delete reasons. Only an address-book-sync deletion may be undone
// automatically; a person who deleted a contact meant it.
const (
	ReasonUser            = "user"
	ReasonAddressBookSync = "address_book_sync"
	ReasonMerged          = "merged"
)

// ErrNotFound is returned when no contact matches and creation was not asked for.
var ErrNotFound = errors.New("contacts: no matching contact")

// Identity is how a contact is addressed by an inbound event.
type Identity struct {
	Phone string
	BSUID string
}

// ResolveOpts controls what Resolve is permitted to do.
type ResolveOpts struct {
	// CreateIfMissing inserts a contact when none matches.
	CreateIfMissing bool

	// ForceCreate inserts a contact even when one matches.
	//
	// It exists for the import option that says "this number really is two
	// people" — a shared family phone, a reception desk. The caller is
	// expected to flag the pair for review; this is deliberate duplication,
	// not a lookup that failed.
	ForceCreate bool

	// AllowRestore permits undoing a soft delete. It is honoured only for
	// deletions the product performed itself (address-book sync); a contact
	// a person deleted is never silently restored, and a merged contact is
	// never restored at all.
	AllowRestore bool

	// Source records how the contact arrived, for contacts created here.
	Source string

	// ProfileName is the display name the channel reported.
	ProfileName string

	// UpdateName allows an existing contact's profile name to be overwritten.
	// Campaign CSVs pass false: a recipient name from a spreadsheet must not
	// replace the name WhatsApp reported for that person.
	UpdateName bool

	// Actor is recorded on the events this resolution emits.
	Actor crmevents.Actor

	// DefaultCountryCode expands local "0"-prefixed numbers during lookup.
	DefaultCountryCode string

	// WhatsAppAccount is the account the contact arrived on. A contact
	// created here is stored with it, so the contact.created event names the
	// account the way the handlers' own (now removed, COR-11) duplicate
	// publish used to.
	WhatsAppAccount string
}

// ConversationCloser resolves the contact's open conversation.
//
// It is an interface, and optional, so the lifecycle service keeps needing
// nothing but a database handle: the campaign worker and the calling manager
// construct one without a conversation service, and the HTTP layer supplies
// the real one. Closing a conversation stays the conversation service's job
// either way — this package does not learn a second way to do it.
type ConversationCloser interface {
	Resolve(ctx context.Context, orgID, contactID uuid.UUID, reason string, actor crmevents.Actor) (*models.Conversation, error)
}

// Service resolves contacts. It needs nothing but a database handle, so the
// campaign worker and the calling manager can use it as well as HTTP handlers.
type Service struct {
	DB *gorm.DB

	// Conversations closes the conversation of a deleted contact. Nil is
	// valid: the deletion still happens, it just leaves the conversation to
	// whoever resolves it next.
	Conversations ConversationCloser

	// Log records cascade problems. Nil discards them, which keeps the
	// zero value usable in tests and short-lived callers.
	Log func(format string, args ...any)

	// CountryCodeFor returns an organization's default calling code. Nil
	// reads it from organizations.settings; the HTTP layer supplies its
	// settings cache instead, because the inbound path resolves a contact
	// for every message.
	CountryCodeFor func(orgID uuid.UUID) string
}

// countryCode returns the code to expand local numbers with: the caller's,
// or the organization's default (COR-32). Every path that turns a phone
// number into a contact used to decide for itself whether to pass it, and
// most did not, so "0321…" from a campaign CSV or a call created a second
// contact beside the imported "92321…".
func (s *Service) countryCode(db *gorm.DB, orgID uuid.UUID, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if s.CountryCodeFor != nil {
		return s.CountryCodeFor(orgID)
	}
	return OrgCountryCode(db, orgID)
}

// OrgCountryCode reads an organization's default calling code from its
// settings, or "" when it has none.
func OrgCountryCode(db *gorm.DB, orgID uuid.UUID) string {
	var org models.Organization
	if err := db.Select("settings").Where("id = ?", orgID).First(&org).Error; err != nil {
		return ""
	}
	code, _ := org.Settings["default_country_code"].(string)
	return code
}

// Lookup returns the live contact for an identity, or ErrNotFound.
//
// It uses the same chain as Resolve — phone variants, the normalised number
// with the organization's country code, BSUID — and never creates, restores
// or follows a merge: a caller that is about to act on "this number's
// contact" (an address-book removal) must not act on some other record.
func (s *Service) Lookup(ctx context.Context, orgID uuid.UUID, id Identity) (*models.Contact, error) {
	db := s.DB.WithContext(ctx)
	if strings.TrimSpace(id.Phone) == "" && id.BSUID == "" {
		return nil, ErrNotFound
	}
	contact, err := s.lookup(db, orgID, id, s.countryCode(db, orgID, ""))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if contact.DeletedAt.Valid || contact.MergedIntoID != nil {
		return nil, ErrNotFound
	}
	return contact, nil
}

// New builds a Service.
func New(db *gorm.DB) *Service { return &Service{DB: db} }

// WithConversations returns a copy that closes conversations on delete.
func (s *Service) WithConversations(c ConversationCloser) *Service {
	out := *s
	out.Conversations = c
	return &out
}

func (s *Service) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

// Resolve finds, creates or restores the contact for an identity.
//
// The lookup chain is: exact phone → normalised phone → BSUID → follow a merge
// pointer. Each step exists because the same person legitimately arrives under
// different identifiers, and missing one of them creates a duplicate.
func (s *Service) Resolve(ctx context.Context, orgID uuid.UUID, id Identity, opts ResolveOpts) (*models.Contact, Outcome, error) {
	db := s.DB.WithContext(ctx)

	phone := strings.TrimSpace(id.Phone)
	if phone == "" && id.BSUID == "" {
		return nil, "", fmt.Errorf("contacts: identity has neither phone nor BSUID")
	}

	opts.DefaultCountryCode = s.countryCode(db, orgID, opts.DefaultCountryCode)

	if opts.ForceCreate {
		return s.create(db, orgID, id, opts)
	}

	contact, err := s.lookup(db, orgID, id, opts.DefaultCountryCode)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, "", err
	}

	if contact != nil {
		return s.resolveExisting(db, orgID, contact, id, opts)
	}

	if !opts.CreateIfMissing {
		return nil, "", ErrNotFound
	}
	return s.create(db, orgID, id, opts)
}

// lookup runs the identity chain, including soft-deleted rows so the caller can
// decide whether restoring is allowed.
func (s *Service) lookup(db *gorm.DB, orgID uuid.UUID, id Identity, countryCode string) (*models.Contact, error) {
	if id.Phone != "" {
		// Exact stored forms first: existing rows predate normalisation and
		// may carry a "+" or other formatting.
		if c, err := s.first(db, orgID, "phone_number IN ?", phoneutil.Variants(id.Phone)); err == nil {
			return c, nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}

		if normalized := phoneutil.NormalizeWithCountry(id.Phone, countryCode); normalized != "" {
			if c, err := s.first(db, orgID, "phone_normalized = ?", normalized); err == nil {
				return c, nil
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, err
			}
		}
	}

	if id.BSUID != "" {
		if c, err := s.first(db, orgID, "bs_uid = ?", id.BSUID); err == nil {
			return c, nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	return nil, gorm.ErrRecordNotFound
}

func (s *Service) first(db *gorm.DB, orgID uuid.UUID, cond string, arg any) (*models.Contact, error) {
	var c models.Contact
	err := db.Unscoped().
		Where("organization_id = ?", orgID).
		Where(cond, arg).
		Order("deleted_at IS NOT NULL, created_at").
		First(&c).Error
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// resolveExisting applies the restore policy and name rules to a match.
func (s *Service) resolveExisting(db *gorm.DB, orgID uuid.UUID, contact *models.Contact, id Identity, opts ResolveOpts) (*models.Contact, Outcome, error) {
	// A merged contact is never the answer; the survivor is.
	if contact.MergedIntoID != nil {
		var survivor models.Contact
		if err := db.Where("organization_id = ? AND id = ?", orgID, *contact.MergedIntoID).
			First(&survivor).Error; err == nil {
			s.touchName(db, &survivor, opts)
			return &survivor, OutcomeFollowedMerge, nil
		}
		// The survivor is gone; fall through and treat this row normally.
	}

	if !contact.DeletedAt.Valid {
		s.touchName(db, contact, opts)
		return contact, OutcomeFound, nil
	}

	// Soft-deleted. Restoring is allowed only when the caller asked for it
	// AND the deletion was one the product performed itself.
	if !opts.AllowRestore || contact.DeletedReason == ReasonUser || contact.DeletedReason == ReasonMerged {
		if !opts.CreateIfMissing {
			return nil, "", ErrNotFound
		}
		// A person deleted this contact and the number wrote in again.
		// Creating a fresh record keeps the deletion meaningful; plan 06
		// flags the pair as a duplicate candidate for review.
		return s.create(db, orgID, id, opts)
	}

	updates := map[string]any{"deleted_at": nil, "deleted_reason": ""}
	if err := db.Unscoped().Model(&models.Contact{}).
		Where("id = ?", contact.ID).Updates(updates).Error; err != nil {
		return nil, "", err
	}
	contact.DeletedAt.Valid = false
	contact.DeletedReason = ""

	s.touchName(db, contact, opts)
	s.publish(db, orgID, contact, "contact.restored", opts.Actor)
	return contact, OutcomeRestored, nil
}

// touchName updates the stored profile name when the caller is allowed to.
func (s *Service) touchName(db *gorm.DB, contact *models.Contact, opts ResolveOpts) {
	if !opts.UpdateName || opts.ProfileName == "" || contact.ProfileName == opts.ProfileName {
		return
	}
	if err := db.Model(&models.Contact{}).Where("id = ?", contact.ID).
		Update("profile_name", opts.ProfileName).Error; err == nil {
		contact.ProfileName = opts.ProfileName
	}
}

func (s *Service) create(db *gorm.DB, orgID uuid.UUID, id Identity, opts ResolveOpts) (*models.Contact, Outcome, error) {
	// Stored in international form when the organization has a country
	// code: "0321…" is not a number WhatsApp can deliver to, and storing it
	// as typed made every later send to the contact fail.
	phone := phoneutil.NormalizeWithCountry(id.Phone, opts.DefaultCountryCode)
	if phone == "" {
		phone = strings.TrimSpace(id.Phone)
	}

	contact := &models.Contact{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  orgID,
		PhoneNumber:     phone,
		PhoneNormalized: phoneutil.NormalizeWithCountry(id.Phone, opts.DefaultCountryCode),
		BSUID:           id.BSUID,
		ProfileName:     opts.ProfileName,
		Source:          opts.Source,
		WhatsAppAccount: opts.WhatsAppAccount,
	}

	// The row, its system fields and contact.created commit together (COR-11):
	// a crash between them used to leave a contact with no lifecycle stage, or
	// one no automation or webhook ever heard about.
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(contact).Error; err != nil {
			return err
		}
		// A savepoint, so a system field that cannot be written (a retired
		// option, a concurrent writer) is skipped without aborting the
		// transaction that creates the contact.
		_ = tx.Transaction(func(sp *gorm.DB) error {
			return s.seedSystemFields(sp, orgID, contact, opts.Source)
		})
		return s.publishTx(tx, orgID, contact, "contact.created", opts.Actor)
	})
	if err != nil {
		// Another worker may have created it between our lookup and insert.
		if existing, lookupErr := s.lookup(db, orgID, id, opts.DefaultCountryCode); lookupErr == nil && existing != nil {
			if !existing.DeletedAt.Valid {
				return existing, OutcomeFound, nil
			}
		}
		return nil, "", err
	}

	return contact, OutcomeCreated, nil
}

// seedSystemFields gives a brand-new contact the system field values plan 01
// defines: the "new" lifecycle stage, and the source it arrived from.
//
// Without the stage the field is simply absent until somebody edits the
// contact by hand, so the lifecycle funnel starts at whatever stage people
// remembered to set and a segment on "new" never matches the contacts that
// actually are.
//
// The source needs writing here for a subtler reason. It is kept in two
// places: the contacts.source column, which segments filter on, and the
// built-in "source" field, which the CRM reports read. Only the column was
// ever written, so "new contacts by source" reported every contact as unknown
// while a segment on the same attribute matched them correctly — one of those
// two answers being wrong is worse than the attribute not existing, because
// both look authoritative.
//
// A failure is logged by the caller's error path, not returned: the contact
// exists and the message that created it must not be lost over a default.
func (s *Service) seedSystemFields(db *gorm.DB, orgID uuid.UUID, contact *models.Contact, source string) error {
	if err := s.setSystemField(db, orgID, contact.ID, models.FieldKeyLifecycleStage, models.LifecycleNew); err != nil {
		return err
	}
	if source != "" {
		return s.setSystemField(db, orgID, contact.ID, models.FieldKeySource, source)
	}
	return nil
}

// setSystemField writes one built-in dropdown value for a new contact.
func (s *Service) setSystemField(db *gorm.DB, orgID, contactID uuid.UUID, key, value string) error {
	var def models.CustomFieldDefinition
	if err := db.Where("organization_id = ? AND entity_type = ? AND key = ?",
		orgID, models.FieldEntityContact, key).
		First(&def).Error; err != nil {
		// Organizations seeded before plan 01 may not have the field yet.
		return nil
	}

	// Both built-ins are dropdowns and system fields cannot be re-typed, so
	// anything else means the field was replaced by hand; writing an option
	// into it would put the value in a column the field does not read.
	// An organization may also have retired an option the product still
	// emits, and storing it anyway would produce a value the field's own
	// editor cannot show and no filter can select.
	if def.Type != models.FieldTypeDropdown || !def.HasOption(value) {
		s.logf("contacts: field %q does not offer %q, leaving it unset", key, value)
		return nil
	}

	row := models.CustomFieldValue{
		OrganizationID: orgID,
		EntityType:     models.FieldEntityContact,
		EntityID:       contactID,
		FieldID:        def.ID,
		ValueOption:    ptrString(value),
	}
	// A conflict is a concurrent writer setting it first, which is fine; the
	// caller runs this in a savepoint and ignores the error.
	return db.Where("organization_id = ? AND entity_type = ? AND entity_id = ? AND field_id = ?",
		orgID, models.FieldEntityContact, contactID, def.ID).
		FirstOrCreate(&row).Error
}

func ptrString(s string) *string { return &s }

// Delete soft-deletes a contact, recording why so a later inbound message knows
// whether restoring is allowed.
//
// Deleting a contact also ends the work in flight for them (plan 10, S2). A
// deleted contact that still owned an open conversation, a queued transfer and
// a half-finished chatbot session left the conversation in an agent's inbox
// with no contact behind it, kept a place in the transfer queue that could
// never be picked up, and armed a prompt node that would swallow the first
// message from whoever got that number next. Tasks and deals are deliberately
// kept: they are a person's work, and deleting the customer record should not
// silently destroy someone's to-do list — they are hidden from lists until the
// contact comes back.
func (s *Service) Delete(ctx context.Context, orgID, contactID uuid.UUID, reason string, actor crmevents.Actor) error {
	return s.DeleteWith(ctx, orgID, contactID, reason, actor, nil)
}

// DeleteWith is Delete with a hook that runs in the transaction marking the
// contact deleted, so a caller's record of the deletion — an audit row —
// commits with it or not at all (SEC-34). An error from the hook rolls the
// deletion back and is returned. A nil hook makes it Delete.
//
// Ending the work in flight and announcing the deletion stay after the
// commit: each is best-effort, and a failure there must not undo the delete.
func (s *Service) DeleteWith(ctx context.Context, orgID, contactID uuid.UUID, reason string, actor crmevents.Actor,
	inTx func(tx *gorm.DB, contact *models.Contact) error) error {
	db := s.DB.WithContext(ctx)

	var contact models.Contact
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("organization_id = ? AND id = ?", orgID, contactID).First(&contact).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Contact{}).Where("id = ?", contactID).
			Updates(map[string]any{
				"deleted_reason": reason,
				"deleted_at":     time.Now().UTC(),
			}).Error; err != nil {
			return err
		}
		if inTx != nil {
			return inTx(tx, &contact)
		}
		return nil
	}); err != nil {
		return err
	}

	// An address-book sync removes a contact from the phone's address book; it
	// says nothing about the conversation, which may still be live and is
	// restored automatically on the next message. Only a deliberate deletion
	// ends the work.
	if reason != ReasonAddressBookSync {
		s.endWorkInFlight(ctx, db, orgID, contactID, actor)
	}

	s.publish(db, orgID, &contact, "contact.deleted", actor)
	return nil
}

// endWorkInFlight closes what a deleted contact was in the middle of.
//
// Each step is best-effort and logged rather than fatal: the contact is already
// deleted, and refusing to finish because a chatbot session would not cancel
// would leave the product in a worse state than a stale session does.
func (s *Service) endWorkInFlight(ctx context.Context, db *gorm.DB, orgID, contactID uuid.UUID, actor crmevents.Actor) {
	// A live session is a half-asked question. Cancelling it means the next
	// message from that number starts a conversation rather than being read as
	// an answer to a prompt nobody remembers.
	//
	// This runs before the conversation is resolved, because resolving also
	// ends the session — as *completed*, which is the right word for a
	// conversation somebody finished and the wrong one for a contact that was
	// deleted out from under it.
	//
	// A transfer whose contact no longer exists cannot be picked up. Expiring
	// it frees the queue position and the unique active-transfer index. It
	// goes through the transfer service, the one in-flight cleanup path, so the
	// expiry is mirrored onto the conversation and announced (batch I).
	//
	// Sessions end through chatbot.Sessions, the one path that ends a session
	// (DUP-11): tracking cleared and chatbot.session_ended published with it.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if _, err := chatbot.NewSessions(s.DB).EndForContactTx(tx, orgID, contactID,
			models.SessionStatusCancelled, chatbot.ReasonContactDeleted); err != nil {
			s.logf("contacts: cancelling chatbot sessions for deleted contact %s: %v", contactID, err)
			return err
		}
		if _, err := transfers.ExpireForContactTx(tx, orgID, contactID, ""); err != nil {
			s.logf("contacts: expiring transfers for deleted contact %s: %v", contactID, err)
			return err
		}
		return nil
	}); err != nil {
		s.logf("contacts: ending work in flight for deleted contact %s: %v", contactID, err)
	}

	// The conversation is closed through the conversation service so there is
	// exactly one place that moves a conversation to resolved, with the events
	// and counters that go with it (S5).
	if s.Conversations != nil {
		if _, err := s.Conversations.Resolve(ctx, orgID, contactID, models.ResolutionContactDeleted, actor); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			s.logf("contacts: resolving conversation for deleted contact %s: %v", contactID, err)
		}
	}
}

// Restore undoes a soft delete explicitly, on a person's instruction. Unlike
// the automatic path in Resolve it does not care why the contact was deleted,
// because someone is asking for it directly.
func (s *Service) Restore(ctx context.Context, orgID, contactID uuid.UUID, actor crmevents.Actor) error {
	db := s.DB.WithContext(ctx)

	var contact models.Contact
	if err := db.Unscoped().Where("organization_id = ? AND id = ?", orgID, contactID).
		First(&contact).Error; err != nil {
		return err
	}
	if contact.MergedIntoID != nil {
		return fmt.Errorf("contacts: %s was merged and cannot be restored", contactID)
	}

	if err := db.Unscoped().Model(&models.Contact{}).Where("id = ?", contactID).
		Updates(map[string]any{"deleted_at": nil, "deleted_reason": ""}).Error; err != nil {
		return err
	}

	s.publish(db, orgID, &contact, "contact.restored", actor)
	return nil
}

// publish records a lifecycle event. Failures are logged by the relay rather
// than failing the operation the caller asked for; the event types that are not
// yet in the catalog are skipped silently by design.
func (s *Service) publish(db *gorm.DB, orgID uuid.UUID, contact *models.Contact, eventType string, actor crmevents.Actor) {
	if !crmevents.IsKnown(eventType) {
		return
	}
	if actor.Type == "" {
		actor = crmevents.SystemActor()
	}
	_ = crmevents.PublishTx(db, contactEvent(orgID, contact, eventType, actor))
}

// publishTx is publish for a caller that must fail with the event: the
// contact and its contact.created commit together or not at all.
func (s *Service) publishTx(tx *gorm.DB, orgID uuid.UUID, contact *models.Contact, eventType string, actor crmevents.Actor) error {
	if actor.Type == "" {
		actor = crmevents.SystemActor()
	}
	return crmevents.PublishTx(tx, contactEvent(orgID, contact, eventType, actor))
}

func contactEvent(orgID uuid.UUID, contact *models.Contact, eventType string, actor crmevents.Actor) crmevents.Event {
	return crmevents.New(orgID, eventType, actor, map[string]any{
		"contact_id":       contact.ID.String(),
		"contact_phone":    contact.PhoneNumber,
		"contact_name":     contact.ProfileName,
		"whatsapp_account": contact.WhatsAppAccount,
		// The contact.created trigger's "sources" filter reads this (COR-06).
		"source": contact.Source,
	}).ForContact(contact.ID)
}
