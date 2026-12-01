package models

import (
	"time"

	"github.com/google/uuid"
)

// User token purposes.
const (
	UserTokenPasswordReset = "password_reset"
	UserTokenEmailChange   = "email_change"
)

// UserToken is a one-time link an admin creates for another user (SEC-10):
// a password reset, or a confirmation of a new email address. Only the
// SHA-256 of the token is stored; the token itself is shown or emailed once.
type UserToken struct {
	BaseModel
	UserID         uuid.UUID `gorm:"type:uuid;not null;index" json:"user_id"`
	OrganizationID uuid.UUID `gorm:"type:uuid;not null;index" json:"organization_id"`
	Purpose        string    `gorm:"size:20;not null" json:"purpose"`
	TokenHash      string    `gorm:"size:64;not null;uniqueIndex" json:"-"`
	// NewEmail is the address an email-change token moves the user to.
	NewEmail    string     `gorm:"size:255" json:"new_email,omitempty"`
	ExpiresAt   time.Time  `gorm:"not null" json:"expires_at"`
	UsedAt      *time.Time `json:"used_at,omitempty"`
	CreatedByID *uuid.UUID `gorm:"type:uuid" json:"created_by_id,omitempty"`
}

func (UserToken) TableName() string { return "user_tokens" }
