package handlers

import (
	"errors"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Privilege guards (SEC-10, SEC-12, SEC-30).
//
// The rule they enforce is simple: you can hand out, take away or edit only
// access you hold yourself. A manager with roles:write could otherwise add
// every permission to their own role; one with users:write could make
// themselves admin, or reset the password of someone with more access and
// sign in as them.

// Plain-language refusals shown in the UI.
const (
	msgOwnRole          = "You can't change your own role. Ask another admin to do it."
	msgRoleTooPowerful  = "You can only give out permissions you have yourself."
	msgTargetOutranks   = "This person has access you don't have, so you can't change their role or sign-in details. Ask an admin with that access."
	msgEditOwnRole      = "You can't edit the role you're signed in with. Ask another admin to do it."
	msgEditHigherRole   = "This role has permissions you don't have, so you can't edit it. Ask an admin with that access."
	msgSuperAdminTarget = "Only a super admin can change a super admin's account."
	msgLastAdmin        = "This is the organization's last admin. Make someone else an admin first."
)

// errLastAdmin is returned from inside a transaction when a change would leave
// an organization with no admin.
var errLastAdmin = errors.New("last admin")

// actorPermissions returns the caller's permission set in an org, and whether
// they are a super admin (who passes every check).
func (a *App) actorPermissions(actorID, orgID uuid.UUID) (map[string]bool, bool) {
	perms, err := a.getUserPermissionsCached(actorID, orgID)
	if err != nil {
		return map[string]bool{}, false
	}
	set := make(map[string]bool, len(perms.Permissions))
	for _, p := range perms.Permissions {
		set[p] = true
	}
	return set, perms.IsSuperAdmin
}

// canGrantPermissions reports whether the actor holds every listed permission.
func (a *App) canGrantPermissions(actorID, orgID uuid.UUID, keys []string) bool {
	held, super := a.actorPermissions(actorID, orgID)
	if super {
		return true
	}
	for _, k := range keys {
		if !held[k] {
			return false
		}
	}
	return true
}

// canGrantRole reports whether the actor holds every permission of a role. A
// nil role grants nothing, so it always passes.
func (a *App) canGrantRole(actorID, orgID uuid.UUID, roleID *uuid.UUID) bool {
	if roleID == nil {
		return true
	}
	keys, err := a.GetRolePermissionsCached(*roleID)
	if err != nil {
		return false
	}
	return a.canGrantPermissions(actorID, orgID, keys)
}

// actorRoleID is the role the actor holds in the org, if any.
func (a *App) actorRoleID(actorID, orgID uuid.UUID) uuid.UUID {
	perms, err := a.getUserPermissionsCached(actorID, orgID)
	if err != nil {
		return uuid.Nil
	}
	return perms.RoleID
}

// orgAdminRoleID returns the org's system admin role.
func orgAdminRoleID(db *gorm.DB, orgID uuid.UUID) (uuid.UUID, bool) {
	var role models.CustomRole
	if err := db.Select("id").Where("organization_id = ? AND name = ? AND is_system = ?", orgID, "admin", true).First(&role).Error; err != nil {
		return uuid.Nil, false
	}
	return role.ID, true
}

// guardLastAdmin returns errLastAdmin when userID is one of the org's active
// admins and the only one. Call it inside the transaction that removes the
// admin role, deactivates or deletes the user: it locks the org's admin
// memberships, so two admins removing each other at the same time cannot both
// pass the check (SEC-30).
func guardLastAdmin(tx *gorm.DB, orgID, userID uuid.UUID) error {
	adminRoleID, ok := orgAdminRoleID(tx, orgID)
	if !ok {
		return nil
	}
	var rows []struct {
		UserID uuid.UUID
	}
	if err := tx.Table("user_organizations").
		Select("user_organizations.user_id").
		Joins("JOIN users ON users.id = user_organizations.user_id AND users.deleted_at IS NULL AND users.is_active = ?", true).
		Where("user_organizations.organization_id = ? AND user_organizations.role_id = ? AND user_organizations.deleted_at IS NULL", orgID, adminRoleID).
		Clauses(clause.Locking{Strength: "UPDATE", Table: clause.Table{Name: "user_organizations"}}).
		Find(&rows).Error; err != nil {
		return err
	}
	isAdmin := false
	for _, r := range rows {
		if r.UserID == userID {
			isAdmin = true
			break
		}
	}
	if isAdmin && len(rows) <= 1 {
		return errLastAdmin
	}
	return nil
}

// checkCanManage writes a 403 and returns false when the actor may not change
// the target's role, sign-in details or membership: a super admin can be
// managed only by a super admin (SEC-10), and nobody can manage a person who
// holds permissions they lack (SEC-12). targetRoleID is the target's role in
// this org.
func (a *App) checkCanManage(r *fastglue.Request, actorID, orgID uuid.UUID, target *models.User, targetRoleID *uuid.UUID) bool {
	if _, actorSuper := a.actorPermissions(actorID, orgID); actorSuper {
		return true
	}
	if target.IsSuperAdmin {
		_ = r.SendErrorEnvelope(fasthttp.StatusForbidden, msgSuperAdminTarget, nil, "")
		return false
	}
	if !a.canGrantRole(actorID, orgID, targetRoleID) {
		_ = r.SendErrorEnvelope(fasthttp.StatusForbidden, msgTargetOutranks, nil, "")
		return false
	}
	return true
}

// sendLastAdminOr writes the right envelope for an error from a transaction
// that ran guardLastAdmin.
func (a *App) sendLastAdminOr(r *fastglue.Request, err error, logMsg, userMsg string) error {
	if errors.Is(err, errLastAdmin) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msgLastAdmin, nil, "")
	}
	a.Log.Error(logMsg, "error", err)
	return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, userMsg, nil, "")
}

// isAdminRole reports whether roleID is the org's admin role.
func isAdminRole(db *gorm.DB, orgID uuid.UUID, roleID *uuid.UUID) bool {
	if roleID == nil {
		return false
	}
	adminID, ok := orgAdminRoleID(db, orgID)
	return ok && adminID == *roleID
}
