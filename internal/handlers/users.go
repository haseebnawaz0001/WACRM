package handlers

import (
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/entityrefs"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/transfers"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// UserRequest represents the request body for creating/updating a user.
// Note: is_super_admin is intentionally excluded to prevent mass assignment.
// Super admin status changes are handled via parseSuperAdminField.
type UserRequest struct {
	Email    string     `json:"email"`
	Password string     `json:"password"`
	FullName string     `json:"full_name"`
	RoleID   *uuid.UUID `json:"role_id"`
	IsActive *bool      `json:"is_active"`
	// CurrentPassword is required when a user changes their own email.
	CurrentPassword string `json:"current_password"`
}

// superAdminField is used to extract is_super_admin separately from the request body.
// Only super admins can use this field.
type superAdminField struct {
	IsSuperAdmin *bool `json:"is_super_admin"`
}

// parseSuperAdminField extracts is_super_admin from the raw request body.
func parseSuperAdminField(r *fastglue.Request) *bool {
	var f superAdminField
	if err := r.Decode(&f, "json"); err != nil {
		return nil
	}
	return f.IsSuperAdmin
}

// UserResponse represents the response for a user (without sensitive data)
type UserResponse struct {
	ID             uuid.UUID    `json:"id"`
	Email          string       `json:"email"`
	FullName       string       `json:"full_name"`
	RoleID         *uuid.UUID   `json:"role_id,omitempty"`
	Role           *RoleInfo    `json:"role,omitempty"`
	IsActive       bool         `json:"is_active"`
	IsAvailable    bool         `json:"is_available"`
	IsSuperAdmin   bool         `json:"is_super_admin"`
	IsMember       bool         `json:"is_member"`
	OrganizationID uuid.UUID    `json:"organization_id"`
	Settings       models.JSONB `json:"settings,omitempty"`
	// OrgTimezone and OrgDateFormat travel with the current user so the client
	// can render dates the way the organization reads them (plan 10, S11). Both
	// settings already existed and nothing outside the settings page could see
	// them, so every date in the product was formatted as en-US in the
	// browser's own timezone. They are populated on the current-user endpoint
	// only; a user list has no business carrying org settings on every row.
	OrgTimezone   string `json:"org_timezone,omitempty"`
	OrgDateFormat string `json:"org_date_format,omitempty"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	// PendingEmail is set on an update that asked to change someone else's
	// email: the change waits for the link sent to the new address (SEC-10).
	PendingEmail *PendingEmailChange `json:"pending_email_change,omitempty"`
}

// PermissionInfo represents permission info in role response
type PermissionInfo struct {
	ID          uuid.UUID `json:"id"`
	Resource    string    `json:"resource"`
	Action      string    `json:"action"`
	Description string    `json:"description,omitempty"`
}

// RoleInfo represents role info in user response
type RoleInfo struct {
	ID          uuid.UUID        `json:"id"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	IsSystem    bool             `json:"is_system"`
	Permissions []PermissionInfo `json:"permissions"`
}

// UserSettingsRequest represents notification/settings preferences
type UserSettingsRequest struct {
	EmailNotifications bool `json:"email_notifications"`
	NewMessageAlerts   bool `json:"new_message_alerts"`
	CampaignUpdates    bool `json:"campaign_updates"`
	// Timezone overrides the organization's for this user (plan 10, S11).
	// A pointer so "not sent" and "cleared" are different: clients that predate
	// the field must not silently wipe an override the user set.
	Timezone *string `json:"timezone,omitempty"`

	// Notifications holds per-type in-app and sound preferences, keyed by
	// notification type (plan 00, F5): {"task_due": {"in_app": true,
	// "sound": false}}.
	//
	// notify.Send has read these since the bell shipped; nothing could set
	// them, so every user was on the default for every type and an agent
	// getting a sound for each of forty campaign updates had no way to stop
	// it but to mute the tab. A pointer for the same reason as the timezone.
	Notifications *map[string]NotificationPreference `json:"notifications,omitempty"`
}

// NotificationPreference is what a user wants for one notification type.
type NotificationPreference struct {
	InApp bool `json:"in_app"`
	Sound bool `json:"sound"`
}

// ChangePasswordRequest represents the request body for changing password
type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// ListUsers returns all users for the organization
func (a *App) ListUsers(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourceUsers, models.ActionRead)
	if err != nil {
		return nil
	}

	pg := parsePagination(r)
	search := string(r.RequestCtx.QueryArgs().Peek("search"))
	roleIDParam := string(r.RequestCtx.QueryArgs().Peek("role_id"))
	onlineOnly := string(r.RequestCtx.QueryArgs().Peek("online_only")) == "true"

	// Online user IDs for this org — fetched once and reused for both the
	// online_only filter and the online_count badge in the response.
	var onlineIDs []uuid.UUID
	if a.WSHub != nil {
		onlineIDs = a.WSHub.OnlineUserIDs(orgID)
	}

	// Query users via user_organizations to include cross-org members.
	joinClause := "JOIN user_organizations ON user_organizations.user_id = users.id AND user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL"

	countQuery := a.DB.Joins(joinClause, orgID).Where("users.deleted_at IS NULL")
	dataQuery := a.DB.Joins(joinClause, orgID).Where("users.deleted_at IS NULL")
	if search != "" {
		countQuery = countQuery.Where("users.full_name ILIKE ? OR users.email ILIKE ?", "%"+search+"%", "%"+search+"%")
		dataQuery = dataQuery.Where("users.full_name ILIKE ? OR users.email ILIKE ?", "%"+search+"%", "%"+search+"%")
	}
	if roleIDParam != "" {
		if roleUUID, err := uuid.Parse(roleIDParam); err == nil {
			countQuery = countQuery.Where("user_organizations.role_id = ?", roleUUID)
			dataQuery = dataQuery.Where("user_organizations.role_id = ?", roleUUID)
		}
	}
	if onlineOnly {
		if len(onlineIDs) == 0 {
			return r.SendEnvelope(map[string]any{
				"users":        []UserResponse{},
				"total":        0,
				"page":         pg.Page,
				"limit":        pg.Limit,
				"online_count": 0,
			})
		}
		countQuery = countQuery.Where("users.id IN ?", onlineIDs)
		dataQuery = dataQuery.Where("users.id IN ?", onlineIDs)
	}

	var total int64
	countQuery.Model(&models.User{}).Count(&total)

	var users []models.User
	if err := pg.Apply(dataQuery.Order("users.created_at DESC")).
		Find(&users).Error; err != nil {
		a.Log.Error("Failed to list users", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list users", nil, "")
	}

	// Fetch org-specific roles and membership info from user_organizations
	userIDs := make([]uuid.UUID, len(users))
	for i, u := range users {
		userIDs[i] = u.ID
	}
	var orgMemberships []models.UserOrganization
	if len(userIDs) > 0 {
		a.DB.Where("user_id IN ? AND organization_id = ?", userIDs, orgID).
			Preload("Role").
			Find(&orgMemberships)
	}
	orgRoleMap := make(map[uuid.UUID]*models.CustomRole, len(orgMemberships))
	for _, m := range orgMemberships {
		if m.Role != nil {
			orgRoleMap[m.UserID] = m.Role
		}
	}

	// Build home org map from already-fetched users (no extra query needed)
	homeOrgMap := make(map[uuid.UUID]uuid.UUID, len(users))
	for _, u := range users {
		homeOrgMap[u.ID] = u.OrganizationID
	}

	// Convert to response format, using org-specific role
	response := make([]UserResponse, len(users))
	for i, user := range users {
		// Override user's role with org-specific role for response
		if orgRole, ok := orgRoleMap[user.ID]; ok {
			user.Role = orgRole
			user.RoleID = &orgRole.ID
		}
		resp := userToResponse(user)
		resp.IsMember = homeOrgMap[user.ID] != orgID
		response[i] = resp
	}

	return r.SendEnvelope(map[string]any{
		"users":        response,
		"total":        total,
		"page":         pg.Page,
		"limit":        pg.Limit,
		"online_count": len(onlineIDs),
	})
}

// GetUser returns a single user
func (a *App) GetUser(r *fastglue.Request) error {
	orgID, currentUserID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	id, err := parsePathUUID(r, "id", "user")
	if err != nil {
		return nil
	}

	// Anyone may read their own record; other users need users:read.
	if id != currentUserID {
		if err := a.requirePermission(r, currentUserID, models.ResourceUsers, models.ActionRead); err != nil {
			return nil
		}
	}

	// Query via user_organizations to find both native and cross-org members.
	// Select("users.*") avoids column conflict with user_organizations.organization_id.
	var user models.User
	if err := a.DB.
		Select("users.*").
		Joins("JOIN user_organizations ON user_organizations.user_id = users.id AND user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL", orgID).
		Where("users.id = ? AND users.deleted_at IS NULL", id).
		First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	// Load org-specific role from user_organizations
	var userOrg models.UserOrganization
	if err := a.DB.Where("user_id = ? AND organization_id = ?", id, orgID).Preload("Role").First(&userOrg).Error; err == nil && userOrg.RoleID != nil {
		user.RoleID = userOrg.RoleID
		user.Role = userOrg.Role
	} else {
		a.DB.Preload("Role").First(&user, user.ID)
	}

	resp := userToResponse(user)
	resp.IsMember = user.OrganizationID != orgID
	return r.SendEnvelope(resp)
}

// CreateUser creates a new user (admin only)
func (a *App) CreateUser(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceUsers, models.ActionWrite)
	if err != nil {
		return nil
	}

	var req UserRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Validate required fields
	if req.Email == "" || req.Password == "" || req.FullName == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Email, password, and full_name are required", nil, "")
	}

	// Validate email format
	if _, err := mail.ParseAddress(req.Email); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid email format", nil, "")
	}

	// Determine role
	var roleID *uuid.UUID
	if req.RoleID != nil {
		// Validate role exists and belongs to org
		var role models.CustomRole
		if err := a.DB.Where("id = ? AND organization_id = ?", req.RoleID, orgID).First(&role).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid role", nil, "")
		}
		roleID = req.RoleID
	} else {
		// No role specified, use default role
		var defaultRole models.CustomRole
		if err := a.DB.Where("organization_id = ? AND is_default = ?", orgID, true).First(&defaultRole).Error; err == nil {
			roleID = &defaultRole.ID
		}
	}

	// Check if email already exists (including soft-deleted users)
	var existingUser models.User
	if err := a.DB.Where("email = ?", req.Email).First(&existingUser).Error; err == nil {
		return r.SendErrorEnvelope(fasthttp.StatusConflict, "Email already exists", nil, "")
	}

	// Hash password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		a.Log.Error("Failed to hash password", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create user", nil, "")
	}

	isSuperAdmin := false
	if saField := parseSuperAdminField(r); saField != nil && *saField {
		if !a.IsSuperAdmin(userID) {
			return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Only super admins can create super admins", nil, "")
		}
		isSuperAdmin = true
	}

	// Check for soft-deleted user with same email and restore them
	var softDeleted models.User
	if err := a.DB.Unscoped().Where("email = ? AND deleted_at IS NOT NULL", req.Email).First(&softDeleted).Error; err == nil {
		// Restore the soft-deleted user with new details; the restore and its
		// audit row commit together (SEC-34).
		if err := a.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Unscoped().Model(&softDeleted).Updates(map[string]any{
				"deleted_at":      nil,
				"organization_id": orgID,
				"password_hash":   string(hashedPassword),
				"full_name":       req.FullName,
				"role_id":         roleID,
				"is_active":       true,
				"is_super_admin":  isSuperAdmin,
			}).Error; err != nil {
				return err
			}

			// Restore or create UserOrganization entry. Best effort, as it
			// always was: a savepoint keeps a failure here from aborting the
			// rest of the transaction.
			_ = tx.Transaction(func(sp *gorm.DB) error {
				var existingOrg models.UserOrganization
				if err := sp.Unscoped().Where("user_id = ? AND organization_id = ?", softDeleted.ID, orgID).First(&existingOrg).Error; err == nil {
					return sp.Unscoped().Model(&existingOrg).Updates(map[string]any{
						"deleted_at": nil,
						"role_id":    roleID,
						"is_default": true,
					}).Error
				}
				return sp.Create(&models.UserOrganization{
					UserID:         softDeleted.ID,
					OrganizationID: orgID,
					RoleID:         roleID,
					IsDefault:      true,
				}).Error
			})

			// Load role for response
			if roleID != nil {
				var role models.CustomRole
				if err := tx.Where("id = ?", *roleID).First(&role).Error; err == nil {
					softDeleted.Role = &role
				}
			}
			softDeleted.OrganizationID = orgID
			softDeleted.PasswordHash = string(hashedPassword)
			softDeleted.FullName = req.FullName
			softDeleted.RoleID = roleID
			softDeleted.IsActive = true
			softDeleted.IsSuperAdmin = isSuperAdmin

			return a.logAuditTx(tx, orgID, userID,
				"user", softDeleted.ID, models.AuditActionCreated, nil, userAuditSnapshot(&softDeleted))
		}); err != nil {
			a.Log.Error("Failed to restore user", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create user", nil, "")
		}

		return r.SendEnvelope(userToResponse(softDeleted))
	}

	user := models.User{
		OrganizationID: orgID,
		Email:          req.Email,
		PasswordHash:   string(hashedPassword),
		FullName:       req.FullName,
		RoleID:         roleID,
		IsActive:       true,
		IsSuperAdmin:   isSuperAdmin,
	}

	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&user).Error; err != nil {
			return err
		}

		// Create UserOrganization entry, in a savepoint so a failure stays
		// non-fatal as it always was.
		userOrg := models.UserOrganization{
			UserID:         user.ID,
			OrganizationID: orgID,
			RoleID:         roleID,
			IsDefault:      true,
		}
		if err := tx.Transaction(func(sp *gorm.DB) error { return sp.Create(&userOrg).Error }); err != nil {
			a.Log.Error("Failed to create user organization entry", "error", err)
			// Non-fatal: user was already created
		}

		// Load role for response
		tx.Preload("Role").First(&user, user.ID)

		return a.logAuditTx(tx, orgID, userID,
			"user", user.ID, models.AuditActionCreated, nil, userAuditSnapshot(&user))
	}); err != nil {
		a.Log.Error("Failed to create user", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create user", nil, "")
	}

	return r.SendEnvelope(userToResponse(user))
}

// UpdateUser updates a user
func (a *App) UpdateUser(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	currentUserID, _ := r.RequestCtx.UserValue("user_id").(uuid.UUID)

	id, err := parsePathUUID(r, "id", "user")
	if err != nil {
		return nil
	}

	isSelf := currentUserID == id

	// Users can update themselves, others need users:write permission
	if !isSelf && !a.HasPermission(currentUserID, models.ResourceUsers, models.ActionWrite, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions", nil, "")
	}

	// Find user via user_organizations (supports cross-org members).
	// Select("users.*") avoids column conflict with user_organizations.organization_id.
	var user models.User
	if err := a.DB.
		Select("users.*").
		Joins("JOIN user_organizations ON user_organizations.user_id = users.id AND user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL", orgID).
		Where("users.id = ? AND users.deleted_at IS NULL", id).
		Preload("Role").
		First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	isMember := user.OrganizationID != orgID

	// The role that matters here is the one held in this org.
	var userOrg models.UserOrganization
	if err := a.DB.Where("user_id = ? AND organization_id = ?", id, orgID).Preload("Role").First(&userOrg).Error; err == nil && userOrg.RoleID != nil {
		user.RoleID = userOrg.RoleID
		user.Role = userOrg.Role
	}
	currentRoleID := user.RoleID

	// Snapshot before changes for audit log diff.
	oldSnap := userAuditSnapshot(&user)

	var req UserRequest
	if err := r.Decode(&req, "json"); err != nil {
		a.Log.Error("UpdateUser: Failed to decode request", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	actorIsSuper := a.IsSuperAdmin(currentUserID)
	roleRequested := req.RoleID != nil && (currentRoleID == nil || *currentRoleID != *req.RoleID)
	emailChanging := req.Email != "" && !strings.EqualFold(req.Email, user.Email)
	passwordChanging := req.Password != ""

	// Only users with users:write permission can change roles
	if roleRequested && !a.HasPermission(currentUserID, models.ResourceUsers, models.ActionWrite, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions to change roles", nil, "")
	}

	if isSelf {
		// Your own role is changed by someone else (SEC-12).
		if roleRequested && !actorIsSuper {
			return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgOwnRole, nil, "")
		}
		// Your own password goes through Change password, which checks the
		// current one; your email needs the current password too. Otherwise
		// a borrowed session is enough to take the account over (SEC-12).
		if passwordChanging {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgOwnPasswordViaPage, nil, "")
		}
		if emailChanging {
			if req.CurrentPassword == "" ||
				bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.CurrentPassword)) != nil {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
					"To change your own email, enter your current password.", nil, "")
			}
		}
	} else {
		// Editing someone else: never a super admin unless you are one, and
		// never someone with access you lack (SEC-10, SEC-12).
		if !a.checkCanManage(r, currentUserID, orgID, &user, currentRoleID) {
			return nil
		}
		// Nobody sets someone else's password: they get a one-time reset
		// link instead, so the owner always chooses it (SEC-10).
		if passwordChanging {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgOthersPassword, nil, "")
		}
		// Someone who also belongs to another org would carry this org's
		// password reset into that one, so only a super admin may change their
		// sign-in details (SEC-10).
		if (emailChanging || passwordChanging) && !actorIsSuper {
			var otherOrgs int64
			a.DB.Model(&models.UserOrganization{}).
				Where("user_id = ? AND organization_id <> ?", id, orgID).Count(&otherOrgs)
			if otherOrgs > 0 {
				return r.SendErrorEnvelope(fasthttp.StatusForbidden,
					"This person also belongs to another organization, so only a super admin can change their email or password.", nil, "")
			}
		}
	}

	var newRole *models.CustomRole
	if req.RoleID != nil {
		var role models.CustomRole
		if err := a.DB.Where("id = ? AND organization_id = ?", req.RoleID, orgID).First(&role).Error; err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid role", nil, "")
		}
		newRole = &role
		if roleRequested && !a.canGrantRole(currentUserID, orgID, &role.ID) {
			return r.SendErrorEnvelope(fasthttp.StatusForbidden, msgRoleTooPowerful, nil, "")
		}
	}

	// For cross-org members, only allow role updates
	if isMember {
		if req.RoleID == nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Only role can be updated for organization members", nil, "")
		}
		err := a.DB.Transaction(func(tx *gorm.DB) error {
			if isAdminRole(tx, orgID, currentRoleID) && !isAdminRole(tx, orgID, req.RoleID) {
				if err := guardLastAdmin(tx, orgID, id); err != nil {
					return err
				}
			}
			if err := tx.Model(&models.UserOrganization{}).
				Where("user_id = ? AND organization_id = ?", id, orgID).
				Update("role_id", req.RoleID).Error; err != nil {
				return err
			}
			after := user
			after.RoleID = req.RoleID
			after.Role = newRole
			return a.logAuditTx(tx, orgID, currentUserID,
				"user", user.ID, models.AuditActionUpdated, oldSnap, userAuditSnapshot(&after))
		})
		if err != nil {
			return a.sendLastAdminOr(r, err, "Failed to update member role", "Failed to update member role")
		}
		a.InvalidateUserPermissionsCache(user.ID)

		// Return updated response
		user.RoleID = req.RoleID
		user.Role = newRole

		resp := userToResponse(user)
		resp.IsMember = true
		return r.SendEnvelope(resp)
	}

	// Native user: full update
	pendingEmail := ""
	if emailChanging {
		if _, err := mail.ParseAddress(req.Email); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid email format", nil, "")
		}
		var existingUser models.User
		if err := a.DB.Where("LOWER(email) = LOWER(?) AND id != ?", req.Email, id).First(&existingUser).Error; err == nil {
			return r.SendErrorEnvelope(fasthttp.StatusConflict, msgEmailTaken, nil, "")
		}
		if isSelf {
			// Confirmed above with the current password.
			user.Email = req.Email
		} else {
			// Someone else's address changes only when the link sent to the
			// new address is opened (SEC-10).
			pendingEmail = req.Email
		}
	}
	if req.FullName != "" {
		user.FullName = req.FullName
	}

	// Handle role update
	roleChanged := false
	if req.RoleID != nil {
		roleChanged = roleRequested
		user.RoleID = req.RoleID
		user.Role = nil // Clear the preloaded role to prevent GORM from using the old association
	}

	deactivated := false
	activeChanged := false
	if req.IsActive != nil {
		// Prevent user from deactivating themselves
		if isSelf && !*req.IsActive {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Cannot deactivate yourself", nil, "")
		}
		deactivated = user.IsActive && !*req.IsActive
		activeChanged = user.IsActive != *req.IsActive
		user.IsActive = *req.IsActive
	}

	// Handle super admin update - only superadmins can change this
	superAdminChanged := false
	if saField := parseSuperAdminField(r); saField != nil {
		if !actorIsSuper {
			return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Only super admins can modify super admin status", nil, "")
		}
		// Prevent removing own super admin status
		if isSelf && !*saField && user.IsSuperAdmin {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Cannot remove your own super admin status", nil, "")
		}
		superAdminChanged = user.IsSuperAdmin != *saField
		user.IsSuperAdmin = *saField
	}

	var auditExtras []map[string]any
	if pendingEmail != "" {
		auditExtras = append(auditExtras, map[string]any{
			"field": "email_change_requested", "old_value": nil, "new_value": pendingEmail,
		})
	}
	var emailToken string
	var emailTokenRow *models.UserToken

	losesAdmin := deactivated || (roleChanged && isAdminRole(a.DB, orgID, currentRoleID) && !isAdminRole(a.DB, orgID, req.RoleID))
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if losesAdmin {
			if err := guardLastAdmin(tx, orgID, id); err != nil {
				return err
			}
		}
		if err := tx.Save(&user).Error; err != nil {
			return err
		}
		if roleChanged {
			// Keep the membership row, which is what permissions read, in step.
			if err := tx.Model(&models.UserOrganization{}).
				Where("user_id = ? AND organization_id = ?", user.ID, orgID).
				Update("role_id", user.RoleID).Error; err != nil {
				return err
			}
		}
		// Load the role so the audit row names it, then record the change in
		// the same transaction (SEC-34).
		if err := tx.Preload("Role").First(&user, user.ID).Error; err != nil {
			return err
		}
		if pendingEmail != "" {
			var err error
			emailToken, emailTokenRow, err = issueUserToken(tx, orgID, user.ID, currentUserID, models.UserTokenEmailChange, pendingEmail)
			if err != nil {
				return err
			}
		}
		return a.logAuditTx(tx, orgID, currentUserID,
			"user", user.ID, models.AuditActionUpdated, oldSnap, userAuditSnapshot(&user), auditExtras...)
	})
	if err != nil {
		return a.sendLastAdminOr(r, err, "Failed to update user", "Failed to update user")
	}

	// A deactivated user's live work has to go somewhere (plan 10, S8).
	// Leaving it in place is the worst outcome: conversations stay assigned to
	// somebody who can no longer sign in, so they show in neither the Unassigned
	// view nor any active agent's list, and their API keys keep authenticating.
	if deactivated {
		a.releaseUserWork(orgID, id, currentUserID)
	}

	// Anything that changes what the user may do clears their cached
	// permissions and session status, so it applies on their next request
	// rather than when a cache entry happens to expire (SEC-13).
	if roleChanged || activeChanged || superAdminChanged {
		a.InvalidateUserPermissionsCache(user.ID)
	}
	// A deactivated account must sign in again everywhere (SEC-04).
	if deactivated {
		a.revokeUserSessions(user.ID)
	}

	resp := userToResponse(user)
	if emailTokenRow != nil {
		result, err := a.deliverEmailChange(r, &user, pendingEmail, emailToken, emailTokenRow.ExpiresAt)
		if err != nil {
			a.Log.Error("Failed to email the email-change link", "error", err, "user_id", user.ID)
			return r.SendErrorEnvelope(fasthttp.StatusBadGateway, msgLinkEmailFailed, nil, "")
		}
		resp.PendingEmail = &PendingEmailChange{Email: pendingEmail, UserLinkResult: result}
	}
	return r.SendEnvelope(resp)
}

// PendingEmailChange reports an email change waiting for confirmation.
type PendingEmailChange struct {
	Email string `json:"email"`
	UserLinkResult
}

// DeleteUser deletes a user or removes a member from the organization
func (a *App) DeleteUser(r *fastglue.Request) error {
	orgID, err := a.getOrgID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	currentUserID, _ := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !a.HasPermission(currentUserID, models.ResourceUsers, models.ActionDelete, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Insufficient permissions", nil, "")
	}

	id, err := parsePathUUID(r, "id", "user")
	if err != nil {
		return nil
	}

	// Prevent user from deleting/removing themselves
	if currentUserID == id {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Cannot delete yourself", nil, "")
	}

	// Find user via user_organizations (supports cross-org members).
	// Select("users.*") avoids column conflict with user_organizations.organization_id.
	var user models.User
	if err := a.DB.
		Select("users.*").
		Joins("JOIN user_organizations ON user_organizations.user_id = users.id AND user_organizations.organization_id = ? AND user_organizations.deleted_at IS NULL", orgID).
		Where("users.id = ? AND users.deleted_at IS NULL", id).
		Preload("Role").
		First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	var targetRoleID *uuid.UUID
	var membership models.UserOrganization
	if err := a.DB.Where("user_id = ? AND organization_id = ?", id, orgID).First(&membership).Error; err == nil {
		targetRoleID = membership.RoleID
	}
	if !a.checkCanManage(r, currentUserID, orgID, &user, targetRoleID) {
		return nil
	}

	isMember := user.OrganizationID != orgID

	if isMember {
		// Cross-org member: only remove from this organization
		err := a.DB.Transaction(func(tx *gorm.DB) error {
			if err := guardLastAdmin(tx, orgID, id); err != nil {
				return err
			}
			if err := tx.Where("user_id = ? AND organization_id = ?", id, orgID).Delete(&models.UserOrganization{}).Error; err != nil {
				return err
			}
			return a.logAuditTx(tx, orgID, currentUserID,
				"user", id, models.AuditActionDeleted, userAuditSnapshot(&user), nil)
		})
		if err != nil {
			return a.sendLastAdminOr(r, err, "Failed to remove member", "Failed to remove member")
		}
		a.InvalidateUserPermissionsCache(id)
		cleanup := a.releaseUserWork(orgID, id, currentUserID)

		return r.SendEnvelope(map[string]any{
			"message": "Member removed from organization",
			"cleanup": cleanup,
		})
	}

	// Native user: the account goes, and with it every membership. Each org
	// the user belongs to must keep an admin, not just this one (SEC-30).
	var orgIDs []uuid.UUID
	if err := a.DB.Model(&models.UserOrganization{}).Where("user_id = ?", id).Pluck("organization_id", &orgIDs).Error; err != nil {
		a.Log.Error("Failed to list user memberships", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete user", nil, "")
	}

	// Check first, so a refused delete does not release the user's work. The
	// work is released before the row goes (once the user is soft-deleted the
	// rows pointing at them point at nothing), and the delete re-checks under
	// lock in case another admin was removed in between.
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		for _, oid := range orgIDs {
			if err := guardLastAdmin(tx, oid, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errLastAdmin) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"This person is the last admin of one of their organizations. Make someone else an admin there first.", nil, "")
		}
		return a.sendLastAdminOr(r, err, "Failed to check admins", "Failed to delete user")
	}

	cleanup := a.releaseUserWork(orgID, id, currentUserID)

	var rowsAffected int64
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		// Re-check under lock: another admin may have been removed meanwhile.
		for _, oid := range orgIDs {
			if err := guardLastAdmin(tx, oid, id); err != nil {
				return err
			}
		}
		res := tx.Where("id = ?", id).Delete(&models.User{})
		if res.Error != nil {
			return res.Error
		}
		rowsAffected = res.RowsAffected
		if err := tx.Where("user_id = ?", id).Delete(&models.UserOrganization{}).Error; err != nil {
			return err
		}
		if rowsAffected == 0 {
			return nil
		}
		return a.logAuditTx(tx, orgID, currentUserID,
			"user", id, models.AuditActionDeleted, userAuditSnapshot(&user), nil)
	})
	if err != nil {
		if errors.Is(err, errLastAdmin) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"This person is the last admin of one of their organizations. Make someone else an admin there first.", nil, "")
		}
		return a.sendLastAdminOr(r, err, "Failed to delete user", "Failed to delete user")
	}
	if rowsAffected == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	a.InvalidateUserPermissionsCache(id)
	a.revokeUserSessions(id)

	return r.SendEnvelope(map[string]any{
		"message": "User deleted successfully",
		"cleanup": cleanup,
	})
}

// releaseUserWork detaches a user from one org's live work and broadcasts the
// transfers it returned to the queue (plan 10, S8).
//
// It never fails the caller: a deactivation that succeeded and a cleanup that
// did not is recoverable, but refusing the deactivation because a segment could
// not be reassigned leaves an account that can still sign in.
func (a *App) releaseUserWork(orgID, userID, actingUserID uuid.UUID) entityrefs.UserCleanup {
	var cleanup entityrefs.UserCleanup
	err := a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		cleanup, err = entityrefs.ReleaseUser(tx, orgID, userID, actingUserID)
		if err != nil {
			return err
		}
		// Each returned transfer is announced in the same transaction, which
		// is also how open transfer lists hear about it (DUP-13).
		for _, transferID := range cleanup.TransferIDs {
			var transfer models.AgentTransfer
			if err := tx.Where("id = ?", transferID).First(&transfer).Error; err != nil {
				return err
			}
			if err := transfers.PublishAssignedTx(tx, &transfer, crmActorForUser(actingUserID)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		a.Log.Error("Failed to release user work", "error", err, "user_id", userID)
		return entityrefs.UserCleanup{}
	}

	if cleanup.TransfersReturned > 0 || cleanup.ConversationsUnassigned > 0 {
		a.Log.Info("Released user work",
			"user_id", userID,
			"transfers_returned", cleanup.TransfersReturned,
			"conversations_unassigned", cleanup.ConversationsUnassigned,
		)
	}

	return cleanup
}

// GetCurrentUser returns the current authenticated user's details
func (a *App) GetCurrentUser(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var user models.User
	if err := a.DB.Where("id = ?", userID).
		Preload("Role").
		First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	// Resolve the active org (honours X-Organization-ID); it may differ from the
	// home org stored on the user row.
	orgID, _ := a.getOrgID(r)
	if orgID != uuid.Nil {
		user.OrganizationID = orgID

		// Check for org-specific role from user_organizations
		var userOrg models.UserOrganization
		if err := a.DB.Where("user_id = ? AND organization_id = ?", userID, orgID).First(&userOrg).Error; err == nil && userOrg.RoleID != nil {
			user.RoleID = userOrg.RoleID
			var role models.CustomRole
			if err := a.DB.Where("id = ?", *userOrg.RoleID).First(&role).Error; err == nil {
				user.Role = &role
			}
		}
	}

	// Load permissions from cache
	if user.Role != nil && user.RoleID != nil {
		cachedPerms, err := a.GetRolePermissionsCached(*user.RoleID)
		if err == nil {
			// Convert cached permission strings back to Permission objects
			permissions := make([]models.Permission, 0, len(cachedPerms))
			for _, p := range cachedPerms {
				parts := splitPermission(p)
				if len(parts) == 2 {
					permissions = append(permissions, models.Permission{
						Resource: parts[0],
						Action:   parts[1],
					})
				}
			}
			user.Role.Permissions = permissions
		}
	}

	resp := userToResponse(user)
	if orgID != uuid.Nil {
		settings := a.getOrgSettingsCached(orgID)
		resp.OrgTimezone, _ = settings["timezone"].(string)
		resp.OrgDateFormat, _ = settings["date_format"].(string)
	}
	return r.SendEnvelope(resp)
}

// splitPermission splits a "resource:action" string
func splitPermission(p string) []string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == ':' {
			return []string{p[:i], p[i+1:]}
		}
	}
	return nil
}

// UpdateCurrentUserSettings updates the current user's notification/preferences settings
func (a *App) UpdateCurrentUserSettings(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var user models.User
	if err := a.DB.Where("id = ?", userID).First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	var req UserSettingsRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Initialize settings if nil
	if user.Settings == nil {
		user.Settings = make(models.JSONB)
	}

	oldNotif := notificationSettingsSnapshot(user.Settings)

	// Update notification settings
	user.Settings["email_notifications"] = req.EmailNotifications
	user.Settings["new_message_alerts"] = req.NewMessageAlerts
	user.Settings["campaign_updates"] = req.CampaignUpdates

	if req.Notifications != nil {
		// Only known types are stored, so a stale client cannot fill the blob
		// with keys nothing reads and no preference can be set for a type the
		// product does not send.
		prefs := map[string]any{}
		for name, pref := range *req.Notifications {
			if !models.IsNotificationType(name) {
				continue
			}
			prefs[name] = map[string]any{"in_app": pref.InApp, "sound": pref.Sound}
		}
		user.Settings["notifications"] = prefs
	}

	if req.Timezone != nil {
		if tz := strings.TrimSpace(*req.Timezone); tz == "" {
			delete(user.Settings, "timezone")
		} else if _, err := time.LoadLocation(tz); err != nil {
			// A zone the server cannot resolve would be stored and then
			// silently ignored everywhere it is read.
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"Unknown timezone", nil, "")
		} else {
			user.Settings["timezone"] = tz
		}
	}

	newNotif := notificationSettingsSnapshot(user.Settings)
	if err := a.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&user).Error; err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID,
			models.ResourceSettingsNotification, userID, models.AuditActionUpdated, oldNotif, newNotif)
	}); err != nil {
		a.Log.Error("Failed to update user settings", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update settings", nil, "")
	}

	return r.SendEnvelope(map[string]any{
		"message":  "Settings updated successfully",
		"settings": user.Settings,
	})
}

// notificationSettingsSnapshot extracts notification-preference fields from
// a user's JSONB settings into a map suitable for audit diffing.
func notificationSettingsSnapshot(settings models.JSONB) map[string]any {
	return map[string]any{
		"email_notifications": settings["email_notifications"],
		"new_message_alerts":  settings["new_message_alerts"],
		"campaign_updates":    settings["campaign_updates"],
		"notifications":       settings["notifications"],
	}
}

// ChangePassword changes the current user's password
func (a *App) ChangePassword(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var user models.User
	if err := a.DB.Where("id = ?", userID).First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	var req ChangePasswordRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Validate required fields
	if req.CurrentPassword == "" || req.NewPassword == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Current password and new password are required", nil, "")
	}

	// Validate new password length
	if len(req.NewPassword) < 6 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "New password must be at least 6 characters", nil, "")
	}

	// Verify current password
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.CurrentPassword)); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Current password is incorrect", nil, "")
	}

	// Hash new password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		a.Log.Error("Failed to hash password", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to change password", nil, "")
	}

	user.PasswordHash = string(hashedPassword)
	if err := a.DB.Save(&user).Error; err != nil {
		a.Log.Error("Failed to update password", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to change password", nil, "")
	}

	return r.SendEnvelope(map[string]string{"message": "Password changed successfully"})
}

// Helper function to convert User to UserResponse
// userAuditSnapshot returns a minimal, diff-friendly representation of a user
// for audit logging. Sensitive fields (password hash) and noisy fields (settings,
// availability, timestamps) are intentionally excluded.
func userAuditSnapshot(user *models.User) map[string]any {
	if user == nil {
		return nil
	}
	snap := map[string]any{
		"full_name":      user.FullName,
		"email":          user.Email,
		"is_active":      user.IsActive,
		"is_super_admin": user.IsSuperAdmin,
	}
	if user.Role != nil {
		snap["role"] = user.Role.Name
	} else {
		snap["role"] = ""
	}
	return snap
}

func userToResponse(user models.User) UserResponse {
	resp := UserResponse{
		ID:             user.ID,
		Email:          user.Email,
		FullName:       user.FullName,
		RoleID:         user.RoleID,
		IsActive:       user.IsActive,
		IsAvailable:    user.IsAvailable,
		IsSuperAdmin:   user.IsSuperAdmin,
		OrganizationID: user.OrganizationID,
		Settings:       user.Settings,
		CreatedAt:      user.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:      user.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}

	// Include role info if loaded
	if user.Role != nil {
		roleInfo := &RoleInfo{
			ID:          user.Role.ID,
			Name:        user.Role.Name,
			Description: user.Role.Description,
			IsSystem:    user.Role.IsSystem,
			Permissions: []PermissionInfo{},
		}

		// Include permissions if loaded
		for _, p := range user.Role.Permissions {
			roleInfo.Permissions = append(roleInfo.Permissions, PermissionInfo{
				ID:          p.ID,
				Resource:    p.Resource,
				Action:      p.Action,
				Description: p.Description,
			})
		}

		resp.Role = roleInfo
	}

	return resp
}

// MyOrganizationResponse represents an organization in the user's org list
type MyOrganizationResponse struct {
	OrganizationID uuid.UUID  `json:"organization_id"`
	Name           string     `json:"name"`
	Slug           string     `json:"slug"`
	RoleID         *uuid.UUID `json:"role_id,omitempty"`
	RoleName       string     `json:"role_name,omitempty"`
	IsDefault      bool       `json:"is_default"`
}

// ListMyOrganizations returns all organizations the current user belongs to
func (a *App) ListMyOrganizations(r *fastglue.Request) error {
	userID, ok := r.RequestCtx.UserValue("user_id").(uuid.UUID)
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var userOrgs []models.UserOrganization
	if err := a.DB.Where("user_id = ?", userID).
		Preload("Organization").
		Preload("Role").
		Find(&userOrgs).Error; err != nil {
		a.Log.Error("Failed to list user organizations", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list organizations", nil, "")
	}

	response := make([]MyOrganizationResponse, 0, len(userOrgs))
	for _, uo := range userOrgs {
		item := MyOrganizationResponse{
			OrganizationID: uo.OrganizationID,
			IsDefault:      uo.IsDefault,
			RoleID:         uo.RoleID,
		}
		if uo.Organization != nil {
			item.Name = uo.Organization.Name
			item.Slug = uo.Organization.Slug
		}
		if uo.Role != nil {
			item.RoleName = uo.Role.Name
		}
		response = append(response, item)
	}

	return r.SendEnvelope(map[string]any{
		"organizations": response,
	})
}

// AvailabilityRequest represents the request body for updating availability
type AvailabilityRequest struct {
	IsAvailable bool `json:"is_available"`
}

// UpdateAvailability updates the current user's availability status (away/available)
func (a *App) UpdateAvailability(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var user models.User
	if err := a.DB.Where("id = ?", userID).First(&user).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "User not found", nil, "")
	}

	var req AvailabilityRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Only log if status is actually changing
	if user.IsAvailable != req.IsAvailable {
		now := time.Now()

		// End the previous availability log (if exists)
		a.DB.Model(&models.UserAvailabilityLog{}).
			Where("user_id = ? AND ended_at IS NULL", userID).
			Update("ended_at", now)

		// Create new availability log
		log := models.UserAvailabilityLog{
			UserID:         userID,
			OrganizationID: orgID,
			IsAvailable:    req.IsAvailable,
			StartedAt:      now,
		}
		if err := a.DB.Create(&log).Error; err != nil {
			a.Log.Error("Failed to create availability log", "error", err)
			// Continue anyway - logging failure shouldn't block availability update
		}
	}

	user.IsAvailable = req.IsAvailable

	if err := a.DB.Save(&user).Error; err != nil {
		a.Log.Error("Failed to update availability", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update availability", nil, "")
	}

	status := "available"
	transfersReturned := 0
	if !req.IsAvailable {
		status = "away"
		// Return agent's active transfers to queue when going away
		transfersReturned = a.ReturnAgentTransfersToQueue(userID, orgID)
	}

	// Get the current break start time if away
	var breakStartedAt *time.Time
	if !req.IsAvailable {
		var currentLog models.UserAvailabilityLog
		if err := a.DB.Where("user_id = ? AND is_available = false AND ended_at IS NULL", userID).
			Order("started_at DESC").First(&currentLog).Error; err == nil {
			breakStartedAt = &currentLog.StartedAt
		}
	}

	return r.SendEnvelope(map[string]any{
		"message":            "Availability updated successfully",
		"is_available":       user.IsAvailable,
		"status":             status,
		"break_started_at":   breakStartedAt,
		"transfers_to_queue": transfersReturned,
	})
}
