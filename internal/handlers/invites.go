package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// Organization invites (SEC-07). An admin creates an invite; the link carries
// a random token that only the person it is sent to sees. Register checks it,
// and using it counts against its limit in the same transaction that creates
// the membership.

const (
	inviteDefaultDays = 7
	inviteMaxDays     = 30
	inviteMaxUses     = 100
)

var errInviteUnusable = errors.New("invite unusable")

const msgInviteUnusable = "This invite link has expired, been used up or been cancelled. Ask your admin for a new one."

// Invite status values shown in the list.
const (
	inviteStatusActive  = "active"
	inviteStatusExpired = "expired"
	inviteStatusRevoked = "revoked"
	inviteStatusUsed    = "used"
)

func hashInviteToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newInviteToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// findUsableInvite returns the invite for a token if it can still be used.
func (a *App) findUsableInvite(token string) (*models.OrganizationInvite, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errInviteUnusable
	}
	var invite models.OrganizationInvite
	err := a.DB.Where("token_hash = ?", hashInviteToken(token)).First(&invite).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errInviteUnusable
	}
	if err != nil {
		return nil, err
	}
	if inviteStatus(&invite, time.Now()) != inviteStatusActive {
		return nil, errInviteUnusable
	}
	return &invite, nil
}

// consumeInvite uses up one use of an invite. The conditional update is the
// check: two people racing for the last use cannot both get it.
func consumeInvite(tx *gorm.DB, inviteID uuid.UUID) error {
	res := tx.Model(&models.OrganizationInvite{}).
		Where("id = ? AND revoked = ? AND expires_at > ? AND use_count < max_uses", inviteID, false, time.Now()).
		Update("use_count", gorm.Expr("use_count + 1"))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errInviteUnusable
	}
	return nil
}

// inviteRole returns the role an invite grants: its own, or the org default.
func (a *App) inviteRole(invite *models.OrganizationInvite) (*models.CustomRole, error) {
	var role models.CustomRole
	if invite.RoleID != nil {
		if err := a.DB.Where("id = ? AND organization_id = ?", *invite.RoleID, invite.OrganizationID).First(&role).Error; err != nil {
			return nil, err
		}
		return &role, nil
	}
	if err := a.DB.Where("organization_id = ? AND is_default = ?", invite.OrganizationID, true).First(&role).Error; err == nil {
		return &role, nil
	}
	if err := a.DB.Where("organization_id = ? AND name = ? AND is_system = ?", invite.OrganizationID, "agent", true).First(&role).Error; err != nil {
		return nil, err
	}
	return &role, nil
}

func inviteStatus(inv *models.OrganizationInvite, now time.Time) string {
	switch {
	case inv.Revoked:
		return inviteStatusRevoked
	case inv.UseCount >= inv.MaxUses:
		return inviteStatusUsed
	case !now.Before(inv.ExpiresAt):
		return inviteStatusExpired
	default:
		return inviteStatusActive
	}
}

// InviteResponse is one invite in the list. The token is never included: it
// is shown once, when the invite is created.
type InviteResponse struct {
	ID        uuid.UUID  `json:"id"`
	Email     string     `json:"email,omitempty"`
	RoleID    *uuid.UUID `json:"role_id,omitempty"`
	RoleName  string     `json:"role_name,omitempty"`
	ExpiresAt time.Time  `json:"expires_at"`
	MaxUses   int        `json:"max_uses"`
	UseCount  int        `json:"use_count"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
}

func inviteToResponse(inv *models.OrganizationInvite, now time.Time) InviteResponse {
	resp := InviteResponse{
		ID:        inv.ID,
		Email:     inv.Email,
		RoleID:    inv.RoleID,
		ExpiresAt: inv.ExpiresAt,
		MaxUses:   inv.MaxUses,
		UseCount:  inv.UseCount,
		Status:    inviteStatus(inv, now),
		CreatedAt: inv.CreatedAt,
	}
	if inv.Role != nil {
		resp.RoleName = inv.Role.Name
	}
	return resp
}

// CreateInviteRequest is the body of POST /api/invites.
type CreateInviteRequest struct {
	Email         string     `json:"email"`
	RoleID        *uuid.UUID `json:"role_id"`
	ExpiresInDays int        `json:"expires_in_days"`
	MaxUses       int        `json:"max_uses"`
}

// ListInvites returns the organization's invites, newest first.
func (a *App) ListInvites(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceUsers, models.ActionWrite)
	if err != nil {
		return nil
	}
	var invites []models.OrganizationInvite
	if err := a.DB.Preload("Role").Where("organization_id = ?", orgID).
		Order("created_at DESC").Limit(200).Find(&invites).Error; err != nil {
		a.Log.Error("Failed to list invites", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load invites", nil, "")
	}
	now := time.Now()
	out := make([]InviteResponse, len(invites))
	for i := range invites {
		out[i] = inviteToResponse(&invites[i], now)
	}
	return r.SendEnvelope(map[string]any{"invites": out})
}

// CreateInvite makes a new invite and returns its token. The token is shown
// once; only its hash is stored.
func (a *App) CreateInvite(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceUsers, models.ActionWrite)
	if err != nil {
		return nil
	}
	var req CreateInviteRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	req.Email = strings.TrimSpace(req.Email)
	if req.Email != "" {
		if _, err := mail.ParseAddress(req.Email); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Enter a valid email address, or leave it empty.", nil, "")
		}
	}
	if req.ExpiresInDays == 0 {
		req.ExpiresInDays = inviteDefaultDays
	}
	if req.ExpiresInDays < 1 || req.ExpiresInDays > inviteMaxDays {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "An invite can last from 1 to 30 days.", nil, "")
	}
	if req.MaxUses == 0 {
		req.MaxUses = 1
	}
	if req.MaxUses < 1 || req.MaxUses > inviteMaxUses {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "An invite can be used by 1 to 100 people.", nil, "")
	}
	if req.Email != "" {
		// An invite for one address is for one person.
		req.MaxUses = 1
	}

	invite := models.OrganizationInvite{
		OrganizationID: orgID,
		Email:          req.Email,
		ExpiresAt:      time.Now().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour),
		MaxUses:        req.MaxUses,
		CreatedByID:    userID,
	}
	if req.RoleID != nil {
		var role models.CustomRole
		if err := a.DB.Where("id = ? AND organization_id = ?", *req.RoleID, orgID).First(&role).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid role", nil, "")
		}
		invite.RoleID = &role.ID
		invite.Role = &role
	}
	// Inviting someone is granting them a role, so the same rule applies as
	// for assigning one (SEC-12). With no role, the org default is checked.
	grantRole := invite.RoleID
	if grantRole == nil {
		if role, err := a.inviteRole(&invite); err == nil {
			grantRole = &role.ID
		}
	}
	if !a.canGrantRole(userID, orgID, grantRole) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgRoleTooPowerful, nil, "")
	}

	token, err := newInviteToken()
	if err != nil {
		a.Log.Error("Failed to generate invite token", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create invite", nil, "")
	}
	invite.TokenHash = hashInviteToken(token)

	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("Role", "Organization").Create(&invite).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, "invite", invite.ID, models.AuditActionCreated, nil,
			map[string]any{"email": invite.Email, "role_id": invite.RoleID, "max_uses": invite.MaxUses, "expires_at": invite.ExpiresAt})
	}); err != nil {
		a.Log.Error("Failed to create invite", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create invite", nil, "")
	}

	return r.SendEnvelope(map[string]any{
		"invite": inviteToResponse(&invite, time.Now()),
		"token":  token,
	})
}

// RevokeInvite cancels an invite so its link stops working.
func (a *App) RevokeInvite(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceUsers, models.ActionWrite)
	if err != nil {
		return nil
	}
	id, err := parsePathUUID(r, "id", "invite")
	if err != nil {
		return nil
	}
	now := time.Now()
	var revoked int64
	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.OrganizationInvite{}).
			Where("id = ? AND organization_id = ?", id, orgID).
			Updates(map[string]any{"revoked": true, "revoked_at": now})
		if res.Error != nil {
			return res.Error
		}
		if revoked = res.RowsAffected; revoked == 0 {
			return nil
		}
		return a.logAuditTx(tx, orgID, userID, "invite", id, models.AuditActionDeleted, nil, nil)
	}); err != nil {
		a.Log.Error("Failed to revoke invite", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to cancel invite", nil, "")
	}
	if revoked == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Invite not found", nil, "")
	}
	return r.SendEnvelope(map[string]string{"message": "Invite cancelled"})
}

// InvitePreview is what the sign-up page shows about an invite before the
// person fills in the form.
type InvitePreview struct {
	OrganizationName string `json:"organization_name"`
	Email            string `json:"email,omitempty"`
	RoleName         string `json:"role_name,omitempty"`
	ExpiresAt        string `json:"expires_at"`
}

// GetInvitePreview is public: it tells the holder of a valid invite link which
// organization it is for. It reveals nothing without the token.
func (a *App) GetInvitePreview(r *fastglue.Request) error {
	token, _ := r.RequestCtx.UserValue("token").(string)
	invite, err := a.findUsableInvite(token)
	if err != nil {
		if errors.Is(err, errInviteUnusable) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, msgInviteUnusable, nil, "")
		}
		a.Log.Error("Failed to look up invite", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load invite", nil, "")
	}
	var org models.Organization
	if err := a.DB.Select("name").Where("id = ?", invite.OrganizationID).First(&org).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, msgInviteUnusable, nil, "")
	}
	preview := InvitePreview{
		OrganizationName: org.Name,
		Email:            invite.Email,
		ExpiresAt:        invite.ExpiresAt.UTC().Format(time.RFC3339),
	}
	if role, err := a.inviteRole(invite); err == nil {
		preview.RoleName = role.Name
	}
	return r.SendEnvelope(preview)
}
