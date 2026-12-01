package crmevents

import (
	"gorm.io/gorm"

	"github.com/shridarpatil/whatomate/internal/models"
)

// SubjectCampaign is the subject type of campaign events.
const SubjectCampaign = "campaign"

// CampaignProgress is the realtime event announcing a campaign's current
// status and counts (DUP-13). It replaced a separate Redis pub/sub channel,
// so campaign pages update through the same relay as everything else.
func CampaignProgress(c *models.BulkMessageCampaign) Event {
	return New(c.OrganizationID, "campaign.progress", SystemActor(), map[string]any{
		"campaign_id":     c.ID.String(),
		"status":          string(c.Status),
		"sent_count":      c.SentCount,
		"delivered_count": c.DeliveredCount,
		"read_count":      c.ReadCount,
		"failed_count":    c.FailedCount,
	}).About(SubjectCampaign, c.ID)
}

// PublishCampaignProgress reads the campaign's current counts through tx and
// publishes them. A missing campaign publishes nothing.
func PublishCampaignProgress(tx *gorm.DB, campaignID any) error {
	var c models.BulkMessageCampaign
	res := tx.Where("id = ?", campaignID).Limit(1).Find(&c)
	if res.Error != nil || res.RowsAffected == 0 {
		return res.Error
	}
	return PublishTx(tx, CampaignProgress(&c))
}
