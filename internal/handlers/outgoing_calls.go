package handlers

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
)

// InitiateOutgoingCall handles POST /api/calls/outgoing
// Lets an agent start a voice call to a WhatsApp consumer.
func (a *App) InitiateOutgoingCall(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceOutgoingCalls, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req struct {
		ContactID       string `json:"contact_id"`
		WhatsAppAccount string `json:"whatsapp_account"`
		SDPOffer        string `json:"sdp_offer"`
	}
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.ContactID == "" || req.WhatsAppAccount == "" || req.SDPOffer == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "contact_id, whatsapp_account, and sdp_offer are required", nil, "")
	}

	if err := a.requireCallingEnabled(r, orgID); err != nil {
		return nil
	}

	// Look up account
	var account models.WhatsAppAccount
	if err := a.DB.Where("organization_id = ? AND name = ?", orgID, req.WhatsAppAccount).
		First(&account).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "WhatsApp account not found", nil, "")
	}

	// Look up contact by ID
	contactID, parseErr := uuid.Parse(req.ContactID)
	if parseErr != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact_id", nil, "")
	}

	// Same visibility rule as the permission request: an agent can only
	// call contacts they can see.
	var contact models.Contact
	contactQuery := a.scopeAssignedContact(a.DB.Where("id = ? AND organization_id = ?", contactID, orgID), userID, orgID)
	if err := contactQuery.First(&contact).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
	}

	waAccount := account.ToWAAccount()

	callLogID, sdpAnswer, err := a.CallManager.InitiateOutgoingCall(
		orgID, userID, contact.ID,
		contact.PhoneNumber, req.WhatsAppAccount,
		waAccount, req.SDPOffer,
	)
	if err != nil {
		a.Log.Error("Failed to initiate outgoing call", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to initiate call: "+err.Error(), nil, "")
	}

	return r.SendEnvelope(map[string]string{
		"call_log_id": callLogID.String(),
		"sdp_answer":  sdpAnswer,
	})
}

// HangupOutgoingCall handles POST /api/calls/outgoing/{id}/hangup
func (a *App) HangupOutgoingCall(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceOutgoingCalls, models.ActionWrite)
	if err != nil {
		return nil
	}

	callLogID, err := parsePathUUID(r, "id", "call log")
	if err != nil {
		return nil
	}

	if a.CallManager == nil {
		return r.SendErrorEnvelope(fasthttp.StatusServiceUnavailable, "Calling is not enabled", nil, "")
	}

	if !a.callLogInOrg(callLogID, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Call not found", nil, "")
	}

	if err := a.CallManager.HangupOutgoingCall(orgID, callLogID, userID); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	// Mark the call as disconnected by agent
	a.DB.Model(&models.CallLog{}).
		Where("id = ? AND organization_id = ?", callLogID, orgID).
		Update("disconnected_by", models.DisconnectedByAgent)

	return r.SendEnvelope(map[string]string{"status": "ok"})
}

// callPermissionRequestText is the body of a call-permission request. It is
// set here rather than left to the client's default so the thread records
// what the customer saw.
const callPermissionRequestText = "We'd like to call you to assist with your query."

// SendCallPermissionRequest handles POST /api/calls/permission-request
func (a *App) SendCallPermissionRequest(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceOutgoingCalls, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req struct {
		ContactID       string `json:"contact_id"`
		WhatsAppAccount string `json:"whatsapp_account"`
	}
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.ContactID == "" || req.WhatsAppAccount == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "contact_id and whatsapp_account are required", nil, "")
	}

	if err := a.requireCallingEnabled(r, orgID); err != nil {
		return nil
	}

	contactID, parseErr := uuid.Parse(req.ContactID)
	if parseErr != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact_id", nil, "")
	}

	// Verify the contact exists and this user may see it: agents without
	// contacts:read only reach their assigned contacts, the same rule as the
	// chat and contact endpoints (SEC-14).
	var contact models.Contact
	contactQuery := a.scopeAssignedContact(a.DB.Where("id = ? AND organization_id = ?", contactID, orgID), userID, orgID)
	if err := contactQuery.First(&contact).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
	}

	// Look up account (decrypted: the token is needed to send)
	var account models.WhatsAppAccount
	if err := a.DB.Where("organization_id = ? AND name = ?", orgID, req.WhatsAppAccount).
		First(&account).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "WhatsApp account not found", nil, "")
	}
	a.decryptAccountSecrets(&account)

	// Through the messaging service like every other send (SEC-14, DUP-01):
	// the request is an interactive message, so the 24-hour window applies,
	// it is recorded in the thread, and it emits message.sent.
	opts := DefaultSendOptions()
	opts.Async = false
	opts.SentByUserID = &userID
	message, err := a.deliverOutgoing(context.Background(), OutgoingMessageRequest{
		Account:         &account,
		Contact:         &contact,
		Type:            models.MessageTypeInteractive,
		InteractiveType: "call_permission_request",
		BodyText:        callPermissionRequestText,
	}, opts)
	if err != nil {
		a.Log.Error("Failed to send call permission request", "error", err)
		return sendRefusal(r, err, "Failed to send permission request")
	}
	messageID := message.WhatsAppMessageID

	// Create CallPermission record
	permission := models.CallPermission{
		BaseModel:       models.BaseModel{ID: uuid.New()},
		OrganizationID:  orgID,
		ContactID:       contactID,
		WhatsAppAccount: req.WhatsAppAccount,
		Status:          models.CallPermissionPending,
		MessageID:       messageID,
		RequestedByID:   &userID,
	}
	if err := a.DB.Create(&permission).Error; err != nil {
		a.Log.Error("Failed to create call permission record", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to save permission", nil, "")
	}

	return r.SendEnvelope(map[string]string{
		"permission_id": permission.ID.String(),
	})
}

// callLogInOrg reports whether a call log exists in the organization. Call
// controls take the call log ID from the URL, so it is checked against the
// caller's org before the CallManager acts on the live session (SEC-14).
func (a *App) callLogInOrg(callLogID, orgID uuid.UUID) bool {
	var count int64
	a.DB.Model(&models.CallLog{}).
		Where("id = ? AND organization_id = ?", callLogID, orgID).
		Count(&count)
	return count > 0
}

// GetICEServers handles GET /api/calls/ice-servers
// Returns the configured ICE (STUN/TURN) servers for the frontend to use in WebRTC peer connections.
func (a *App) GetICEServers(r *fastglue.Request) error {
	_, _, err := a.requireAnyPermission(r, perm(models.ResourceOutgoingCalls, models.ActionWrite), perm(models.ResourceCallTransfers, models.ActionWrite), perm(models.ResourceOutgoingCalls, models.ActionRead), perm(models.ResourceCallTransfers, models.ActionRead))
	if err != nil {
		return nil
	}

	type iceServer struct {
		URLs       []string `json:"urls"`
		Username   string   `json:"username,omitempty"`
		Credential string   `json:"credential,omitempty"`
	}

	now := time.Now()
	servers := make([]iceServer, 0, len(a.Config.Calling.ICEServers))
	for _, s := range a.Config.Calling.ICEServers {
		username, credential := s.ResolveCredentials(now)
		servers = append(servers, iceServer{
			URLs:       s.URLs,
			Username:   username,
			Credential: credential,
		})
	}

	return r.SendEnvelope(map[string]any{
		"ice_servers": servers,
	})
}

// GetCallPermission handles GET /api/calls/permission/{contactId}?whatsapp_account=X
// Checks call permission state directly via WhatsApp API.
func (a *App) GetCallPermission(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceOutgoingCalls, models.ActionRead)
	if err != nil {
		return nil
	}

	contactID, err := parsePathUUID(r, "contactId", "contact")
	if err != nil {
		return nil
	}

	accountName := string(r.RequestCtx.QueryArgs().Peek("whatsapp_account"))
	if accountName == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "whatsapp_account query param is required", nil, "")
	}

	// Look up contact
	var contact models.Contact
	if err := a.DB.Where("id = ? AND organization_id = ?", contactID, orgID).First(&contact).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Contact not found", nil, "")
	}

	// Look up WhatsApp account
	var account models.WhatsAppAccount
	if err := a.DB.Where("organization_id = ? AND name = ?", orgID, accountName).First(&account).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "WhatsApp account not found", nil, "")
	}

	waAccount := account.ToWAAccount()

	// Check permission via WhatsApp API
	ctx := r.RequestCtx
	status, err := a.WhatsApp.GetCallPermission(ctx, waAccount, contact.PhoneNumber)
	if err != nil {
		a.Log.Error("Failed to check call permission via API", "error", err, "phone", contact.PhoneNumber)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to check permission", nil, "")
	}

	a.Log.Info("Call permission check result", "contact_id", contactID, "phone", contact.PhoneNumber, "status", status)

	return r.SendEnvelope(map[string]string{
		"status": status,
	})
}
