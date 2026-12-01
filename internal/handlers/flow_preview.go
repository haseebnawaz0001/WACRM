package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/templating"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// The flow builder's preview asks the server what the real bot would do at a
// node, instead of re-implementing the bot in the browser (review SEC-21,
// DUP-15, DUP-16, DUP-20).
//
// One request evaluates every item a preview step needs (the node's condition,
// its message text, its set-variable templates), so a step costs one round
// trip. Every item goes through the same function the runtime calls:
// evaluateConditionExpression, processTemplate, evaluateTimingSchedule and
// contactquery.MatchesContact.

const (
	maxFlowPreviewItems       = 50
	maxFlowPreviewTemplateLen = 20000
)

var errNoCRMCondition = errors.New("crm_condition: no filter or segment configured")

// Preview item kinds.
const (
	flowPreviewCondition    = "condition"
	flowPreviewTemplate     = "template"
	flowPreviewTiming       = "timing"
	flowPreviewCRMCondition = "crm_condition"
)

// FlowPreviewItem is one thing to evaluate.
type FlowPreviewItem struct {
	// ID is echoed back so the caller can match results to items.
	ID   string `json:"id"`
	Kind string `json:"kind"`

	// condition
	Expression string `json:"expression,omitempty"`

	// template. Scope "session" renders against the session variables alone,
	// as the runtime's set_variable node does; anything else renders against
	// the CRM namespace plus session variables, as message nodes do.
	Template string `json:"template,omitempty"`
	Scope    string `json:"scope,omitempty"`

	// timing
	Schedule []any `json:"schedule,omitempty"`

	// crm_condition: a contact filter or a saved segment, as on the node.
	Filter    map[string]any `json:"filter,omitempty"`
	SegmentID string         `json:"segment_id,omitempty"`
}

// FlowPreviewRequest is the body of POST /api/chatbot/flows/preview/evaluate.
type FlowPreviewRequest struct {
	// Variables are the preview session's variables.
	Variables map[string]any `json:"variables"`
	// ContactID, when set, fills the contact.* / conversation.* namespace
	// from a real contact the caller can see.
	ContactID string `json:"contact_id,omitempty"`
	// At overrides "now" for timing items (RFC 3339). Defaults to the
	// server's current time.
	At    string            `json:"at,omitempty"`
	Items []FlowPreviewItem `json:"items"`
}

// FlowPreviewResult is the answer for one item.
//
// Outcome is the edge the live bot would follow: "true"/"false" for
// conditions, "in_hours"/"out_of_hours" for timing. Text is the rendered
// template. Error is set when the item could not be evaluated; for a
// condition the runtime then takes the "false" edge, which Outcome reports.
type FlowPreviewResult struct {
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome,omitempty"`
	Text    string `json:"text,omitempty"`
	Error   string `json:"error,omitempty"`
}

// FlowPreviewResponse is the response body.
type FlowPreviewResponse struct {
	Results  []FlowPreviewResult `json:"results"`
	Timezone string              `json:"timezone"`
}

// PreviewFlowEvaluate evaluates preview items with the runtime's engines.
// It needs the same permission as editing a flow.
func (a *App) PreviewFlowEvaluate(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceFlowsChatbot, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req FlowPreviewRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}
	if len(req.Items) > maxFlowPreviewItems {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Too many items", nil, "")
	}

	now := time.Now()
	if req.At != "" {
		parsed, err := time.Parse(time.RFC3339, req.At)
		if err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid at (want RFC 3339)", nil, "")
		}
		now = parsed
	}

	// The CRM namespace, loaded the way canned responses load it: scoped to
	// the caller's organization and to the contacts they may see, with phone
	// masking for viewers who may not read the full record. A preview must
	// not become a way to read a contact the caller cannot open.
	var crm map[string]any
	var contact *models.Contact
	if req.ContactID != "" {
		contactID, err := uuid.Parse(req.ContactID)
		if err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact ID", nil, "")
		}
		var found models.Contact
		scoped := a.scopeAssignedContact(
			a.DB.Where("id = ? AND organization_id = ?", contactID, orgID), userID, orgID)
		if scoped.First(&found).Error != nil {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
		}
		contact = &found

		crm, err = a.flowCRMNamespace(orgID, crmcontext.Opts{
			ContactID:     found.ID,
			UserID:        &userID,
			IncludeFields: true,
			MaskPhone:     a.phoneMasker(orgID, userID),
		})
		if err != nil {
			a.Log.Error("flow preview could not build the CRM context", "error", err, "contact", found.ID)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load the contact", nil, "")
		}
	}

	session := req.Variables
	if session == nil {
		session = map[string]any{}
	}
	vars := flowVars(crm, session)
	loc := a.OrgLocation(orgID)

	results := make([]FlowPreviewResult, 0, len(req.Items))
	for _, item := range req.Items {
		results = append(results, a.evaluatePreviewItem(item, previewEnv{
			orgID:   orgID,
			contact: contact,
			vars:    vars,
			session: session,
			now:     now,
			loc:     loc,
		}))
	}

	return r.SendEnvelope(FlowPreviewResponse{Results: results, Timezone: loc.String()})
}

type previewEnv struct {
	orgID   uuid.UUID
	contact *models.Contact
	vars    map[string]any
	session map[string]any
	now     time.Time
	loc     *time.Location
}

func (a *App) evaluatePreviewItem(item FlowPreviewItem, env previewEnv) FlowPreviewResult {
	res := FlowPreviewResult{ID: item.ID}

	switch item.Kind {
	case flowPreviewCondition:
		if item.Expression == "" {
			// The runtime takes the false edge for a condition with no
			// expression.
			res.Outcome = "false"
			res.Error = "condition has no expression"
			return res
		}
		matched, err := evaluateConditionExpression(item.Expression, env.vars)
		if err != nil {
			res.Outcome = "false"
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Outcome = boolOutcome(matched)

	case flowPreviewTemplate:
		if len(item.Template) > maxFlowPreviewTemplateLen {
			res.Error = "template is too long"
			return res
		}
		data := env.vars
		if item.Scope == "session" {
			data = env.session
		}
		res.OK = true
		res.Text = templating.Process(item.Template, data)

	case flowPreviewTiming:
		res.OK = true
		res.Outcome = evaluateTimingSchedule(env.now, item.Schedule, env.loc, nil)

	case flowPreviewCRMCondition:
		if env.contact == nil {
			res.Outcome = "false"
			res.Error = "choose a sample contact to evaluate a CRM condition"
			return res
		}
		matched, err := a.previewCRMCondition(item, env)
		if err != nil {
			res.Outcome = "false"
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Outcome = boolOutcome(matched)

	default:
		res.Error = "unknown item kind"
	}
	return res
}

// previewCRMCondition answers a crm_condition node for the sample contact,
// resolving the filter or segment exactly as the runtime node does.
func (a *App) previewCRMCondition(item FlowPreviewItem, env previewEnv) (bool, error) {
	config := map[string]any{}
	if item.SegmentID != "" {
		config["segment_id"] = item.SegmentID
	}
	if len(item.Filter) > 0 {
		config["filter"] = item.Filter
	}
	filter, ok, err := a.crmConditionFilter(&ChatNode{Config: config}, env.orgID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, errNoCRMCondition
	}
	registry, err := a.contactRegistry(env.orgID)
	if err != nil {
		return false, err
	}
	return contactquery.MatchesContact(context.Background(), a.DB.Model(&models.Contact{}),
		registry, env.orgID, env.contact.ID, env.loc, filter)
}

func boolOutcome(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
