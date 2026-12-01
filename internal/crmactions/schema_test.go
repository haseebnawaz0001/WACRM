package crmactions_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/stretchr/testify/assert"
)

// sample is a valid value for a field of the given kind.
func sample(f crmactions.Field) any {
	switch f.Kind {
	case "uuid":
		return uuid.NewString()
	case "tags":
		return []any{"VIP"}
	case "duration":
		return map[string]any{"amount": 1.0, "unit": "days"}
	case "choice":
		return f.Options[0]
	case "number":
		return 1.0
	case "boolean":
		return true
	case "object":
		switch f.Key {
		case "recipients":
			return map[string]any{"contact_owner": true}
		case "owner":
			return map[string]any{"mode": "contact_owner"}
		}
		return map[string]any{}
	}
	if f.Key == "url" {
		return "https://example.com/hook"
	}
	return "x"
}

// active reports whether a field applies to a configuration: it has no
// condition, or every condition holds.
func active(f crmactions.Field, cfg crmactions.Config) bool {
	for key, want := range f.When {
		if cfg.Str(key) != want {
			return false
		}
	}
	return true
}

// configsFor builds one complete configuration per choice of each required
// choice field, so every conditional field gets exercised.
func configsFor(fields []crmactions.Field) []crmactions.Config {
	base := crmactions.Config{}
	var choice *crmactions.Field
	for i, f := range fields {
		if f.Kind == "choice" && f.Required && choice == nil {
			choice = &fields[i]
		}
	}
	options := []string{""}
	if choice != nil {
		options = choice.Options
	}

	out := make([]crmactions.Config, 0, len(options))
	for _, option := range options {
		cfg := crmactions.Config{}
		for k, v := range base {
			cfg[k] = v
		}
		if choice != nil {
			cfg[choice.Key] = option
		}
		for _, f := range fields {
			if !f.Required || (choice != nil && f.Key == choice.Key) {
				continue
			}
			if active(f, cfg) {
				cfg[f.Key] = sample(f)
			}
		}
		out = append(out, cfg)
	}
	return out
}

// The schema served to the builder must be the truth about Validate (DUP-18):
// a configuration with every required field set is accepted, and one missing
// any required field — or holding a choice the action does not offer — is not.
func TestSchema_AgreesWithValidate(t *testing.T) {
	schemas := crmactions.Schemas()
	for _, actionType := range crmactions.Types() {
		fields, ok := schemas[actionType]
		if !assert.True(t, ok && len(fields) > 0, "%s has no schema", actionType) {
			continue
		}
		for _, cfg := range configsFor(fields) {
			assert.NoError(t, crmactions.Validate(actionType, cfg), "%s should accept %v", actionType, cfg)

			for _, f := range fields {
				if !f.Required || !active(f, cfg) {
					continue
				}
				without := crmactions.Config{}
				for k, v := range cfg {
					if k != f.Key {
						without[k] = v
					}
				}
				assert.Error(t, crmactions.Validate(actionType, without),
					"%s accepts a configuration without its required %q", actionType, f.Key)

				if f.Kind == "choice" {
					bad := crmactions.Config{}
					for k, v := range cfg {
						bad[k] = v
					}
					bad[f.Key] = "not-an-option"
					assert.Error(t, crmactions.Validate(actionType, bad),
						"%s accepts %q outside its options", actionType, f.Key)
				}
			}
		}
	}
}
