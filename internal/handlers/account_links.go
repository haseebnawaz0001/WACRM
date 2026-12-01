package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// One-time account links (SEC-10).
//
// An admin no longer sets another person's password, or moves them to a new
// email address, directly: either would let an admin take an account over
// without its owner noticing. Instead the admin creates a link. A password
// reset link goes to the person (by email when SMTP is configured, otherwise
// the admin hands it over); an email change takes effect only when someone
// opens the confirmation link sent to the new address.
//
// Links are random 256-bit tokens. Only their SHA-256 is stored, each works
// once, and each expires after userLinkTTL. Issuing a new link of a kind
// retires the user's earlier unused ones.

const userLinkTTL = 24 * time.Hour

const (
	msgLinkUnusable        = "This link is invalid, has expired or has already been used. Ask an administrator for a new one."
	msgOthersPassword      = "Someone else's password can't be set directly. Use Send password reset link on their page instead."
	msgOwnPasswordViaPage  = "To change your own password, use Change password on your profile page."
	msgPasswordTooShort    = "The new password must be at least 8 characters."
	msgPasswordTooLong     = "The new password must be at most 72 bytes."
	msgEmailTaken          = "Email already exists"
	msgLinkEmailFailed     = "The link was created but the email could not be sent. Check the SMTP settings, then try again."
	msgPasswordResetDone   = "Your password has been changed. Sign in with the new password."
	msgEmailChangeDone     = "The email address has been changed."
	msgPasswordResetEmail  = "Reset your password"
	msgEmailChangeSubject  = "Confirm your new email address"
	minPasswordLength      = 8
	maxPasswordBcryptBytes = 72
)

var errLinkUnusable = errors.New(msgLinkUnusable)

// UserLinkResult tells the admin what happened to a link they created.
// Link is present only when it was not emailed: the admin sees it once, to
// hand over themselves.
type UserLinkResult struct {
	Emailed   bool      `json:"emailed"`
	SentTo    string    `json:"sent_to,omitempty"`
	Link      string    `json:"link,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// issueUserToken creates a token of one purpose for a user in tx, retiring
// that user's earlier unused tokens of the same purpose. It returns the token
// in the clear, which is never stored.
func issueUserToken(tx *gorm.DB, orgID, userID, creatorID uuid.UUID, purpose, newEmail string) (string, *models.UserToken, error) {
	now := time.Now()
	if err := tx.Model(&models.UserToken{}).
		Where("user_id = ? AND purpose = ? AND used_at IS NULL", userID, purpose).
		Update("used_at", now).Error; err != nil {
		return "", nil, err
	}
	token, err := newInviteToken()
	if err != nil {
		return "", nil, err
	}
	row := &models.UserToken{
		UserID:         userID,
		OrganizationID: orgID,
		Purpose:        purpose,
		TokenHash:      hashInviteToken(token),
		NewEmail:       newEmail,
		ExpiresAt:      now.Add(userLinkTTL),
		CreatedByID:    &creatorID,
	}
	if err := tx.Create(row).Error; err != nil {
		return "", nil, err
	}
	return token, row, nil
}

// consumeUserToken finds a usable token of the given purpose and marks it
// used in tx. The conditional update is the check, so a link opened twice at
// once works once.
func consumeUserToken(tx *gorm.DB, token, purpose string) (*models.UserToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errLinkUnusable
	}
	var row models.UserToken
	err := tx.Where("token_hash = ? AND purpose = ?", hashInviteToken(token), purpose).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errLinkUnusable
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	res := tx.Model(&models.UserToken{}).
		Where("id = ? AND used_at IS NULL AND expires_at > ?", row.ID, now).
		Update("used_at", now)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, errLinkUnusable
	}
	return &row, nil
}

// linkBaseURL is where emailed and displayed links start: smtp.link_base_url
// when set, otherwise the address the admin is using.
func (a *App) linkBaseURL(r *fastglue.Request) string {
	if base := strings.TrimRight(strings.TrimSpace(a.Config.SMTP.LinkBaseURL), "/"); base != "" {
		return base
	}
	scheme := "https"
	if !r.RequestCtx.IsTLS() && a.Config.App.Environment == "development" {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s%s", scheme, string(r.RequestCtx.Host()), sanitizeRedirectPath(a.Config.Server.BasePath))
}

// deliverUserLink emails a link when a mail server is configured, and
// otherwise returns it for the admin to hand over.
func (a *App) deliverUserLink(to, subject, body, link string, expiresAt time.Time) (UserLinkResult, error) {
	if a.Mailer == nil || !a.Mailer.Enabled() {
		return UserLinkResult{Link: link, ExpiresAt: expiresAt}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := a.Mailer.Send(ctx, to, subject, body); err != nil {
		return UserLinkResult{}, err
	}
	return UserLinkResult{Emailed: true, SentTo: to, ExpiresAt: expiresAt}, nil
}

func passwordProblem(pw string) string {
	if len(pw) < minPasswordLength {
		return msgPasswordTooShort
	}
	if len(pw) > maxPasswordBcryptBytes {
		return msgPasswordTooLong
	}
	return ""
}

// loadManagedUser loads a user of this organization whom the actor may manage
// (checkCanManage), with their role in this org. It answers the request itself
// and returns nil when they cannot.
func (a *App) loadManagedUser(r *fastglue.Request, actorID, orgID, targetID uuid.UUID) *models.User {
	var user models.User
	if err := a.DB.
		Select("users.*").
		Joins("JOIN user_organizations ON user_organizations.user_id = users.id AND user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL", orgID).
		Where("users.id = ? AND users.deleted_at IS NULL", targetID).
		First(&user).Error; err != nil {
		_ = r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
		return nil
	}
	var roleID *uuid.UUID
	var membership models.UserOrganization
	if err := a.DB.Where("user_id = ? AND organization_id = ?", targetID, orgID).First(&membership).Error; err == nil {
		roleID = membership.RoleID
	}
	if !a.checkCanManage(r, actorID, orgID, &user, roleID) {
		return nil
	}
	// Someone who also belongs to another organization would carry this
	// organization's reset into that one, so only a super admin may reset
	// their sign-in details (SEC-10).
	if !a.IsSuperAdmin(actorID) {
		var otherOrgs int64
		a.DB.Model(&models.UserOrganization{}).
			Where("user_id = ? AND organization_id <> ?", targetID, orgID).Count(&otherOrgs)
		if otherOrgs > 0 || user.OrganizationID != orgID {
			_ = r.SendErrorEnvelope(fasthttp.StatusForbidden,
				"This person also belongs to another organization, so only a super admin can change their email or password.", nil, "")
			return nil
		}
	}
	return &user
}

// CreatePasswordResetLink creates a one-time password reset link for another
// user (POST /api/users/{id}/password-reset-link). It is emailed to them when
// SMTP is configured; otherwise the response carries the link, once.
func (a *App) CreatePasswordResetLink(r *fastglue.Request) error {
	orgID, actorID, err := a.requireAuth(r, models.ResourceUsers, models.ActionWrite)
	if err != nil {
		return nil
	}
	id, err := parsePathUUID(r, "id", "user")
	if err != nil {
		return nil
	}
	if id == actorID {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgOwnPasswordViaPage, nil, "")
	}
	user := a.loadManagedUser(r, actorID, orgID, id)
	if user == nil {
		return nil
	}

	var token string
	var row *models.UserToken
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		token, row, err = issueUserToken(tx, orgID, user.ID, actorID, models.UserTokenPasswordReset, "")
		if err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, actorID, "user", user.ID, models.AuditActionUpdated, nil, nil,
			map[string]any{"field": "password_reset_link", "old_value": nil, "new_value": "created"})
	})
	if err != nil {
		a.Log.Error("Failed to create password reset link", "error", err, "user_id", user.ID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create the reset link", nil, "")
	}

	link := a.linkBaseURL(r) + "/reset-password?token=" + url.QueryEscape(token)
	body := fmt.Sprintf("Hello %s,\n\nAn administrator of %s created a link for you to set a new password:\n\n%s\n\n"+
		"The link works once and expires in 24 hours. If you did not expect this, ask your administrator.\n",
		user.FullName, a.Config.App.Name, link)
	result, err := a.deliverUserLink(user.Email, msgPasswordResetEmail, body, link, row.ExpiresAt)
	if err != nil {
		a.Log.Error("Failed to email password reset link", "error", err, "user_id", user.ID)
		return r.SendErrorEnvelope(fasthttp.StatusBadGateway, msgLinkEmailFailed, nil, "")
	}
	return r.SendEnvelope(result)
}

// deliverEmailChange sends (or returns) the confirmation link for a pending
// email change. The link goes to the NEW address: opening it proves that
// address belongs to someone who should have it.
func (a *App) deliverEmailChange(r *fastglue.Request, user *models.User, newEmail, token string, expiresAt time.Time) (UserLinkResult, error) {
	link := a.linkBaseURL(r) + "/confirm-email?token=" + url.QueryEscape(token)
	body := fmt.Sprintf("Hello %s,\n\nAn administrator of %s asked to change the email address of your account to this one. "+
		"Open this link to confirm it:\n\n%s\n\nThe link works once and expires in 24 hours. If you did not expect this, ignore this email.\n",
		user.FullName, a.Config.App.Name, link)
	return a.deliverUserLink(newEmail, msgEmailChangeSubject, body, link, expiresAt)
}

// ResetPasswordRequest is the body of POST /api/auth/password-reset.
type ResetPasswordRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// ResetPassword sets a new password with a one-time reset link (public,
// rate limited). Every session the user had is revoked.
func (a *App) ResetPassword(r *fastglue.Request) error {
	var req ResetPasswordRequest
	if err := r.Decode(&req, "json"); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}
	if msg := passwordProblem(req.Password); msg != "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msg, nil, "")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgPasswordTooLong, nil, "")
	}

	var userID uuid.UUID
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		row, err := consumeUserToken(tx, req.Token, models.UserTokenPasswordReset)
		if err != nil {
			return err
		}
		res := tx.Model(&models.User{}).Where("id = ?", row.UserID).Update("password_hash", string(hash))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errLinkUnusable // the account was deleted
		}
		userID = row.UserID
		return a.logAuditTx(tx, row.OrganizationID, row.UserID, "user", row.UserID, models.AuditActionUpdated, nil, nil,
			map[string]any{"field": "password", "old_value": "********", "new_value": "******** (reset link)"})
	})
	if errors.Is(err, errLinkUnusable) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgLinkUnusable, nil, "")
	}
	if err != nil {
		a.Log.Error("Failed to reset password", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to reset the password", nil, "")
	}

	// Whoever was signed in as this user, including someone who knew the
	// old password, has to sign in again.
	a.revokeUserSessions(userID)
	a.InvalidateUserPermissionsCache(userID)
	return r.SendEnvelope(map[string]string{"message": msgPasswordResetDone})
}

// ConfirmEmailRequest is the body of POST /api/auth/confirm-email.
type ConfirmEmailRequest struct {
	Token string `json:"token"`
}

// ConfirmEmailChange completes an email change with the link sent to the new
// address (public, rate limited).
func (a *App) ConfirmEmailChange(r *fastglue.Request) error {
	var req ConfirmEmailRequest
	if err := r.Decode(&req, "json"); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	errTaken := errors.New(msgEmailTaken)
	var newEmail string
	err := a.DB.Transaction(func(tx *gorm.DB) error {
		row, err := consumeUserToken(tx, req.Token, models.UserTokenEmailChange)
		if err != nil {
			return err
		}
		var user models.User
		if err := tx.Where("id = ?", row.UserID).First(&user).Error; err != nil {
			return errLinkUnusable
		}
		var taken int64
		if err := tx.Model(&models.User{}).
			Where("LOWER(email) = LOWER(?) AND id <> ?", row.NewEmail, row.UserID).
			Count(&taken).Error; err != nil {
			return err
		}
		if taken > 0 {
			return errTaken
		}
		before := userAuditSnapshot(&user)
		if err := tx.Model(&models.User{}).Where("id = ?", row.UserID).Update("email", row.NewEmail).Error; err != nil {
			return err
		}
		user.Email = row.NewEmail
		newEmail = row.NewEmail
		return a.logAuditTx(tx, row.OrganizationID, row.UserID, "user", row.UserID, models.AuditActionUpdated,
			before, userAuditSnapshot(&user))
	})
	switch {
	case errors.Is(err, errLinkUnusable):
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgLinkUnusable, nil, "")
	case errors.Is(err, errTaken):
		return r.SendErrorEnvelope(fasthttp.StatusConflict, "Another account already uses this email address.", nil, "")
	case err != nil:
		a.Log.Error("Failed to confirm email change", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to change the email address", nil, "")
	}
	return r.SendEnvelope(map[string]string{"message": msgEmailChangeDone, "email": newEmail})
}
