// Package messaging holds the rules that decide whether an outbound message is
// allowed, and why not when it is not (plan 00, F10 / plan 10, S4).
//
// Four code paths sent WhatsApp messages — the chat handler, the template API,
// the campaign worker and the automation action library — and each re-derived
// the rules for itself. They disagreed in ways nobody could see from any one of
// them:
//
//   - The 24-hour service window was enforced for automation sends and not for
//     the chat handler, which let Meta reject the message instead and surfaced
//     an opaque API error to the agent.
//   - The marketing opt-out check was written out three times, against three
//     slightly different spellings of the category comparison.
//   - The worker checked approval at start, the handler at send, and automation
//     not at all, so a template unapproved between the two moments produced a
//     different failure in each caller.
//
// These are pure functions over the records, not a transport: the transport
// legitimately differs between an HTTP request that can stream an upload and a
// worker that cannot. What must not differ is the answer to "may we send this?"
package messaging

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/templateutil"
)

// ServiceWindow is how long after a customer's last message WhatsApp allows a
// free-form reply. Outside it only an approved template may be sent.
const ServiceWindow = 24 * time.Hour

// Send refusals. Typed so a caller can turn each into the right thing: a 400
// with a readable message for an agent, a permanent recipient failure for the
// worker, a recorded skip reason for an automation run.
var (
	// ErrTemplateMissing: the template was deleted, or never existed.
	ErrTemplateMissing = errors.New("messaging: template not found")

	// ErrTemplateNotApproved: Meta has not approved it, or moved it out of
	// APPROVED after a quality review.
	ErrTemplateNotApproved = errors.New("messaging: template is not approved")

	// ErrMarketingOptOut: this contact asked not to receive marketing.
	ErrMarketingOptOut = errors.New("messaging: contact has opted out of marketing messages")

	// ErrOutsideServiceWindow: more than 24 hours since the customer wrote.
	ErrOutsideServiceWindow = errors.New("messaging: the 24-hour service window has closed for this contact; use a template instead")

	// ErrMissingParams: the template has variables the caller did not fill.
	ErrMissingParams = errors.New("messaging: template parameters are missing")

	// ErrNoRecipient: no phone number and no BSUID to send to.
	ErrNoRecipient = errors.New("messaging: contact has no address to send to")
)

// MissingParamsError names which parameters were not supplied.
//
// "Template parameters are missing" sends an author back to compare the
// template against their payload by hand; naming them does not.
type MissingParamsError struct {
	Names []string
}

func (e *MissingParamsError) Error() string {
	return fmt.Sprintf("messaging: missing template parameters: %s", strings.Join(e.Names, ", "))
}

func (e *MissingParamsError) Unwrap() error { return ErrMissingParams }

// WithinServiceWindow reports whether a free-form reply is still allowed.
//
// The window is opened by the customer, so it is measured from the last
// message the customer sent (last_inbound_at), never from last_message_at,
// which every outbound send also bumps (COR-02). Reading the latter let a
// campaign or bot send "open" the window for the next 24 hours, and Meta then
// rejected the free-form message with an error nobody could act on.
//
// A contact who has never written is outside it: a contact created by an
// import or a campaign has not opened one.
func WithinServiceWindow(contact *models.Contact, now time.Time) bool {
	if contact == nil || contact.LastInboundAt == nil {
		return false
	}
	return now.Sub(*contact.LastInboundAt) < ServiceWindow
}

// IsMarketing reports whether a template counts as marketing.
//
// Case-insensitive because Meta's category arrives capitalised and the value
// has been stored both ways over the product's life; a case-sensitive
// comparison here silently stopped honouring opt-outs for the other spelling.
func IsMarketing(template *models.Template) bool {
	return template != nil && strings.EqualFold(template.Category, "MARKETING")
}

// CheckFreeText reports whether a free-form message may be sent.
func CheckFreeText(contact *models.Contact, now time.Time) error {
	if err := checkRecipient(contact); err != nil {
		return err
	}
	if !WithinServiceWindow(contact, now) {
		return ErrOutsideServiceWindow
	}
	return nil
}

// TemplateValues are the values a caller has for a template's variables.
//
// Body is keyed the way the template names its variables ("1", "2" for a
// positional template, words for a named one); a positional key also fills
// the variable in that position, the way the transport resolves them. Header
// holds the value of a TEXT header's one variable and falls back to Body.
// Buttons is keyed by the button's index ("0", "1", …).
type TemplateValues struct {
	Body    map[string]string
	Header  map[string]string
	Buttons map[string]string
}

// CheckTemplate reports whether a template may be sent to a contact.
//
// It is the one place that decides approval, marketing consent and missing
// values (COR-37). Every send path passes the values it is about to send; nil
// skips the value check, which only a caller with no values yet (a preview)
// should do.
func CheckTemplate(template *models.Template, contact *models.Contact, values *TemplateValues) error {
	if template == nil {
		return ErrTemplateMissing
	}
	if err := checkRecipient(contact); err != nil {
		return err
	}
	if !strings.EqualFold(template.Status, "APPROVED") {
		return ErrTemplateNotApproved
	}
	// Opt-out applies to marketing only: a delivery notification or a
	// one-time password is not what somebody opted out of.
	if IsMarketing(template) && contact.MarketingOptOut {
		return ErrMarketingOptOut
	}
	if values != nil {
		if missing := MissingValues(template, *values); len(missing) > 0 {
			return &MissingParamsError{Names: missing}
		}
	}
	return nil
}

// MissingParams lists the template's body parameters the caller did not fill.
//
// Meta rejects the whole send when a parameter is absent, so finding out here
// turns a failed delivery into a message the author can act on. A variable is
// filled by its own name or, failing that, by its position — the same rule
// the transport uses to build the components.
func MissingParams(template *models.Template, params map[string]string) []string {
	if template == nil {
		return nil
	}

	names := BodyParamNames(template)
	values := templateutil.ResolveParamsFromMap(names, params)
	missing := make([]string, 0)
	for i, name := range names {
		if i >= len(values) || strings.TrimSpace(values[i]) == "" {
			missing = append(missing, name)
		}
	}
	return missing
}

// MissingValues lists every variable of the template the caller did not fill:
// body parameters, the TEXT header's variable, and each button that needs a
// value at send time.
//
// The template API, the automation action and the campaign worker each had a
// loop of their own, and they disagreed about headers and buttons: a template
// with a dynamic URL button worked from the API and was rejected by Meta when
// a campaign sent it.
func MissingValues(template *models.Template, values TemplateValues) []string {
	if template == nil {
		return nil
	}
	missing := MissingParams(template, values.Body)

	if strings.EqualFold(template.HeaderType, "TEXT") {
		names := templateutil.ExtParamNames(template.HeaderContent)
		switch {
		case len(names) > 1:
			// Meta allows one; a template stored with more cannot be sent.
			missing = append(missing, "header parameter (Meta allows only one header variable)")
		case len(names) == 1:
			name := names[0]
			if strings.TrimSpace(values.Header[name]) == "" && strings.TrimSpace(values.Body[name]) == "" {
				missing = append(missing, "header parameter "+name)
			}
		}
	}

	for _, index := range DynamicButtonIndexes(template) {
		if strings.TrimSpace(values.Buttons[index]) == "" {
			missing = append(missing, "button "+index+" parameter")
		}
	}
	return missing
}

// DynamicButtonIndexes returns the indexes of the template's buttons that need
// a value at send time: URL buttons whose link carries a variable, and OTP
// buttons, which carry the code.
func DynamicButtonIndexes(template *models.Template) []string {
	if template == nil {
		return nil
	}
	var out []string
	for i, raw := range template.Buttons {
		btn, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := btn["type"].(string)
		switch strings.ToUpper(kind) {
		case "URL":
			if link, _ := btn["url"].(string); strings.Contains(link, "{{") {
				out = append(out, strconv.Itoa(i))
			}
		case "OTP":
			out = append(out, strconv.Itoa(i))
		}
	}
	return out
}

// FillOTPButton gives an authentication template's OTP button the code when
// the caller passed it only as body parameter "1", which is how callers have
// always sent a one-time password. Explicit button values are left alone.
func FillOTPButton(template *models.Template, body, buttons map[string]string) map[string]string {
	if template == nil || !strings.EqualFold(template.Category, "AUTHENTICATION") || len(buttons) > 0 {
		return buttons
	}
	code := body["1"]
	if code == "" {
		return buttons
	}
	for i, raw := range template.Buttons {
		btn, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := btn["type"].(string); strings.EqualFold(kind, "OTP") {
			return map[string]string{strconv.Itoa(i): code}
		}
	}
	return buttons
}

// UserMessage turns a send refusal into a sentence for the person who tried
// to send. The sentinel errors read like log lines; an agent needs to know
// what to do next.
func UserMessage(err error) string {
	var missing *MissingParamsError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrOutsideServiceWindow):
		return "This customer last wrote more than 24 hours ago. Send an approved template instead."
	case errors.Is(err, ErrTemplateNotApproved):
		return "This template isn't approved by WhatsApp yet, so it can't be sent."
	case errors.Is(err, ErrTemplateMissing):
		return "That template no longer exists."
	case errors.Is(err, ErrMarketingOptOut):
		return "This customer has opted out of marketing messages."
	case errors.Is(err, ErrNoRecipient):
		return "This contact has no WhatsApp number to send to."
	case errors.As(err, &missing):
		return "Fill in every template value before sending. Missing: " + strings.Join(missing.Names, ", ") + "."
	}
	return err.Error()
}

// IsRefusal reports whether err is a policy refusal (the send was not
// allowed) rather than a failure to deliver.
func IsRefusal(err error) bool {
	for _, target := range []error{ErrTemplateMissing, ErrTemplateNotApproved, ErrMarketingOptOut,
		ErrOutsideServiceWindow, ErrMissingParams, ErrNoRecipient} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// BodyParamNames returns the parameter names a template's body uses.
//
// It delegates to templateutil, which is the extractor the campaign worker and
// the template editor already share — a second implementation here would
// disagree with them about some template nobody has written yet, and that
// disagreement would show up as a send Meta rejects.
//
// Positional templates name them "1", "2", …; named templates use words. Both
// come back as written, because that is how the recipient rows key them.
func BodyParamNames(template *models.Template) []string {
	if template == nil {
		return nil
	}
	return templateutil.ExtParamNames(template.BodyContent)
}

func checkRecipient(contact *models.Contact) error {
	if contact == nil || (strings.TrimSpace(contact.PhoneNumber) == "" && strings.TrimSpace(contact.BSUID) == "") {
		return ErrNoRecipient
	}
	return nil
}
