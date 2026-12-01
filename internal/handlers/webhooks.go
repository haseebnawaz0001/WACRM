package handlers

import (
	"context"
	"encoding/json"
	"net"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/safehttp"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// validateWebhookURL validates an outbound webhook URL. The rules live in
// internal/safehttp so webhooks, custom actions and IVR callbacks cannot drift
// apart on what counts as an internal address.
func validateWebhookURL(rawURL string) error { return safehttp.ValidateURL(rawURL) }

// SSRFSafeDialer returns the shared SSRF-safe DialContext.
func SSRFSafeDialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	return safehttp.Dialer()
}

// WebhookRequest represents the request body for creating/updating a webhook
type WebhookRequest struct {
	Name     string            `json:"name"`
	URL      string            `json:"url"`
	Events   []string          `json:"events"`
	Headers  map[string]string `json:"headers"`
	Secret   string            `json:"secret"`
	IsActive bool              `json:"is_active"`
}

// WebhookResponse represents the API response for a webhook
type WebhookResponse struct {
	ID        uuid.UUID         `json:"id"`
	Name      string            `json:"name"`
	URL       string            `json:"url"`
	Events    []string          `json:"events"`
	Headers   map[string]string `json:"headers"`
	IsActive  bool              `json:"is_active"`
	HasSecret bool              `json:"has_secret"`
	CreatedAt string            `json:"created_at"`
	UpdatedAt string            `json:"updated_at"`
}

// availableWebhookEvents builds the picker list from the catalog.
func availableWebhookEvents() []map[string]string {
	// Which events exist and what they are called both come from the event
	// catalog (DUP-14), so a new event cannot be silently unsubscribable.
	types := crmevents.WebhookEventTypes()
	out := make([]map[string]string, 0, len(types))
	for _, t := range types {
		spec, _ := crmevents.Lookup(t)
		label := spec.Label
		if label == "" {
			// A catalog event with no wording yet is still offered, labelled
			// by its type: unsubscribable is worse than unpolished.
			label = t
		}
		out = append(out, map[string]string{
			"value": t, "label": label, "description": spec.Description,
		})
	}
	return out
}

// isKnownWebhookEvent reports whether an event may be subscribed to.
func isKnownWebhookEvent(eventType string) bool {
	spec, ok := crmevents.Lookup(eventType)
	return ok && spec.Webhook
}

// ListWebhooks returns all webhooks for the organization
func (a *App) ListWebhooks(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionRead)
	if err != nil {
		return nil
	}

	pg := parsePagination(r)
	search := string(r.RequestCtx.QueryArgs().Peek("search"))

	query := a.DB.Where("organization_id = ?", orgID)

	// Apply search filter - search by name or URL (case-insensitive)
	if search != "" {
		searchPattern := "%" + search + "%"
		query = query.Where("name ILIKE ? OR url ILIKE ?", searchPattern, searchPattern)
	}

	var total int64
	query.Model(&models.Webhook{}).Count(&total)

	var webhooks []models.Webhook
	if err := pg.Apply(query.Model(&models.Webhook{}).Order("created_at DESC")).
		Find(&webhooks).Error; err != nil {
		a.Log.Error("Failed to list webhooks", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list webhooks", nil, "")
	}

	result := make([]WebhookResponse, len(webhooks))
	for i, wh := range webhooks {
		result[i] = webhookToResponse(wh)
	}

	return r.SendEnvelope(map[string]any{
		"webhooks":         result,
		"available_events": availableWebhookEvents(),
		"total":            total,
		"page":             pg.Page,
		"limit":            pg.Limit,
	})
}

// GetWebhook returns a single webhook by ID
func (a *App) GetWebhook(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionRead)
	if err != nil {
		return nil
	}

	webhookID, err := parsePathUUID(r, "id", "webhook")
	if err != nil {
		return nil
	}

	webhook, err := findByIDAndOrg[models.Webhook](a.DB, r, webhookID, orgID, "Webhook")
	if err != nil {
		return nil
	}

	return r.SendEnvelope(webhookToResponse(*webhook))
}

// ListWebhookDeliveries returns what this webhook has actually been sent, most
// recent first (plan 00, F11).
//
// Deliveries were recorded and then unreadable: when an integration stopped
// receiving events the only way to find out why was to read the server log.
// The row already holds the status code, the attempts and the error, which is
// the whole of the answer — whether we sent it, and what came back.
//
// `?failed=1` narrows it to the deliveries that did not succeed, because that
// is the question being asked in practice.
func (a *App) ListWebhookDeliveries(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionRead)
	if err != nil {
		return nil
	}

	webhookID, err := parsePathUUID(r, "id", "webhook")
	if err != nil {
		return nil
	}
	// Scoped through the webhook so another organization's id returns "not
	// found" rather than an empty list, which would read as "nothing was ever
	// sent".
	if _, err := findByIDAndOrg[models.Webhook](a.DB, r, webhookID, orgID, "Webhook"); err != nil {
		return nil
	}

	pg := parsePagination(r)
	query := a.DB.Model(&models.WebhookDelivery{}).
		Where("organization_id = ? AND webhook_id = ?", orgID, webhookID)
	if boolParam(r, "failed") {
		query = query.Where("success = ?", false)
	}
	if eventType := string(r.RequestCtx.QueryArgs().Peek("event_type")); eventType != "" {
		query = query.Where("event_type = ?", eventType)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		a.Log.Error("Failed to count webhook deliveries", "error", err, "webhook_id", webhookID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load deliveries", nil, "")
	}

	var deliveries []models.WebhookDelivery
	if err := pg.Apply(query.Order("created_at DESC")).Find(&deliveries).Error; err != nil {
		a.Log.Error("Failed to load webhook deliveries", "error", err, "webhook_id", webhookID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load deliveries", nil, "")
	}

	return r.SendEnvelope(listEnvelope("deliveries", deliveries, total, pg))
}

// CreateWebhook creates a new webhook
func (a *App) CreateWebhook(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req WebhookRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.Name == "" || req.URL == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "name and url are required", nil, "")
	}

	if err := validateWebhookURL(req.URL); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	if len(req.Events) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "at least one event must be selected", nil, "")
	}
	// An event that is not in the catalog can never be delivered, so accepting
	// it would create a subscription that silently does nothing (plan 00, F11).
	for _, e := range req.Events {
		if !isKnownWebhookEvent(e) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"unknown event type: "+e, nil, "")
		}
	}

	// Convert headers to JSONB
	headers := models.JSONB{}
	for k, v := range req.Headers {
		headers[k] = v
	}

	// Auto-generate secret if not provided
	secret := req.Secret
	if secret == "" {
		secret = generateVerifyToken() // Reuse the 32-byte hex generator
	}

	// Stored encrypted; getWebhooksCached decrypts it for signing.
	sealed, err := a.sealSecret(secret)
	if err != nil {
		a.Log.Error("Failed to encrypt webhook secret", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create webhook", nil, "")
	}
	webhook := models.Webhook{
		OrganizationID: orgID,
		Name:           req.Name,
		URL:            req.URL,
		Events:         req.Events,
		Headers:        headers,
		Secret:         sealed,
		IsActive:       true,
	}

	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&webhook).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID,
			"webhook", webhook.ID, models.AuditActionCreated, nil, webhookAuditSnapshot(&webhook))
	}); err != nil {
		a.Log.Error("Failed to create webhook", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create webhook", nil, "")
	}

	// Invalidate cache
	a.InvalidateWebhooksCache(orgID)

	return r.SendEnvelope(webhookToResponse(webhook))
}

// UpdateWebhook updates an existing webhook
func (a *App) UpdateWebhook(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionWrite)
	if err != nil {
		return nil
	}

	webhookID, err := parsePathUUID(r, "id", "webhook")
	if err != nil {
		return nil
	}

	webhook, err := findByIDAndOrg[models.Webhook](a.DB, r, webhookID, orgID, "Webhook")
	if err != nil {
		return nil
	}

	oldSnap := webhookAuditSnapshot(webhook)

	var req WebhookRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.Name != "" {
		webhook.Name = req.Name
	}
	if req.URL != "" {
		if err := validateWebhookURL(req.URL); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
		}
		webhook.URL = req.URL
	}
	if len(req.Events) > 0 {
		for _, e := range req.Events {
			if !isKnownWebhookEvent(e) {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
					"unknown event type: "+e, nil, "")
			}
		}
		webhook.Events = req.Events
	}

	// Update headers if provided
	if req.Headers != nil {
		headers := models.JSONB{}
		for k, v := range req.Headers {
			headers[k] = v
		}
		webhook.Headers = headers
	}

	// Update secret if provided (empty string clears it)
	if req.Secret != "" {
		sealed, err := a.sealSecret(req.Secret)
		if err != nil {
			a.Log.Error("Failed to encrypt webhook secret", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update webhook", nil, "")
		}
		webhook.Secret = sealed
	}

	webhook.IsActive = req.IsActive

	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(webhook).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID,
			"webhook", webhook.ID, models.AuditActionUpdated, oldSnap, webhookAuditSnapshot(webhook))
	}); err != nil {
		a.Log.Error("Failed to update webhook", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update webhook", nil, "")
	}

	// Invalidate cache
	a.InvalidateWebhooksCache(orgID)

	return r.SendEnvelope(webhookToResponse(*webhook))
}

// DeleteWebhook deletes a webhook
func (a *App) DeleteWebhook(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionDelete)
	if err != nil {
		return nil
	}

	webhookID, err := parsePathUUID(r, "id", "webhook")
	if err != nil {
		return nil
	}

	var webhook models.Webhook
	if err := a.DB.Where("id = ? AND organization_id = ?", webhookID, orgID).First(&webhook).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Webhook not found", nil, "")
	}

	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&webhook).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID,
			"webhook", webhookID, models.AuditActionDeleted, webhookAuditSnapshot(&webhook), nil)
	}); err != nil {
		a.Log.Error("Failed to delete webhook", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete webhook", nil, "")
	}

	// Invalidate cache
	a.InvalidateWebhooksCache(orgID)

	return r.SendEnvelope(map[string]string{"message": "Webhook deleted successfully"})
}

// TestWebhook sends a test event to a webhook
func (a *App) TestWebhook(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceWebhooks, models.ActionWrite)
	if err != nil {
		return nil
	}

	webhookID, err := parsePathUUID(r, "id", "webhook")
	if err != nil {
		return nil
	}

	webhook, err := findByIDAndOrg[models.Webhook](a.DB, r, webhookID, orgID, "Webhook")
	if err != nil {
		return nil
	}

	// Send a test event synchronously
	testData := map[string]any{
		"test":      true,
		"message":   "This is a test webhook from WA CRM",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	payload := OutboundWebhookPayload{
		Event:     "test",
		Timestamp: time.Now().UTC(),
		Data:      testData,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		a.Log.Error("Failed to create test payload", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create test payload", nil, "")
	}

	// Use timeout context for test webhook request
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// The test is signed like a real delivery, with the decrypted secret.
	webhook.Secret = a.openSecret(webhook.Secret)
	if _, err := a.sendWebhookRequest(ctx, *webhook, jsonData); err != nil {
		a.Log.Error("Webhook test failed", "error", err, "webhook_id", webhook.ID)
		return r.SendErrorEnvelope(fasthttp.StatusBadGateway, "Webhook test failed", nil, "")
	}

	return r.SendEnvelope(map[string]string{"message": "Test webhook sent successfully"})
}

func webhookAuditSnapshot(wh *models.Webhook) map[string]any {
	if wh == nil {
		return nil
	}
	events := make([]string, len(wh.Events))
	copy(events, wh.Events)
	return map[string]any{
		"name":      wh.Name,
		"url":       wh.URL,
		"events":    events,
		"is_active": wh.IsActive,
	}
}

func webhookToResponse(wh models.Webhook) WebhookResponse {
	// Convert events
	events := make([]string, len(wh.Events))
	copy(events, wh.Events)

	// Convert headers
	headers := make(map[string]string)
	for k, v := range wh.Headers {
		if strVal, ok := v.(string); ok {
			headers[k] = strVal
		}
	}

	return WebhookResponse{
		ID:        wh.ID,
		Name:      wh.Name,
		URL:       wh.URL,
		Events:    events,
		Headers:   headers,
		IsActive:  wh.IsActive,
		HasSecret: wh.Secret != "",
		CreatedAt: wh.CreatedAt.Format(time.RFC3339),
		UpdatedAt: wh.UpdatedAt.Format(time.RFC3339),
	}
}
