// Package automation reacts to CRM changes (plan 08).
//
// Keyword rules and chatbot flows already answer messages. Nothing reacted to
// the record itself changing — a tag added, a task going overdue, a customer
// going quiet for a week — so the follow-up that matters most was the one
// somebody had to remember.
package automation

import (
	"fmt"
	"sort"
	"strings"

	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/shridarpatil/whatomate/internal/crmevents"
)

// Trigger kinds.
const (
	KindEvent = "event"
	KindTime  = "time"
)

// Time trigger types. These have no event behind them; a scheduled job looks
// for the condition and synthesises one.
const (
	TriggerNoCustomerReply = "time.no_customer_reply"
	TriggerNoAgentReply    = "time.no_agent_reply"
	TriggerDateField       = "time.date_field"
)

// Trigger describes one thing a rule can react to.
type Trigger struct {
	Type string `json:"type"`
	Kind string `json:"kind"`
	// Group buckets triggers in the builder's select.
	Group string `json:"group"`
	// ConfigKeys names the settings this trigger accepts, so the UI can render
	// the right form and the API can reject anything else.
	ConfigKeys []string `json:"config_keys"`
}

// timeTriggers are the triggers with no event behind them: a scheduled job
// looks for the condition and synthesises one, so they live here rather than
// in the event catalog.
var timeTriggers = map[string]Trigger{
	TriggerNoCustomerReply: {Type: TriggerNoCustomerReply, Kind: KindTime, Group: "time", ConfigKeys: []string{"after", "statuses"}},
	TriggerNoAgentReply:    {Type: TriggerNoAgentReply, Kind: KindTime, Group: "time", ConfigKeys: []string{"after"}},
	TriggerDateField:       {Type: TriggerDateField, Kind: KindTime, Group: "time", ConfigKeys: []string{"field", "offset_days", "at_local_hour"}},
}

// triggers is every trigger the product can honour today.
//
// Event triggers come from the event catalog (crmevents, DUP-14), which is the
// only list of events: an event is a trigger when its catalog entry says so,
// with the group and settings recorded there. That is deliberately a subset of
// the catalog — an event that exists is not automatically something it is safe
// to automate on. Message arrival in particular is left out, because keyword
// rules and chatbot flows already own live message handling and two bots
// answering one message is worse than none.
var triggers = buildTriggers()

func buildTriggers() map[string]Trigger {
	out := make(map[string]Trigger, len(timeTriggers)+32)
	for _, spec := range crmevents.Specs() {
		if spec.Trigger == nil {
			continue
		}
		out[spec.Type] = Trigger{
			Type:       spec.Type,
			Kind:       KindEvent,
			Group:      spec.Trigger.Group,
			ConfigKeys: spec.Trigger.ConfigKeys(),
		}
	}
	for key, t := range timeTriggers {
		out[key] = t
	}
	return out
}

// LookupTrigger returns a trigger by type.
func LookupTrigger(triggerType string) (Trigger, bool) {
	t, ok := triggers[triggerType]
	return t, ok
}

// Triggers lists every trigger, sorted by group then type so the builder's
// select reads in a stable order.
func Triggers() []Trigger {
	out := make([]Trigger, 0, len(triggers))
	for _, t := range triggers {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Type < out[j].Type
	})
	return out
}

// Actions lists every action a rule may perform.
func Actions() []string { return crmactions.Types() }

// IsTimeTrigger reports whether a trigger is driven by the scheduler.
func IsTimeTrigger(triggerType string) bool {
	t, ok := triggers[triggerType]
	return ok && t.Kind == KindTime
}

// validateTriggerConfig rejects settings the trigger does not understand.
//
// Silently ignoring an unknown key is how a rule ends up firing far more often
// than its author believes: they filtered on something the engine never read.
func validateTriggerConfig(triggerType string, cfg map[string]any) error {
	trigger, ok := triggers[triggerType]
	if !ok {
		return fmt.Errorf("automation: %q is not a trigger", triggerType)
	}

	allowed := make(map[string]bool, len(trigger.ConfigKeys))
	for _, key := range trigger.ConfigKeys {
		allowed[key] = true
	}
	unknown := make([]string, 0)
	for key := range cfg {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("automation: %s does not understand %s",
			triggerType, strings.Join(unknown, ", "))
	}

	// Time triggers cannot work without the thing they measure.
	switch triggerType {
	case TriggerNoCustomerReply, TriggerNoAgentReply:
		if _, ok := crmactions.Config(cfg).Duration("after"); !ok {
			return fmt.Errorf("automation: %s needs an \"after\" duration", triggerType)
		}
	case TriggerDateField:
		if strings.TrimSpace(fmt.Sprint(cfg["field"])) == "" || cfg["field"] == nil {
			return fmt.Errorf("automation: %s needs a date field", triggerType)
		}
	}
	return nil
}
