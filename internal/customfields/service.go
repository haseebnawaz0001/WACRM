package customfields

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Service reads definitions and reads/writes values.
type Service struct {
	DB *gorm.DB
}

// New builds a Service.
func New(db *gorm.DB) *Service { return &Service{DB: db} }

// Definitions returns an organization's field definitions in display order.
//
// Archived fields are included: their values still have to render on records
// that carry them, and hiding the definition would leave the value unlabelled.
func (s *Service) Definitions(ctx context.Context, orgID uuid.UUID, entityType string) ([]models.CustomFieldDefinition, error) {
	var out []models.CustomFieldDefinition
	err := s.DB.WithContext(ctx).
		Where("organization_id = ? AND entity_type = ?", orgID, entityTypeOrContact(entityType)).
		Order("position, label").
		Find(&out).Error
	return out, err
}

// DefinitionsByKey indexes an organization's definitions by key.
func (s *Service) DefinitionsByKey(ctx context.Context, orgID uuid.UUID, entityType string) (map[string]models.CustomFieldDefinition, error) {
	defs, err := s.Definitions(ctx, orgID, entityType)
	if err != nil {
		return nil, err
	}
	out := make(map[string]models.CustomFieldDefinition, len(defs))
	for _, d := range defs {
		out[d.Key] = d
	}
	return out, nil
}

// Values returns one entity's field values keyed by field key.
func (s *Service) Values(ctx context.Context, orgID, entityID uuid.UUID, entityType string) (map[string]any, error) {
	byEntity, err := s.ValuesFor(ctx, orgID, []uuid.UUID{entityID}, entityType)
	if err != nil {
		return nil, err
	}
	if values, ok := byEntity[entityID]; ok {
		return values, nil
	}
	return map[string]any{}, nil
}

// ValuesFor returns field values for several entities at once.
//
// The list and chat panel both need values for a whole page of contacts.
// Fetching them per row is the N+1 that made the contacts list slow, so this
// takes the whole page in one query.
func (s *Service) ValuesFor(ctx context.Context, orgID uuid.UUID, entityIDs []uuid.UUID, entityType string) (map[uuid.UUID]map[string]any, error) {
	out := make(map[uuid.UUID]map[string]any, len(entityIDs))
	if len(entityIDs) == 0 {
		return out, nil
	}

	defs, err := s.Definitions(ctx, orgID, entityType)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]models.CustomFieldDefinition, len(defs))
	for _, d := range defs {
		byID[d.ID] = d
	}

	var rows []models.CustomFieldValue
	if err := s.DB.WithContext(ctx).
		Where("organization_id = ? AND entity_type = ? AND entity_id IN ?",
			orgID, entityTypeOrContact(entityType), entityIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}

	for _, row := range rows {
		def, ok := byID[row.FieldID]
		if !ok {
			// A value whose definition is gone has nothing to render it.
			continue
		}
		if out[row.EntityID] == nil {
			out[row.EntityID] = map[string]any{}
		}
		out[row.EntityID][def.Key] = exportValue(def, row)
	}
	return out, nil
}

// exportValue renders a stored value in the shape the API returns.
func exportValue(def models.CustomFieldDefinition, row models.CustomFieldValue) any {
	switch def.Type {
	case models.FieldTypeNumber:
		if row.ValueNumber != nil {
			return *row.ValueNumber
		}
	case models.FieldTypeDate:
		if row.ValueDate != nil {
			return row.ValueDate.Format("2006-01-02")
		}
	case models.FieldTypeDropdown:
		if row.ValueOption != nil {
			return *row.ValueOption
		}
	default:
		if row.ValueText != nil {
			return *row.ValueText
		}
	}
	return nil
}

// Change is one field whose stored value moved.
type Change struct {
	Key  string
	From any
	To   any
}

// SetOptions says who is making a change and whether it is announced.
type SetOptions struct {
	// Actor is recorded on the field_changed / lifecycle_stage_changed events.
	Actor crmevents.Actor
	// Quiet writes without events. Only for data migrations (promoting a
	// metadata key to a field), where thousands of "changed" events would
	// describe no change anybody made.
	Quiet bool
}

// SetValues validates and stores a set of field values for one entity.
//
// Values are written in the caller's transaction so they commit with whatever
// change prompted them. Unknown keys are rejected rather than ignored: silently
// dropping a field the caller believed they set is the kind of failure nobody
// notices until the data is missing.
//
// For a contact, every changed field is announced in the same transaction:
// contact.field_changed with its old and new value, and
// contact.lifecycle_stage_changed when it is the lifecycle stage (review
// COR-29, DUP-04). Announcing here rather than in each caller is what stops a
// chatbot, an import or a hand edit from changing a field silently. The actor
// is the user when actorID is set, otherwise the system.
//
// It returns the keys whose stored value actually changed.
func (s *Service) SetValues(tx *gorm.DB, orgID, entityID uuid.UUID, entityType string, values map[string]any, actorID *uuid.UUID) ([]string, error) {
	actor := crmevents.SystemActor()
	if actorID != nil {
		actor = crmevents.UserActor(*actorID, "")
	}
	changes, err := s.Set(tx, orgID, entityID, entityType, values, actorID, SetOptions{Actor: actor})
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(changes))
	for i, c := range changes {
		keys[i] = c.Key
	}
	return keys, nil
}

// Set is SetValues with an explicit actor, returning each change's old and
// new value.
func (s *Service) Set(tx *gorm.DB, orgID, entityID uuid.UUID, entityType string, values map[string]any, updatedBy *uuid.UUID, opts SetOptions) ([]Change, error) {
	if len(values) == 0 {
		return nil, nil
	}

	defs, err := s.DefinitionsByKey(tx.Statement.Context, orgID, entityType)
	if err != nil {
		return nil, err
	}

	var existing []models.CustomFieldValue
	if err := tx.Where("organization_id = ? AND entity_type = ? AND entity_id = ?",
		orgID, entityTypeOrContact(entityType), entityID).Find(&existing).Error; err != nil {
		return nil, err
	}
	current := make(map[uuid.UUID]models.CustomFieldValue, len(existing))
	for _, row := range existing {
		current[row.FieldID] = row
	}

	// Sorted so events and results come out in a stable order.
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	changes := make([]Change, 0, len(values))
	for _, key := range keys {
		raw := values[key]
		def, ok := defs[key]
		if !ok {
			return nil, reject(key, "no such field")
		}
		if def.IsArchived() {
			return nil, reject(key, "field is archived and cannot be edited")
		}

		coerced, err := Coerce(def, raw)
		if err != nil {
			return nil, err
		}

		prev, hadValue := current[def.ID]
		if hadValue && sameValue(def, prev, coerced) {
			continue
		}
		var from any
		if hadValue {
			from = exportValue(def, prev)
		}

		if coerced.IsEmpty() {
			if !hadValue {
				continue
			}
			// Clearing removes the row rather than storing four NULLs, so
			// "has a value" stays a simple existence check.
			if err := tx.Where("id = ?", prev.ID).Delete(&models.CustomFieldValue{}).Error; err != nil {
				return nil, err
			}
			changes = append(changes, Change{Key: key, From: from})
			continue
		}

		row := models.CustomFieldValue{
			ID:             uuid.New(),
			OrganizationID: orgID,
			EntityType:     entityTypeOrContact(entityType),
			EntityID:       entityID,
			FieldID:        def.ID,
			UpdatedByID:    updatedBy,
			UpdatedAt:      time.Now().UTC(),
		}
		coerced.Apply(&row)

		// One row per (entity, field): the upsert is what makes concurrent
		// edits from the chat panel and the profile page converge instead of
		// creating a second value.
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "entity_type"}, {Name: "entity_id"}, {Name: "field_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"value_text", "value_number", "value_date", "value_option",
				"updated_by_id", "updated_at",
			}),
		}).Create(&row).Error; err != nil {
			return nil, err
		}
		changes = append(changes, Change{Key: key, From: from, To: exportValue(def, row)})
	}

	if !opts.Quiet && entityTypeOrContact(entityType) == models.FieldEntityContact {
		if err := publishChanges(tx, orgID, entityID, opts.Actor, changes); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// publishChanges records the field events in the caller's transaction, so the
// value and its announcement commit together. An Origin on the transaction's
// context (an automation run) is stamped on by PublishTx.
func publishChanges(tx *gorm.DB, orgID, contactID uuid.UUID, actor crmevents.Actor, changes []Change) error {
	if actor.Type == "" {
		actor = crmevents.SystemActor()
	}
	for _, c := range changes {
		events := []crmevents.Event{crmevents.New(orgID, "contact.field_changed", actor, map[string]any{
			"field": c.Key, "from": c.From, "to": c.To,
		})}
		// "Became a customer" gets its own event because it is the change
		// reporting counts and automation reacts to.
		if c.Key == models.FieldKeyLifecycleStage {
			events = append(events, crmevents.New(orgID, "contact.lifecycle_stage_changed", actor, map[string]any{
				"stage": c.To, "from": c.From, "to": c.To,
			}))
		}
		for _, event := range events {
			if err := crmevents.PublishTx(tx, event.ForContact(contactID)); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameValue reports whether a stored row already holds the coerced value.
func sameValue(def models.CustomFieldDefinition, row models.CustomFieldValue, v Value) bool {
	switch def.Type {
	case models.FieldTypeNumber:
		return equalFloat(row.ValueNumber, v.Number)
	case models.FieldTypeDate:
		return equalDate(row.ValueDate, v.Date)
	case models.FieldTypeDropdown:
		return equalString(row.ValueOption, v.Option)
	default:
		return equalString(row.ValueText, v.Text)
	}
}

func equalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalDate(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Format("2006-01-02") == b.Format("2006-01-02")
}

func entityTypeOrContact(entityType string) string {
	if entityType == "" {
		return models.FieldEntityContact
	}
	return entityType
}
