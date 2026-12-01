// Package membership answers "does this user or team belong to this
// organization?" for every path that assigns work (review SEC-16).
//
// Assign paths used to check users.organization_id — the user's home org —
// rather than user_organizations, so a member whose home was elsewhere could
// not be assigned while a removed home-org user still could. Bulk assign and
// team ids were not checked at all, so work could be handed to a foreign user
// or team and vanish from every queue. Every assign path now calls Validate.
package membership

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

var (
	// ErrForeignUser: the user is not an active member of the organization.
	ErrForeignUser = errors.New("the assignee is not an active member of this organization")
	// ErrForeignTeam: the team does not belong to the organization.
	ErrForeignTeam = errors.New("the team does not belong to this organization")
)

// IsForeign reports whether err is one of this package's refusals, which are
// the caller's mistake (400) rather than a server failure.
func IsForeign(err error) bool {
	return errors.Is(err, ErrForeignUser) || errors.Is(err, ErrForeignTeam)
}

// ValidateUser checks that userID is an active member of orgID.
func ValidateUser(ctx context.Context, db *gorm.DB, orgID, userID uuid.UUID) error {
	var n int64
	err := db.WithContext(ctx).Model(&models.UserOrganization{}).
		Joins("JOIN users ON users.id = user_organizations.user_id AND users.deleted_at IS NULL").
		Where("user_organizations.organization_id = ? AND user_organizations.user_id = ?", orgID, userID).
		Where("users.is_active = ?", true).
		Count(&n).Error
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrForeignUser
	}
	return nil
}

// ValidateTeam checks that teamID belongs to orgID.
func ValidateTeam(ctx context.Context, db *gorm.DB, orgID, teamID uuid.UUID) error {
	var n int64
	if err := db.WithContext(ctx).Model(&models.Team{}).
		Where("id = ? AND organization_id = ?", teamID, orgID).
		Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return ErrForeignTeam
	}
	return nil
}

// Validate checks an optional assignee and an optional team. Nil means
// "nobody" / "keep", which is always allowed.
func Validate(ctx context.Context, db *gorm.DB, orgID uuid.UUID, userID, teamID *uuid.UUID) error {
	if userID != nil && *userID != uuid.Nil {
		if err := ValidateUser(ctx, db, orgID, *userID); err != nil {
			return err
		}
	}
	if teamID != nil && *teamID != uuid.Nil {
		if err := ValidateTeam(ctx, db, orgID, *teamID); err != nil {
			return err
		}
	}
	return nil
}
