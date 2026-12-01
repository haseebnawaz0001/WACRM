package models

import (
	"time"

	"github.com/google/uuid"
)

// OrganizationInvite lets someone create an account in (or join) one
// organization (SEC-07).
//
// Joining used to need nothing but the organization's UUID, which never
// changes and could not be taken back. An invite expires, can be revoked, can
// be limited to one email address and to a number of uses, and only its hash
// is stored, so a database read does not hand out working links.
type OrganizationInvite struct {
	BaseModel
	OrganizationID uuid.UUID `gorm:"type:uuid;not null;index" json:"organization_id"`
	// TokenHash is the hex SHA-256 of the token in the link.
	TokenHash string `gorm:"size:64;not null;uniqueIndex" json:"-"`
	// RoleID is the role the new member gets. Nil means the org's default role
	// at the time the invite is used.
	RoleID *uuid.UUID `gorm:"type:uuid" json:"role_id,omitempty"`
	// Email, when set, is the only address that can use the invite.
	Email       string     `gorm:"size:255" json:"email,omitempty"`
	ExpiresAt   time.Time  `gorm:"not null" json:"expires_at"`
	MaxUses     int        `gorm:"not null;default:1" json:"max_uses"`
	UseCount    int        `gorm:"not null;default:0" json:"use_count"`
	Revoked     bool       `gorm:"not null;default:false" json:"revoked"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedByID uuid.UUID  `gorm:"type:uuid" json:"created_by_id"`

	Organization *Organization `gorm:"foreignKey:OrganizationID" json:"-"`
	Role         *CustomRole   `gorm:"foreignKey:RoleID" json:"role,omitempty"`
}

func (OrganizationInvite) TableName() string {
	return "organization_invites"
}
