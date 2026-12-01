package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/middleware"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

// sessionStatusCacheTTL bounds how long a cached "this user may use this org"
// answer can outlive a change that forgot to invalidate it. Every path in this
// package that changes is_active, is_super_admin or a membership invalidates
// the key directly; the TTL is the backstop for writes made elsewhere (the
// CLI, SSO provisioning, a manual SQL fix).
const sessionStatusCacheTTL = 2 * time.Minute

// sessionStatusCacheKey sits under the user's permission-cache prefix, so
// InvalidateUserPermissionsCache clears it with everything else.
func sessionStatusCacheKey(userID, orgID uuid.UUID) string {
	return fmt.Sprintf("%s%s:session:%s", userPermissionsCachePrefix, userID, orgID)
}

// membershipRole reports whether a user belongs to an org and the role they
// hold there.
//
// The membership row is the source of truth. The one exception is a user's
// home org with no membership row at all, which is how accounts created before
// user_organizations existed look; there users.role_id still applies. A
// soft-deleted row means the user was removed, and then the home-org fallback
// must not bring their old role back (SEC-08).
func (a *App) membershipRole(db *gorm.DB, user *models.User, orgID uuid.UUID) (roleID *uuid.UUID, member bool, err error) {
	var uo models.UserOrganization
	err = db.Unscoped().Where("user_id = ? AND organization_id = ?", user.ID, orgID).First(&uo).Error
	switch {
	case err == nil:
		if uo.DeletedAt.Valid {
			return nil, false, nil
		}
		return uo.RoleID, true, nil
	case errors.Is(err, gorm.ErrRecordNotFound):
		if orgID == user.OrganizationID {
			return user.RoleID, true, nil
		}
		return nil, false, nil
	default:
		return nil, false, err
	}
}

// CheckSession is the auth middleware's SessionChecker. It answers, from the
// database rather than from the token, whether the user may still act in the
// org the request is for: the account exists and is active, and the user is a
// super admin or a member of that org (SEC-04, SEC-08, SEC-13).
func (a *App) CheckSession(userID, orgID uuid.UUID) (middleware.SessionStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	key := sessionStatusCacheKey(userID, orgID)

	if a.Redis != nil {
		if cached, err := a.Redis.Get(ctx, key).Result(); err == nil && cached != "" {
			var st middleware.SessionStatus
			if json.Unmarshal([]byte(cached), &st) == nil {
				return st, nil
			}
		}
	}

	st, err := a.loadSessionStatus(userID, orgID)
	if err != nil {
		return middleware.SessionStatus{}, err
	}
	if a.Redis != nil {
		if data, err := json.Marshal(st); err == nil {
			a.Redis.Set(ctx, key, data, sessionStatusCacheTTL)
		}
	}
	return st, nil
}

func (a *App) loadSessionStatus(userID, orgID uuid.UUID) (middleware.SessionStatus, error) {
	var user models.User
	if err := a.DB.Where("id = ?", userID).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return middleware.SessionStatus{Allowed: false}, nil
		}
		return middleware.SessionStatus{}, err
	}
	if !user.IsActive {
		return middleware.SessionStatus{Allowed: false}, nil
	}
	if user.IsSuperAdmin {
		return middleware.SessionStatus{Allowed: true, IsSuperAdmin: true}, nil
	}
	_, member, err := a.membershipRole(a.DB, &user, orgID)
	if err != nil {
		return middleware.SessionStatus{}, err
	}
	return middleware.SessionStatus{Allowed: member}, nil
}

// resolveSessionOrg picks the org a new session should start in and sets
// user.OrganizationID and user.RoleID to match. It prefers want, then the
// user's home org, then any other org they still belong to. It returns false
// when the user belongs to no org at all, so the caller refuses the session
// rather than issuing tokens every request would then reject.
func (a *App) resolveSessionOrg(user *models.User, want uuid.UUID) (bool, error) {
	if user.IsSuperAdmin {
		if want != uuid.Nil && want != user.OrganizationID {
			var count int64
			if err := a.DB.Model(&models.Organization{}).Where("id = ?", want).Count(&count).Error; err != nil {
				return false, err
			}
			if count > 0 {
				roleID, _, err := a.membershipRole(a.DB, user, want)
				if err != nil {
					return false, err
				}
				user.OrganizationID = want
				user.RoleID = roleID
			}
		}
		return true, nil
	}

	tried := map[uuid.UUID]bool{}
	for _, orgID := range []uuid.UUID{want, user.OrganizationID} {
		if orgID == uuid.Nil || tried[orgID] {
			continue
		}
		tried[orgID] = true
		roleID, member, err := a.membershipRole(a.DB, user, orgID)
		if err != nil {
			return false, err
		}
		if member {
			user.OrganizationID = orgID
			user.RoleID = roleID
			return true, nil
		}
	}

	var other models.UserOrganization
	err := a.DB.Where("user_id = ?", user.ID).Order("is_default DESC, created_at ASC").First(&other).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	user.OrganizationID = other.OrganizationID
	user.RoleID = other.RoleID
	return true, nil
}

// refreshUserSetKey indexes a user's live refresh-token JTIs so they can all be
// revoked at once.
func refreshUserSetKey(userID uuid.UUID) string {
	return fmt.Sprintf("refresh:user:%s", userID)
}

// revokeUserSessions deletes every refresh token issued to a user. Their
// access token stops working at the next request through the session check,
// and with no refresh token left they have to sign in again (SEC-04).
func (a *App) revokeUserSessions(userID uuid.UUID) {
	// A socket opened before the revocation would otherwise stay open and
	// keep receiving broadcasts; close it now.
	if a.WSHub != nil {
		a.WSHub.DisconnectUser(nil, userID)
	}
	if a.Redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	setKey := refreshUserSetKey(userID)
	jtis, err := a.Redis.SMembers(ctx, setKey).Result()
	if err != nil {
		a.Log.Error("Failed to list refresh tokens for revocation", "error", err, "user_id", userID)
		return
	}
	keys := make([]string, 0, len(jtis)+1)
	for _, jti := range jtis {
		keys = append(keys, refreshTokenKey(jti))
	}
	keys = append(keys, setKey)
	if err := a.Redis.Del(ctx, keys...).Err(); err != nil {
		a.Log.Error("Failed to revoke refresh tokens", "error", err, "user_id", userID)
	}
}
