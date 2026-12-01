package handlers

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crypto"
	"github.com/shridarpatil/whatomate/internal/database"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/orgseed"
	"github.com/shridarpatil/whatomate/internal/utils"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// generalSettingsSnapshot extracts the fields shown on the General tab into a
// map suitable for audit diffing. Reading from a nil JSONB map returns the
// zero value (nil), which is treated as "unset" by the audit comparator.
func generalSettingsSnapshot(name string, settings models.JSONB) map[string]any {
	hasSecret := false
	if settings != nil {
		if v, ok := settings["meta_app_secret_encrypted"].(string); ok && v != "" {
			hasSecret = true
		}
	}
	return map[string]any{
		"name":                       name,
		"timezone":                   settings["timezone"],
		"date_format":                settings["date_format"],
		"mask_phone_numbers":         settings["mask_phone_numbers"],
		"meta_app_id":                settings["meta_app_id"],
		"meta_config_id":             settings["meta_config_id"],
		"has_meta_app_secret":        hasSecret,
		marketingFrequencyCapSetting: settings[marketingFrequencyCapSetting],
	}
}

// callingSettingsSnapshot extracts the fields shown on the Calling tab into a
// map suitable for audit diffing.
func callingSettingsSnapshot(settings models.JSONB) map[string]any {
	return map[string]any{
		"calling_enabled":       settings["calling_enabled"],
		"max_call_duration":     settings["max_call_duration"],
		"transfer_timeout_secs": settings["transfer_timeout_secs"],
		"hold_music_file":       settings["hold_music_file"],
		"ringback_file":         settings["ringback_file"],
	}
}

// OrganizationSettings represents the settings structure
type OrganizationSettings struct {
	MaskPhoneNumbers    bool   `json:"mask_phone_numbers"`
	Timezone            string `json:"timezone"`
	DateFormat          string `json:"date_format"`
	CallingEnabled      bool   `json:"calling_enabled"`
	MaxCallDuration     int    `json:"max_call_duration"`
	TransferTimeoutSecs int    `json:"transfer_timeout_secs"`
	HoldMusicFile       string `json:"hold_music_file"`
	RingbackFile        string `json:"ringback_file"`
	MetaAppID           string `json:"meta_app_id"`
	MetaConfigID        string `json:"meta_config_id"`
	HasMetaAppSecret    bool   `json:"has_meta_app_secret"`

	// MarketingFrequencyCapHours bounds how often one contact may receive a
	// marketing campaign. 0 is off, and is the default: opt-out is the only
	// protection today and it is all-or-nothing, but a cap chosen on an
	// organization's behalf would drop recipients from campaigns they had
	// already approved.
	MarketingFrequencyCapHours int `json:"marketing_frequency_cap_hours"`

	// Inbox holds the conversation rules (plan 10, S5 / 4.8). They live under
	// settings.inbox rather than in the chatbot settings, because closing a
	// stale conversation is an inbox decision and used to require the SLA
	// feature to be switched on.
	Inbox InboxSettings `json:"inbox"`
}

// InboxSettings are the conversation lifecycle rules, in hours.
type InboxSettings struct {
	// ReopenWindowHours: a customer message this soon after resolution
	// reopens the same conversation instead of starting a new one.
	ReopenWindowHours float64 `json:"reopen_window_hours"`
	// AutoResolveIdleHours closes a conversation nothing has happened in.
	// Zero means never.
	AutoResolveIdleHours float64 `json:"auto_resolve_idle_hours"`
	// PendingTimeoutHours closes a conversation waiting on the customer.
	// Zero means never.
	PendingTimeoutHours float64 `json:"pending_timeout_hours"`
	// AutoPendingOnAgentReply moves a conversation to Pending when an agent
	// replies, so "Open" means "waiting on us".
	AutoPendingOnAgentReply bool `json:"auto_pending_on_agent_reply"`
}

// GetOrganizationSettings returns the organization settings
func (a *App) GetOrganizationSettings(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Organization not found", nil, "")
	}

	// Parse settings from JSONB
	settings := OrganizationSettings{
		MaskPhoneNumbers:    false,
		Timezone:            "UTC",
		DateFormat:          "YYYY-MM-DD",
		CallingEnabled:      false,
		MaxCallDuration:     callingConfigDefault(a.Config.Calling.MaxCallDuration, 3600),
		TransferTimeoutSecs: callingConfigDefault(a.Config.Calling.TransferTimeoutSecs, 60),
		HoldMusicFile:       a.Config.Calling.HoldMusicFile,
		RingbackFile:        a.Config.Calling.RingbackFile,
	}

	if org.Settings != nil {
		if v, ok := org.Settings["mask_phone_numbers"].(bool); ok {
			settings.MaskPhoneNumbers = v
		}
		if v, ok := org.Settings["timezone"].(string); ok && v != "" {
			settings.Timezone = v
		}
		if v, ok := org.Settings["date_format"].(string); ok && v != "" {
			settings.DateFormat = v
		}
		if v, ok := org.Settings[marketingFrequencyCapSetting].(float64); ok && v > 0 {
			settings.MarketingFrequencyCapHours = int(v)
		}
		if v, ok := org.Settings["calling_enabled"].(bool); ok {
			settings.CallingEnabled = v
		}
		if v, ok := org.Settings["max_call_duration"].(float64); ok && v > 0 {
			settings.MaxCallDuration = int(v)
		}
		if v, ok := org.Settings["transfer_timeout_secs"].(float64); ok && v > 0 {
			settings.TransferTimeoutSecs = int(v)
		}
		if v, ok := org.Settings["hold_music_file"].(string); ok && v != "" {
			settings.HoldMusicFile = v
		}
		if v, ok := org.Settings["ringback_file"].(string); ok && v != "" {
			settings.RingbackFile = v
		}
		if v, ok := org.Settings["meta_app_id"].(string); ok && v != "" {
			settings.MetaAppID = v
		}
		if v, ok := org.Settings["meta_config_id"].(string); ok && v != "" {
			settings.MetaConfigID = v
		}
		if v, ok := org.Settings["meta_app_secret_encrypted"].(string); ok && v != "" {
			settings.HasMetaAppSecret = true
		}
	}

	// The inbox rules come back through the same resolver the conversation
	// service uses, so the screen cannot disagree with the behaviour.
	inbox := a.inboxSettings(orgID)
	settings.Inbox = InboxSettings{
		ReopenWindowHours:       inbox.ReopenWindow.Hours(),
		AutoResolveIdleHours:    inbox.AutoResolveIdle.Hours(),
		PendingTimeoutHours:     inbox.PendingTimeout.Hours(),
		AutoPendingOnAgentReply: inbox.AutoPendingOnAgentReply,
	}

	return r.SendEnvelope(map[string]any{
		"settings": settings,
		"name":     org.Name,
	})
}

// UpdateOrganizationSettings updates the organization settings
func (a *App) UpdateOrganizationSettings(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var req struct {
		MaskPhoneNumbers    *bool          `json:"mask_phone_numbers"`
		Timezone            *string        `json:"timezone"`
		DateFormat          *string        `json:"date_format"`
		Name                *string        `json:"name"`
		CallingEnabled      *bool          `json:"calling_enabled"`
		MaxCallDuration     *int           `json:"max_call_duration"`
		TransferTimeoutSecs *int           `json:"transfer_timeout_secs"`
		HoldMusicFile       *string        `json:"hold_music_file"`
		RingbackFile        *string        `json:"ringback_file"`
		MetaAppID           *string        `json:"meta_app_id"`
		MetaConfigID        *string        `json:"meta_config_id"`
		MetaAppSecret       *string        `json:"meta_app_secret"`
		Inbox               *InboxSettings `json:"inbox"`
		// MarketingFrequencyCapHours bounds how often one contact may receive
		// a marketing campaign, in hours. 0 turns it off, which is the
		// default: a number chosen on an organization's behalf would silently
		// drop recipients from campaigns they had already approved.
		MarketingFrequencyCapHours *int `json:"marketing_frequency_cap_hours"`
	}

	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Organization not found", nil, "")
	}

	// Hold music and ringback must be this organization's own audio. Setting
	// one to another org's file name used to make that file playable and
	// downloadable here, because ServeIVRAudio trusts what org settings
	// reference (follow-up to SEC-26). Checked before anything is saved, so
	// the settings arm of the check sees only what this org already had.
	for _, name := range []*string{req.HoldMusicFile, req.RingbackFile} {
		if name != nil && !a.orgMayUseAudioFile(orgID, *name) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "That audio file does not belong to this organization", nil, "")
		}
	}

	// Gating Meta App credentials update on accounts:write permission
	metaAppCredsTouched := req.MetaAppID != nil || req.MetaConfigID != nil || req.MetaAppSecret != nil
	if metaAppCredsTouched {
		if err := a.requirePermission(r, userID, models.ResourceAccounts, models.ActionWrite); err != nil {
			return nil
		}
	}

	// Snapshot before mutation so we can compute per-tab diffs.
	oldGeneral := generalSettingsSnapshot(org.Name, org.Settings)
	oldCalling := callingSettingsSnapshot(org.Settings)

	// Track which tabs received updates so we only audit the relevant ones.
	generalTouched := req.MaskPhoneNumbers != nil || req.Timezone != nil || req.DateFormat != nil || (req.Name != nil && *req.Name != "") || metaAppCredsTouched || req.MarketingFrequencyCapHours != nil
	callingTouched := req.CallingEnabled != nil || req.MaxCallDuration != nil || req.TransferTimeoutSecs != nil || req.HoldMusicFile != nil || req.RingbackFile != nil

	// Update settings
	if org.Settings == nil {
		org.Settings = models.JSONB{}
	}

	if req.MaskPhoneNumbers != nil {
		org.Settings["mask_phone_numbers"] = *req.MaskPhoneNumbers
	}
	if req.Timezone != nil {
		org.Settings["timezone"] = *req.Timezone
	}
	if req.DateFormat != nil {
		org.Settings["date_format"] = *req.DateFormat
	}
	if req.MarketingFrequencyCapHours != nil && *req.MarketingFrequencyCapHours >= 0 {
		org.Settings[marketingFrequencyCapSetting] = *req.MarketingFrequencyCapHours
	}
	if req.CallingEnabled != nil {
		org.Settings["calling_enabled"] = *req.CallingEnabled
	}
	if req.MaxCallDuration != nil && *req.MaxCallDuration > 0 {
		org.Settings["max_call_duration"] = *req.MaxCallDuration
	}
	if req.TransferTimeoutSecs != nil && *req.TransferTimeoutSecs > 0 {
		org.Settings["transfer_timeout_secs"] = *req.TransferTimeoutSecs
	}
	if req.HoldMusicFile != nil {
		org.Settings["hold_music_file"] = *req.HoldMusicFile
	}
	if req.RingbackFile != nil {
		org.Settings["ringback_file"] = *req.RingbackFile
	}
	if req.MetaAppID != nil {
		org.Settings["meta_app_id"] = *req.MetaAppID
	}
	if req.MetaConfigID != nil {
		org.Settings["meta_config_id"] = *req.MetaConfigID
	}
	if req.MetaAppSecret != nil && *req.MetaAppSecret != "" {
		encSecret, errEnc := crypto.Encrypt(*req.MetaAppSecret, a.Config.App.EncryptionKey)
		if errEnc != nil {
			a.Log.Error("Failed to encrypt meta app secret", "error", errEnc)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update settings", nil, "")
		}
		org.Settings["meta_app_secret_encrypted"] = encSecret
	}
	if req.Inbox != nil {
		if req.Inbox.ReopenWindowHours < 0 || req.Inbox.AutoResolveIdleHours < 0 || req.Inbox.PendingTimeoutHours < 0 {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"Inbox durations cannot be negative", nil, "")
		}
		org.Settings["inbox"] = map[string]any{
			"reopen_window_hours":         req.Inbox.ReopenWindowHours,
			"auto_resolve_idle_hours":     req.Inbox.AutoResolveIdleHours,
			"pending_timeout_hours":       req.Inbox.PendingTimeoutHours,
			"auto_pending_on_agent_reply": req.Inbox.AutoPendingOnAgentReply,
		}
	}
	if req.Name != nil && *req.Name != "" {
		org.Name = *req.Name
	}

	// The settings and their per-tab audit entries commit together (SEC-34).
	// Each audit entry is a no-op when there are zero changes.
	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&org).Error; err != nil {
			return err
		}
		if generalTouched {
			newGeneral := generalSettingsSnapshot(org.Name, org.Settings)
			if err := a.logAuditTx(tx, orgID, userID,
				models.ResourceSettingsGeneral, orgID, models.AuditActionUpdated, oldGeneral, newGeneral); err != nil {
				return err
			}
		}
		if callingTouched {
			newCalling := callingSettingsSnapshot(org.Settings)
			if err := a.logAuditTx(tx, orgID, userID,
				models.ResourceSettingsCalling, orgID, models.AuditActionUpdated, oldCalling, newCalling); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		a.Log.Error("Failed to update settings", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update settings", nil, "")
	}

	// Masking and timezone are read from a cache on every serialised contact
	// and every broadcast, so a settings change has to drop it immediately.
	a.InvalidateOrgSettingsCache(orgID)

	if a.CallManager != nil {
		a.CallManager.InvalidateOrgCallingSettingsCache(orgID)
	}

	return r.SendEnvelope(map[string]any{
		"message": "Settings updated successfully",
	})
}

// IsCallingEnabledForOrg checks if calling is enabled for an organization.
// Both the global CallManager and the per-org setting must be active.
func (a *App) IsCallingEnabledForOrg(orgID any) bool {
	if a.CallManager == nil {
		return false
	}
	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return false
	}
	if org.Settings != nil {
		if v, ok := org.Settings["calling_enabled"].(bool); ok {
			return v
		}
	}
	return false
}

// requireCallingEnabled checks if calling is enabled for the org and returns an error
// envelope if not. Returns nil when calling is enabled and the handler can proceed.
func (a *App) requireCallingEnabled(r *fastglue.Request, orgID uuid.UUID) error {
	if !a.IsCallingEnabledForOrg(orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusServiceUnavailable, "Calling is not enabled for this organization", nil, "")
	}
	return nil
}

// GetOrgCallingConfig returns org-level calling config values, falling back to global defaults.
func (a *App) GetOrgCallingConfig(orgID any) (maxDuration, transferTimeout int) {
	maxDuration = callingConfigDefault(a.Config.Calling.MaxCallDuration, 3600)
	transferTimeout = callingConfigDefault(a.Config.Calling.TransferTimeoutSecs, 60)

	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return
	}
	if org.Settings != nil {
		if v, ok := org.Settings["max_call_duration"].(float64); ok && v > 0 {
			maxDuration = int(v)
		}
		if v, ok := org.Settings["transfer_timeout_secs"].(float64); ok && v > 0 {
			transferTimeout = int(v)
		}
	}
	return
}

// callingConfigDefault returns val if positive, otherwise fallback.
func callingConfigDefault(val, fallback int) int {
	if val > 0 {
		return val
	}
	return fallback
}

// MaskContactFields conditionally masks a profile name and phone number
// if phone masking is enabled for the given organization.
func (a *App) MaskContactFields(orgID any, profileName, phoneNumber string) (string, string) {
	if a.ShouldMaskPhoneNumbers(orgID) {
		return utils.MaskIfPhoneNumber(profileName), utils.MaskPhoneNumber(phoneNumber)
	}
	return profileName, phoneNumber
}

// maskPhone applies the org's phone masking to one value (plan 10, S9).
//
// Masking was applied per-handler, and every list added after it was written
// simply did not know about it: the deals list, the duplicate-contact list and
// the campaign audience preview all returned full phone numbers to orgs that
// had turned masking on. A setting that holds in some lists and not others is
// worse than none, because it is trusted.
func (a *App) maskPhone(orgID any, phone string) string {
	if phone == "" || !a.ShouldMaskPhoneNumbers(orgID) {
		return phone
	}
	return utils.MaskPhoneNumber(phone)
}

// ShouldMaskPhoneNumbers checks if phone masking is enabled for the organization
func (a *App) ShouldMaskPhoneNumbers(orgID any) bool {
	id, ok := orgID.(uuid.UUID)
	if !ok {
		parsed, err := uuid.Parse(fmt.Sprint(orgID))
		if err != nil {
			return false
		}
		id = parsed
	}

	// Cached: this is consulted for every serialised contact and every
	// broadcast, so reading it from the database meant a query per message.
	masked, _ := a.getOrgSettingsCached(id)["mask_phone_numbers"].(bool)
	return masked
}

// OrganizationResponse represents an organization in API responses
type OrganizationResponse struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug,omitempty"`
	CreatedAt string    `json:"created_at"`
	// Modules says which optional modules this organization uses, so the shell
	// can leave out navigation for a module whose endpoints would 404 anyway
	// (plan 07).
	Modules map[string]bool `json:"modules,omitempty"`
}

// ListOrganizations returns all organizations (super admin or users with organizations:read)
func (a *App) ListOrganizations(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Super admins or users with organizations:read permission
	if !a.IsSuperAdmin(userID) && !a.HasPermission(userID, models.ResourceOrganizations, models.ActionRead) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions", nil, "")
	}

	// Only super admins see every tenant. Anyone else, whatever their role,
	// sees the orgs they belong to: organizations:read used to list every
	// tenant's ID, and the ID was all it took to register into one (SEC-07).
	query := a.DB.Order("name ASC")
	if !a.IsSuperAdmin(userID) {
		query = query.Where("id IN (?)", a.DB.Model(&models.UserOrganization{}).Select("organization_id").Where("user_id = ?", userID))
	}
	var orgs []models.Organization
	if err := query.Find(&orgs).Error; err != nil {
		a.Log.Error("Failed to list organizations", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list organizations", nil, "")
	}

	response := make([]OrganizationResponse, len(orgs))
	for i, org := range orgs {
		response[i] = OrganizationResponse{
			ID:        org.ID,
			Name:      org.Name,
			Slug:      org.Slug,
			CreatedAt: org.CreatedAt.Format("2006-01-02T15:04:05Z"),
		}
	}

	return r.SendEnvelope(map[string]any{
		"organizations": response,
	})
}

// GetCurrentOrganization returns the current user's organization details
func (a *App) GetCurrentOrganization(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var org models.Organization
	if err := a.DB.Where("id = ?", orgID).First(&org).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Organization not found", nil, "")
	}

	return r.SendEnvelope(OrganizationResponse{
		ID:        org.ID,
		Name:      org.Name,
		Slug:      org.Slug,
		CreatedAt: org.CreatedAt.Format("2006-01-02T15:04:05Z"),
		Modules: map[string]bool{
			"pipelines": a.PipelinesEnabled(org.ID),
		},
	})
}

// CreateOrganizationRequest represents the request body for creating an organization
type CreateOrganizationRequest struct {
	Name string `json:"name"`
}

// CreateOrganization creates a new organization
func (a *App) CreateOrganization(r *fastglue.Request) error {
	_, userID, err := a.requireAuth(r, models.ResourceOrganizations, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req CreateOrganizationRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.Name == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Organization name is required", nil, "")
	}

	// Start transaction
	tx := a.DB.Begin()
	if tx.Error != nil {
		a.Log.Error("Failed to begin transaction", "error", tx.Error)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	org := models.Organization{
		Name:     req.Name,
		Slug:     generateSlug(req.Name),
		Settings: models.JSONB{},
	}

	if err := tx.Create(&org).Error; err != nil {
		tx.Rollback()
		a.Log.Error("Failed to create organization", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	// Seed system roles for the new organization
	if err := database.SeedSystemRolesForOrg(tx, org.ID); err != nil {
		tx.Rollback()
		a.Log.Error("Failed to seed system roles", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	// Everything a new organization needs to be usable: contact fields, task
	// types and a default pipeline (plan 10, S8). Without this an organization
	// created here had roles but no CRM defaults, and only became whole the
	// next time a migration happened to run.
	if err := orgseed.Seed(tx, org.ID); err != nil {
		tx.Rollback()
		a.Log.Error("Failed to seed organization defaults", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	// Create default chatbot settings
	chatbotSettings := models.ChatbotSettings{
		OrganizationID:     org.ID,
		IsEnabled:          false,
		SessionTimeoutMins: 30,
	}
	if err := tx.Create(&chatbotSettings).Error; err != nil {
		tx.Rollback()
		a.Log.Error("Failed to create chatbot settings", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	// Get admin role for this org and add the creator as admin
	var adminRole models.CustomRole
	if err := tx.Where("organization_id = ? AND name = ? AND is_system = ?", org.ID, "admin", true).First(&adminRole).Error; err != nil {
		tx.Rollback()
		a.Log.Error("Failed to find admin role", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	userOrg := models.UserOrganization{
		UserID:         userID,
		OrganizationID: org.ID,
		RoleID:         &adminRole.ID,
		IsDefault:      false,
	}
	if err := tx.Create(&userOrg).Error; err != nil {
		tx.Rollback()
		a.Log.Error("Failed to add creator to organization", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	// Seed default dashboard widgets for the new organization
	if err := database.SeedDefaultWidgetsForOrg(tx, org.ID, userID); err != nil {
		tx.Rollback()
		a.Log.Error("Failed to seed default widgets", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	if err := a.logAuditTx(tx, org.ID, userID, "organization", org.ID, models.AuditActionCreated, nil,
		map[string]any{"name": org.Name, "slug": org.Slug}); err != nil {
		tx.Rollback()
		a.Log.Error("Failed to audit organization creation", "error", err, "org_id", org.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	if err := tx.Commit().Error; err != nil {
		a.Log.Error("Failed to commit transaction", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create organization", nil, "")
	}

	a.Log.Info("Created organization", "org_id", org.ID, "org_name", org.Name, "created_by", userID)

	return r.SendEnvelope(OrganizationResponse{
		ID:        org.ID,
		Name:      org.Name,
		Slug:      org.Slug,
		CreatedAt: org.CreatedAt.Format("2006-01-02T15:04:05Z"),
	})
}

// MemberResponse represents an organization member in API responses
type MemberResponse struct {
	ID             uuid.UUID  `json:"id"`
	UserID         uuid.UUID  `json:"user_id"`
	OrganizationID uuid.UUID  `json:"organization_id"`
	RoleID         *uuid.UUID `json:"role_id,omitempty"`
	RoleName       string     `json:"role_name,omitempty"`
	IsDefault      bool       `json:"is_default"`
	Email          string     `json:"email"`
	FullName       string     `json:"full_name"`
	IsActive       bool       `json:"is_active"`
	CreatedAt      time.Time  `json:"created_at"`
}

// ListOrganizationMembers returns all members of the current organization
func (a *App) ListOrganizationMembers(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceOrganizations, models.ActionRead)
	if err != nil {
		return nil
	}

	pg := parsePagination(r)
	search := string(r.RequestCtx.QueryArgs().Peek("search"))

	baseQuery := a.DB.Table("user_organizations").
		Joins("LEFT JOIN users ON users.id = user_organizations.user_id AND users.deleted_at IS NULL").
		Joins("LEFT JOIN custom_roles ON custom_roles.id = user_organizations.role_id AND custom_roles.deleted_at IS NULL").
		Where("user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL", orgID)

	if search != "" {
		baseQuery = baseQuery.Where("users.full_name ILIKE ? OR users.email ILIKE ?", "%"+search+"%", "%"+search+"%")
	}

	var total int64
	baseQuery.Count(&total)

	var response []MemberResponse
	if err := pg.Apply(baseQuery.
		Select(`user_organizations.id, user_organizations.user_id, user_organizations.organization_id,
			user_organizations.role_id, user_organizations.is_default, user_organizations.created_at,
			users.email, users.full_name, users.is_active,
			custom_roles.name AS role_name`).
		Order("user_organizations.created_at DESC")).
		Scan(&response).Error; err != nil {
		a.Log.Error("Failed to list organization members", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list members", nil, "")
	}

	return r.SendEnvelope(listEnvelope("members", response, total, pg))
}

// AddMemberRequest represents the request body for adding a member to an organization
type AddMemberRequest struct {
	UserID uuid.UUID  `json:"user_id"`
	Email  string     `json:"email"`
	RoleID *uuid.UUID `json:"role_id"`
}

// AddOrganizationMember adds an existing user to the current organization
func (a *App) AddOrganizationMember(r *fastglue.Request) error {
	orgID, actorID, err := a.requireAuth(r, models.ResourceOrganizations, models.ActionAssign)
	if err != nil {
		return nil
	}

	var req AddMemberRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Resolve target user by user_id or email
	var targetUser models.User
	if req.UserID != uuid.Nil {
		if err := a.DB.Where("id = ?", req.UserID).First(&targetUser).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
		}
	} else if req.Email != "" {
		if err := a.DB.Where("email = ?", req.Email).First(&targetUser).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "No user found with this email", nil, "")
		}
	} else {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "user_id or email is required", nil, "")
	}

	// Look up the membership including soft-deleted rows: idx_user_org carries no
	// deleted_at predicate, so a previously removed member's row blocks Create and
	// has to be revived instead.
	var existing models.UserOrganization
	revive := false
	if err := a.DB.Unscoped().
		Where("user_id = ? AND organization_id = ?", targetUser.ID, orgID).
		First(&existing).Error; err == nil {
		if !existing.DeletedAt.Valid {
			return r.SendErrorEnvelope(fasthttp.StatusConflict, "User is already a member of this organization", nil, "")
		}
		revive = true
	}

	// Determine role. A membership row with a NULL role must never be created:
	// the org-scoped permission lookup finds no role for it, so the member would
	// land in the org with no permissions at all — fail loudly instead.
	var roleID uuid.UUID
	if req.RoleID != nil {
		// Validate role exists and belongs to org
		var role models.CustomRole
		if err := a.DB.Where("id = ? AND organization_id = ?", req.RoleID, orgID).First(&role).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid role", nil, "")
		}
		roleID = role.ID
	} else {
		// Use org's default role
		var defaultRole models.CustomRole
		if err := a.DB.Where("organization_id = ? AND is_default = ?", orgID, true).First(&defaultRole).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "role_id is required: this organization has no default role", nil, "")
		}
		roleID = defaultRole.ID
	}
	if !a.canGrantRole(actorID, orgID, &roleID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgRoleTooPowerful, nil, "")
	}

	// The membership and its audit row commit together (SEC-34).
	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if revive {
			if err := tx.Unscoped().Model(&existing).Updates(map[string]any{
				"deleted_at": nil,
				"role_id":    roleID,
			}).Error; err != nil {
				return fmt.Errorf("restore organization member: %w", err)
			}
		} else {
			userOrg := models.UserOrganization{
				UserID:         targetUser.ID,
				OrganizationID: orgID,
				RoleID:         &roleID,
				IsDefault:      false,
			}
			if err := tx.Create(&userOrg).Error; err != nil {
				return err
			}
		}
		return a.logAuditTx(tx, orgID, actorID, "organization_member", targetUser.ID, models.AuditActionCreated, nil,
			map[string]any{"user_id": targetUser.ID, "email": targetUser.Email, "role_id": roleID})
	}); err != nil {
		a.Log.Error("Failed to add organization member", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to add member", nil, "")
	}

	// The member may have had a cached (empty or stale) permission set for this org.
	a.InvalidateUserPermissionsCache(targetUser.ID)

	return r.SendEnvelope(map[string]string{"message": "Member added successfully"})
}

// RemoveOrganizationMember removes a user from the current organization.
//
// Removal has to take the person's access and work with it (SEC-08): the
// membership goes, their cached permissions and session status go (so their
// next request in this org is refused, not their next sign-in), their API keys
// in this org are revoked and their conversations and transfers are released
// to the queue. Their sessions in other orgs they belong to are left alone; a
// refresh token for this org falls back to one of those.
func (a *App) RemoveOrganizationMember(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceOrganizations, models.ActionAssign)
	if err != nil {
		return nil
	}

	targetUserID, err := parsePathUUID(r, "member_id", "member")
	if err != nil {
		return nil
	}

	// Cannot remove self
	if targetUserID == userID {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Cannot remove yourself from the organization", nil, "")
	}

	var membership models.UserOrganization
	if err := a.DB.Preload("User").Where("user_id = ? AND organization_id = ?", targetUserID, orgID).First(&membership).Error; err != nil || membership.User == nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Member not found in this organization", nil, "")
	}
	if !a.checkCanManage(r, userID, orgID, membership.User, membership.RoleID) {
		return nil
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := guardLastAdmin(tx, orgID, targetUserID); err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND organization_id = ?", targetUserID, orgID).
			Delete(&models.UserOrganization{}).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, "organization_member", targetUserID, models.AuditActionDeleted,
			map[string]any{"user_id": targetUserID}, nil)
	})
	if err != nil {
		return a.sendLastAdminOr(r, err, "Failed to remove organization member", "Failed to remove member")
	}

	a.InvalidateUserPermissionsCache(targetUserID)
	// Their open sockets in this organization stop receiving now, not when
	// they next reconnect.
	if a.WSHub != nil {
		a.WSHub.DisconnectUser(&orgID, targetUserID)
	}
	// Unassigns their conversations, returns their transfers to the queue and
	// revokes their API keys in this org.
	cleanup := a.releaseUserWork(orgID, targetUserID, userID)

	return r.SendEnvelope(map[string]any{
		"message": "Member removed successfully",
		"cleanup": cleanup,
	})
}

// UpdateMemberRoleRequest represents the request body for updating a member's role
type UpdateMemberRoleRequest struct {
	RoleID uuid.UUID `json:"role_id"`
}

// UpdateOrganizationMemberRole updates a member's role in the current organization
func (a *App) UpdateOrganizationMemberRole(r *fastglue.Request) error {
	orgID, actorID, err := a.requireAuth(r, models.ResourceOrganizations, models.ActionAssign)
	if err != nil {
		return nil
	}

	targetUserID, err := parsePathUUID(r, "member_id", "member")
	if err != nil {
		return nil
	}

	var req UpdateMemberRoleRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if req.RoleID == uuid.Nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "role_id is required", nil, "")
	}

	// Changing your own role is how a manager makes themselves admin (SEC-12).
	if targetUserID == actorID && !a.IsSuperAdmin(actorID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgOwnRole, nil, "")
	}

	// Validate role exists and belongs to org
	var role models.CustomRole
	if err := a.DB.Where("id = ? AND organization_id = ?", req.RoleID, orgID).First(&role).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid role", nil, "")
	}

	var currentMembership models.UserOrganization
	if err := a.DB.Preload("User").Where("user_id = ? AND organization_id = ?", targetUserID, orgID).First(&currentMembership).Error; err != nil || currentMembership.User == nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Member not found in this organization", nil, "")
	}
	previousRoleID := currentMembership.RoleID

	if !a.checkCanManage(r, actorID, orgID, currentMembership.User, previousRoleID) {
		return nil
	}
	if !a.canGrantRole(actorID, orgID, &role.ID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgRoleTooPowerful, nil, "")
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if isAdminRole(tx, orgID, previousRoleID) && !isAdminRole(tx, orgID, &role.ID) {
			if err := guardLastAdmin(tx, orgID, targetUserID); err != nil {
				return err
			}
		}
		if err := tx.Model(&models.UserOrganization{}).
			Where("user_id = ? AND organization_id = ?", targetUserID, orgID).
			Update("role_id", req.RoleID).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, actorID, "organization_member", targetUserID, models.AuditActionUpdated,
			map[string]any{"role_id": previousRoleID}, map[string]any{"role_id": req.RoleID})
	})
	if err != nil {
		return a.sendLastAdminOr(r, err, "Failed to update member role", "Failed to update member role")
	}

	// Invalidate permission cache
	a.InvalidateUserPermissionsCache(targetUserID)

	return r.SendEnvelope(map[string]string{"message": "Member role updated successfully"})
}

// OrgModuleKeyPipelines is the org setting that turns the pipeline module off.
//
// The key is absent for every organization that has never touched the setting,
// and absent means enabled: a feature that silently disappears when a settings
// row is added is worse than one that has to be switched off deliberately.
const OrgModuleKeyPipelines = "pipelines_enabled"

// PipelinesEnabled reports whether the pipeline module is on for an org
// (plan 07).
//
// Not every organization sells. One that runs support only should not carry a
// Deals board in its navigation, and its agents should not be able to reach the
// API behind it either — hiding the menu item alone is a suggestion, not a
// setting.
func (a *App) PipelinesEnabled(orgID uuid.UUID) bool {
	settings := a.getOrgSettingsCached(orgID)
	enabled, present := settings[OrgModuleKeyPipelines].(bool)
	if !present {
		return true
	}
	return enabled
}

// requirePipelines rejects a request when the module is off, so the board's
// endpoints behave as though they do not exist rather than returning data the
// organization has chosen not to use.
func (a *App) requirePipelines(r *fastglue.Request, orgID uuid.UUID) bool {
	if a.PipelinesEnabled(orgID) {
		return true
	}
	_ = r.SendErrorEnvelope(fasthttp.StatusNotFound,
		"The pipeline module is not enabled for this organization", nil, "")
	return false
}

// pipelinePathPrefixes are the API paths the pipeline module owns.
var pipelinePathPrefixes = []string{
	"/api/pipelines",
	"/api/pipeline-stages",
	"/api/deals",
	"/api/reports/pipeline-",
}

// IsPipelinePath reports whether a request belongs to the pipeline module.
//
// The list lives beside the toggle rather than in the router so a new board
// endpoint is added in the same file as the thing that switches it off.
func IsPipelinePath(path string) bool {
	for _, prefix := range pipelinePathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	// A contact's deals panel is part of the module too.
	return strings.HasPrefix(path, "/api/contacts/") && strings.HasSuffix(path, "/deals")
}
