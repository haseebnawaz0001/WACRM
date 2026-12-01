package contactquery

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// MatchesContact reports whether one contact satisfies a filter, asked on
// behalf of an automated actor: an automation's condition step, a chatbot
// flow's crm_condition node, or an IVR's CRM condition.
//
// All three used to wire this up separately (review DUP-17). They have to agree
// about what "VIP customers in London" means, and three copies of the viewer
// and the "AND contacts.id = ?" narrowing would eventually disagree.
//
// The viewer can see every contact: a rule or a flow is not a person, and the
// branch it takes must not depend on who happened to save it. db must already
// be pointed at the contacts table (Model(&models.Contact{})); this package
// cannot import models.
func MatchesContact(ctx context.Context, db *gorm.DB, registry *Registry,
	orgID, contactID uuid.UUID, loc *time.Location, filter Filter) (bool, error) {

	// An empty filter matches any contact of the organization, as Apply does;
	// callers that want "no condition means no match" check that themselves.
	if contactID == uuid.Nil {
		return false, nil
	}

	viewer := Viewer{
		OrgID:             orgID,
		CanSeeAllContacts: true,
		Location:          loc,
	}

	query, err := Apply(db.WithContext(ctx), registry, viewer, filter)
	if err != nil {
		return false, err
	}

	var count int64
	if err := query.Where("contacts.id = ?", contactID).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}
