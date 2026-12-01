package handlers

import (
	"context"
	stdcontext "context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/safehttp"
	"github.com/shridarpatil/whatomate/internal/templating"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// CustomActionRequest represents the request body for creating/updating a custom action
type CustomActionRequest struct {
	Name         string            `json:"name"`
	Icon         string            `json:"icon"`
	ActionType   models.ActionType `json:"action_type"` // webhook, url, javascript
	Config       map[string]any    `json:"config"`
	IsActive     bool              `json:"is_active"`
	DisplayOrder int               `json:"display_order"`
}

// CustomActionResponse represents the API response for a custom action
type CustomActionResponse struct {
	ID           uuid.UUID         `json:"id"`
	Name         string            `json:"name"`
	Icon         string            `json:"icon"`
	ActionType   models.ActionType `json:"action_type"`
	Config       map[string]any    `json:"config"`
	IsActive     bool              `json:"is_active"`
	DisplayOrder int               `json:"display_order"`
	CreatedAt    string            `json:"created_at"`
	UpdatedAt    string            `json:"updated_at"`
}

// ExecuteActionRequest represents the request to execute a custom action
type ExecuteActionRequest struct {
	ContactID string `json:"contact_id"`
}

// ActionResult represents the result of executing a custom action
type ActionResult struct {
	Success     bool           `json:"success"`
	Message     string         `json:"message,omitempty"`
	RedirectURL string         `json:"redirect_url,omitempty"`
	Clipboard   string         `json:"clipboard,omitempty"`
	Toast       *ToastConfig   `json:"toast,omitempty"`
	Data        map[string]any `json:"data,omitempty"`
}

// ToastConfig represents a toast notification configuration
type ToastConfig struct {
	Message string `json:"message"`
	Type    string `json:"type"` // success, error, info, warning
}

// Redirect token storage (in production, use Redis)
var (
	redirectTokens     = make(map[string]redirectToken)
	redirectTokenMutex sync.RWMutex
)

type redirectToken struct {
	URL       string
	ExpiresAt time.Time
}

// ListCustomActions returns all custom actions for the organization
func (a *App) ListCustomActions(r *fastglue.Request) error {
	orgID, userID, err := a.requireAnyPermission(r, perm(models.ResourceCustomActions, models.ActionRead), perm(models.ResourceChat, models.ActionRead))
	if err != nil {
		return nil
	}
	canSeeConfig := a.HasPermission(userID, models.ResourceCustomActions, models.ActionRead, orgID)

	pg := parsePagination(r)
	search := string(r.RequestCtx.QueryArgs().Peek("search"))

	query := a.DB.Model(&models.CustomAction{}).Where("organization_id = ?", orgID)

	// Apply search filter - search by name (case-insensitive)
	if search != "" {
		searchPattern := "%" + search + "%"
		query = query.Where("name ILIKE ?", searchPattern)
	}

	var total int64
	query.Count(&total)

	var actions []models.CustomAction
	if err := pg.Apply(query.Order("display_order ASC, created_at DESC")).
		Find(&actions).Error; err != nil {
		a.Log.Error("Failed to list custom actions", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list custom actions", nil, "")
	}

	result := make([]CustomActionResponse, len(actions))
	for i, action := range actions {
		result[i] = customActionToResponse(action)
		if !canSeeConfig {
			result[i].Config = redactedActionConfig()
		}
	}

	return r.SendEnvelope(listEnvelope("custom_actions", result, total, pg))
}

// GetCustomAction returns a single custom action by ID
func (a *App) GetCustomAction(r *fastglue.Request) error {
	orgID, userID, err := a.requireAnyPermission(r, perm(models.ResourceCustomActions, models.ActionRead), perm(models.ResourceChat, models.ActionRead))
	if err != nil {
		return nil
	}

	actionID, err := parsePathUUID(r, "id", "action")
	if err != nil {
		return nil
	}

	action, err := findByIDAndOrg[models.CustomAction](a.DB, r, actionID, orgID, "Custom action")
	if err != nil {
		return nil
	}

	resp := customActionToResponse(*action)
	if !a.HasPermission(userID, models.ResourceCustomActions, models.ActionRead, orgID) {
		resp.Config = redactedActionConfig()
	}
	return r.SendEnvelope(resp)
}

// redactedActionConfig replaces an action's config for users who can run
// actions from chat but cannot manage them: configs hold webhook URLs, headers
// (often API keys) and script code.
func redactedActionConfig() map[string]any {
	return map[string]any{}
}

// CreateCustomAction creates a new custom action
func (a *App) CreateCustomAction(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceCustomActions, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req CustomActionRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Validate required fields
	if req.Name == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Name is required", nil, "")
	}
	if req.ActionType == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Action type is required", nil, "")
	}
	if req.ActionType != models.ActionTypeWebhook && req.ActionType != models.ActionTypeURL && req.ActionType != models.ActionTypeJavascript {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid action type. Must be webhook, url, or javascript", nil, "")
	}

	// Validate config based on action type
	if err := validateActionConfig(req.ActionType, req.Config); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	action := models.CustomAction{
		OrganizationID: orgID,
		Name:           req.Name,
		Icon:           req.Icon,
		ActionType:     req.ActionType,
		Config:         models.JSONB(req.Config),
		IsActive:       req.IsActive,
		DisplayOrder:   req.DisplayOrder,
	}

	if err := a.DB.Create(&action).Error; err != nil {
		a.Log.Error("Failed to create custom action", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create custom action", nil, "")
	}

	a.Log.Info("Custom action created", "action_id", action.ID, "name", action.Name, "type", action.ActionType)
	return r.SendEnvelope(customActionToResponse(action))
}

// UpdateCustomAction updates an existing custom action
func (a *App) UpdateCustomAction(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceCustomActions, models.ActionWrite)
	if err != nil {
		return nil
	}

	actionID, err := parsePathUUID(r, "id", "action")
	if err != nil {
		return nil
	}

	action, err := findByIDAndOrg[models.CustomAction](a.DB, r, actionID, orgID, "Custom action")
	if err != nil {
		return nil
	}

	var req CustomActionRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Build updates
	updates := map[string]any{}
	if req.Name != "" {
		updates["name"] = req.Name
	}
	if req.Icon != "" {
		updates["icon"] = req.Icon
	}
	if req.ActionType != "" {
		if req.ActionType != models.ActionTypeWebhook && req.ActionType != models.ActionTypeURL && req.ActionType != models.ActionTypeJavascript {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid action type", nil, "")
		}
		updates["action_type"] = req.ActionType
	}
	if req.Config != nil {
		actionType := req.ActionType
		if actionType == "" {
			actionType = action.ActionType
		}
		if err := validateActionConfig(actionType, req.Config); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
		}
		configJSON, _ := json.Marshal(req.Config)
		updates["config"] = configJSON
	}
	updates["is_active"] = req.IsActive
	updates["display_order"] = req.DisplayOrder

	if err := a.DB.Model(action).Updates(updates).Error; err != nil {
		a.Log.Error("Failed to update custom action", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update custom action", nil, "")
	}

	// Reload to get updated values
	a.DB.First(action, actionID)

	a.Log.Info("Custom action updated", "action_id", action.ID)
	return r.SendEnvelope(customActionToResponse(*action))
}

// DeleteCustomAction deletes a custom action
func (a *App) DeleteCustomAction(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceCustomActions, models.ActionDelete)
	if err != nil {
		return nil
	}

	actionID, err := parsePathUUID(r, "id", "action")
	if err != nil {
		return nil
	}

	result := a.DB.Where("id = ? AND organization_id = ?", actionID, orgID).Delete(&models.CustomAction{})
	if result.Error != nil {
		a.Log.Error("Failed to delete custom action", "error", result.Error)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete custom action", nil, "")
	}
	if result.RowsAffected == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Custom action not found", nil, "")
	}

	a.Log.Info("Custom action deleted", "action_id", actionID)
	return r.SendEnvelope(map[string]string{"status": "deleted"})
}

// ExecuteCustomAction executes a custom action with the given context
func (a *App) ExecuteCustomAction(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceChat, models.ActionWrite)
	if err != nil {
		return nil
	}

	actionID, err := parsePathUUID(r, "id", "action")
	if err != nil {
		return nil
	}

	var req ExecuteActionRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Get the action
	action, err := findByIDAndOrg[models.CustomAction](a.DB, r, actionID, orgID, "Custom action")
	if err != nil {
		return nil
	}

	if !action.IsActive {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Custom action is not active", nil, "")
	}

	// Get contact details
	contactID, err := uuid.Parse(req.ContactID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact ID", nil, "")
	}

	// Only contacts the user can see: agents without contacts:read are limited
	// to their assigned contacts, the same rule as the chat endpoints.
	var contact models.Contact
	contactQuery := a.scopeAssignedContact(a.DB.Where("id = ? AND organization_id = ?", contactID, orgID), userID, orgID)
	if err := contactQuery.First(&contact).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
	}

	// One namespace, built by one component (plan 10, S6). Custom actions used
	// to assemble their own `contact.*` map, which is how they ended up the
	// only screen in the product where `contact.fields.company` worked.
	actionContext, err := a.CRMContext().Build(context.Background(), orgID, crmcontext.Opts{
		ContactID:     contact.ID,
		UserID:        &userID,
		IncludeFields: true,
		MaskPhone:     a.phoneMasker(orgID, userID),
	})
	if err != nil {
		a.Log.Error("build custom action context", "error", err, "contact", contact.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to build action context", nil, "")
	}
	// `organization` is the spelling custom-action templates have always used.
	// Both work; removing the old one would break every template in the field.
	actionContext["organization"] = actionContext["org"]

	// Execute based on action type
	var result *ActionResult
	switch action.ActionType {
	case models.ActionTypeWebhook:
		result, err = a.executeWebhookAction(*action, actionContext)
	case models.ActionTypeURL:
		result, err = a.executeURLAction(*action, actionContext)
	case models.ActionTypeJavascript:
		result, err = a.executeJavaScriptAction(*action, actionContext)
	default:
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Unknown action type", nil, "")
	}

	if err != nil {
		a.Log.Error("Failed to execute custom action", "error", err, "action_id", actionID)
		return r.SendEnvelope(ActionResult{
			Success: false,
			Message: "Action execution failed",
			Toast:   &ToastConfig{Message: "Action failed", Type: "error"},
		})
	}

	a.Log.Info("Custom action executed", "action_id", actionID, "contact_id", contactID)

	// The timeline has to show it (plan 10, 4.6). A custom action can charge a
	// card or cancel an order; a record that says only "an agent opened the
	// chat" is not a history of what happened to this customer.
	//
	// Not a webhook: the action usually *is* the call to the external system,
	// so delivering it back out would be telling them what they just did.
	a.PublishEvent(crmevents.New(orgID, "custom_action.executed",
		crmevents.UserActor(userID, ""), map[string]any{
			"action_id":   action.ID.String(),
			"action_name": action.Name,
			"action_type": action.ActionType,
		}).ForContact(contact.ID))

	return r.SendEnvelope(result)
}

// CustomActionRedirect handles redirect tokens for URL actions
func (a *App) CustomActionRedirect(r *fastglue.Request) error {
	token := r.RequestCtx.UserValue("token").(string)

	redirectTokenMutex.RLock()
	rt, exists := redirectTokens[token]
	redirectTokenMutex.RUnlock()

	if !exists {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Invalid or expired redirect token", nil, "")
	}

	if time.Now().After(rt.ExpiresAt) {
		// Clean up expired token
		redirectTokenMutex.Lock()
		delete(redirectTokens, token)
		redirectTokenMutex.Unlock()
		return r.SendErrorEnvelope(fasthttp.StatusGone, "Redirect token has expired", nil, "")
	}

	// Delete token (one-time use)
	redirectTokenMutex.Lock()
	delete(redirectTokens, token)
	redirectTokenMutex.Unlock()

	// Redirect to the actual URL
	r.RequestCtx.Redirect(rt.URL, fasthttp.StatusFound)
	return nil
}

// executeWebhookAction executes a webhook action
func (a *App) executeWebhookAction(action models.CustomAction, context map[string]any) (*ActionResult, error) {
	// Parse config from JSONB (already a map)
	configBytes, err := json.Marshal(action.Config)
	if err != nil {
		return nil, err
	}
	var config struct {
		URL     string            `json:"url"`
		Method  string            `json:"method"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return nil, err
	}

	// Through the shared builder (review DUP-07): the URL's values are
	// query-escaped, headers lose CR/LF and the body's values are JSON-escaped.
	// A mistyped path is left as written (MissingKeep) so it is visible in the
	// request rather than silently empty — what this action always did.
	method := config.Method
	if method == "" {
		method = "POST"
	}
	rendered := safehttp.Request{
		Method:  method,
		URL:     config.URL,
		Headers: config.Headers,
		Body:    config.Body,
		Vars:    context,
		Missing: templating.MissingKeep,
	}.Render()
	if config.Body == "" {
		// Default body with all context. Marshalled, not rendered: the
		// context holds customer-chosen text that must not be read as a
		// template.
		bodyJSON, _ := json.Marshal(context)
		rendered.Body = string(bodyJSON)
	}

	// The response is read up to a cap (review SEC-20): an action pointed at a
	// huge response would otherwise read it all into memory.
	resp, err := rendered.Do(stdcontext.Background(), a.HTTPClient, safehttp.Options{MaxBody: customActionMaxBody})
	if err != nil {
		return nil, err
	}
	respBody := resp.Body

	// Parse response
	var responseData map[string]any
	_ = json.Unmarshal(respBody, &responseData) // Ignore parse errors for optional response data

	success := resp.OK()
	message := "Webhook executed successfully"
	if !success {
		message = fmt.Sprintf("Webhook returned status %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	return &ActionResult{
		Success: success,
		Message: message,
		Data:    responseData,
		Toast:   &ToastConfig{Message: message, Type: boolToToastType(success)},
	}, nil
}

// executeURLAction executes a URL action by creating a redirect token
func (a *App) executeURLAction(action models.CustomAction, context map[string]any) (*ActionResult, error) {
	// Parse config from JSONB (already a map)
	configBytes, err := json.Marshal(action.Config)
	if err != nil {
		return nil, err
	}
	var config struct {
		URL          string `json:"url"`
		OpenInNewTab bool   `json:"open_in_new_tab"`
	}
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return nil, err
	}

	// Replace variables in URL
	finalURL := replaceVariables(config.URL, context, templating.EscapeQuery)

	// Generate a random token
	tokenBytes := make([]byte, 16)
	_, _ = rand.Read(tokenBytes)
	token := hex.EncodeToString(tokenBytes)

	// Store the redirect token (expires in 30 seconds)
	redirectTokenMutex.Lock()
	redirectTokens[token] = redirectToken{
		URL:       finalURL,
		ExpiresAt: time.Now().Add(30 * time.Second),
	}
	redirectTokenMutex.Unlock()

	// Return the redirect URL
	redirectURL := "/api/custom-actions/redirect/" + token

	return &ActionResult{
		Success:     true,
		Message:     "Opening URL",
		RedirectURL: redirectURL,
	}, nil
}

// executeJavaScriptAction executes a JavaScript action server-side using goja.
// The code runs in a sandboxed VM with no access to filesystem, network, or globals.
func (a *App) executeJavaScriptAction(action models.CustomAction, context map[string]any) (*ActionResult, error) {
	configBytes, err := json.Marshal(action.Config)
	if err != nil {
		return nil, err
	}
	var config struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return nil, err
	}

	if config.Code == "" {
		return &ActionResult{Success: true, Message: "No code to execute"}, nil
	}

	// A slot in the bounded pool (review SEC-20). Scripts are user-written,
	// on a server shared by every tenant: without a bound, a burst of clicks
	// on a slow script takes every core.
	select {
	case jsSlots <- struct{}{}:
		defer func() { <-jsSlots }()
	case <-time.After(jsQueueWait):
		return nil, errJSBusy
	}

	vm := goja.New()
	// Unbounded recursion would otherwise grow the goroutine stack until the
	// process dies.
	vm.SetMaxCallStackSize(jsMaxCallStack)
	// `while(true){}` is the whole attack: interrupt the VM when the budget
	// runs out. goja has no memory limit; the time budget also bounds how
	// much a script can allocate.
	timer := time.AfterFunc(jsTimeout, func() { vm.Interrupt("timeout") })
	defer timer.Stop()

	// Inject context variables (read-only data)
	if err := vm.Set("context", context); err != nil {
		return nil, fmt.Errorf("failed to set context: %w", err)
	}
	if contact, ok := context["contact"]; ok {
		_ = vm.Set("contact", contact)
	}
	if user, ok := context["user"]; ok {
		_ = vm.Set("user", user)
	}
	if org, ok := context["organization"]; ok {
		_ = vm.Set("organization", org)
	}

	// Wrap user code in an IIFE so return works
	wrapped := fmt.Sprintf("(function(context, contact, user, organization) { %s })(context, contact, user, organization)", config.Code)

	val, err := vm.RunString(wrapped)
	if err != nil {
		var interrupted *goja.InterruptedError
		if errors.As(err, &interrupted) {
			return nil, fmt.Errorf("%w (%s)", errJSTimeout, jsTimeout)
		}
		return nil, fmt.Errorf("javascript execution error: %w", err)
	}

	result := &ActionResult{
		Success: true,
		Message: "JavaScript action executed",
		Toast:   &ToastConfig{Message: "Action completed", Type: "success"},
	}

	// Extract structured result from the JS return value
	if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		exported := val.Export()
		if jsResult, ok := exported.(map[string]any); ok {
			if t, ok := jsResult["toast"].(map[string]any); ok {
				result.Toast = &ToastConfig{
					Message: fmt.Sprintf("%v", t["message"]),
					Type:    fmt.Sprintf("%v", t["type"]),
				}
			}
			if clip, ok := jsResult["clipboard"].(string); ok {
				result.Clipboard = clip
			}
			if url, ok := jsResult["url"].(string); ok {
				tokenBytes := make([]byte, 16)
				_, _ = rand.Read(tokenBytes)
				token := hex.EncodeToString(tokenBytes)
				redirectTokenMutex.Lock()
				redirectTokens[token] = redirectToken{
					URL:       url,
					ExpiresAt: time.Now().Add(30 * time.Second),
				}
				redirectTokenMutex.Unlock()
				result.RedirectURL = "/api/custom-actions/redirect/" + token
			}
			if msg, ok := jsResult["message"].(string); ok {
				result.Message = msg
			}
		}
	}

	return result, nil
}

// Limits on custom actions (review SEC-20). Variables so tests can shorten
// them.
var (
	// jsTimeout is how long one script may run.
	jsTimeout = 3 * time.Second
	// jsMaxCallStack bounds recursion.
	jsMaxCallStack = 1024
	// jsSlots bounds how many scripts run at once across the server.
	jsSlots = make(chan struct{}, 8)
	// jsQueueWait is how long a script waits for a slot before giving up.
	jsQueueWait = 2 * time.Second
)

// customActionMaxBody caps how much of a webhook action's response is read.
const customActionMaxBody = 1 << 20

var (
	errJSTimeout = errors.New("javascript action took too long and was stopped")
	errJSBusy    = errors.New("too many javascript actions are running; try again")
)

// replaceVariables replaces {{variable}} placeholders with context values,
// encoded for the destination.
//
// The traversal and formatting are the shared renderer's (plan 10, S6); what is
// specific here is the encoding and the decision to leave an unresolvable
// placeholder as written, so a typo in an admin's template is visible in the
// request rather than silently becoming an empty string.
func replaceVariables(template string, context map[string]any, mode templating.EscapeMode) string {
	return templating.ProcessVariablesWith(template, context, func(r templating.Resolved) string {
		if !r.Found {
			// Left as written, which is the behaviour this renderer already
			// had: a mistyped path is then visible in the request instead of
			// silently becoming an empty string.
			return r.Raw
		}
		return templating.Encode(mode, r.Value)
	})
}

// validateActionConfig validates the config based on action type
func validateActionConfig(actionType models.ActionType, config map[string]any) error {
	switch actionType {
	case models.ActionTypeWebhook:
		urlVal, ok := config["url"]
		if !ok {
			return &ValidationError{Field: "config.url", Message: "URL is required for webhook actions"}
		}
		if urlStr, ok := urlVal.(string); ok {
			if err := validateWebhookURL(urlStr); err != nil {
				return &ValidationError{Field: "config.url", Message: err.Error()}
			}
		}
	case models.ActionTypeURL:
		if _, ok := config["url"]; !ok {
			return &ValidationError{Field: "config.url", Message: "URL is required for URL actions"}
		}
	case models.ActionTypeJavascript:
		if _, ok := config["code"]; !ok {
			return &ValidationError{Field: "config.code", Message: "Code is required for JavaScript actions"}
		}
	}
	return nil
}

// customActionToResponse converts a CustomAction model to response
func customActionToResponse(action models.CustomAction) CustomActionResponse {
	// Config is already a map[string]any, just use it directly
	config := map[string]any(action.Config)

	return CustomActionResponse{
		ID:           action.ID,
		Name:         action.Name,
		Icon:         action.Icon,
		ActionType:   action.ActionType,
		Config:       config,
		IsActive:     action.IsActive,
		DisplayOrder: action.DisplayOrder,
		CreatedAt:    action.CreatedAt.Format(time.RFC3339),
		UpdatedAt:    action.UpdatedAt.Format(time.RFC3339),
	}
}

// boolToToastType converts success boolean to toast type
func boolToToastType(success bool) string {
	if success {
		return "success"
	}
	return "error"
}

// ValidationError represents a validation error
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}
