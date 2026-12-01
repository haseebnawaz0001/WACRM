package automation_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/automation"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- COR-08: run policies are claimed atomically ---

// Two deliveries for the same contact at the same moment — two replicas, a
// reclaim beside a normal read — used to both pass the once-per-contact check,
// because the state was written only after the actions ran.
func TestPolicy_OncePerContactHoldsUnderConcurrentDeliveries(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	rule := tagRule(t, svc, org.ID, automation.Input{
		RunPolicy: &automation.RunPolicy{OncePerContact: true},
	})

	const deliveries = 8
	var wg sync.WaitGroup
	errs := make([]error, deliveries)
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = engine.Handle(ctx(), tagEvent(org.ID, contact.ID, fmt.Sprintf("T%d", i)))
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	var succeeded, skipped int64
	require.NoError(t, db.Model(&models.AutomationRun{}).
		Where("rule_id = ? AND status = ?", rule.ID, models.AutomationSucceeded).Count(&succeeded).Error)
	require.NoError(t, db.Model(&models.AutomationRun{}).
		Where("rule_id = ? AND skip_reason = ?", rule.ID, models.SkipOncePerContact).Count(&skipped).Error)
	assert.Equal(t, int64(1), succeeded, "once per contact means once")
	assert.Equal(t, int64(deliveries-1), skipped)
}

// --- COR-09: failures are not swallowed, abandoned runs are taken over ---

// A run claimed by a process that then died is not lost: the next delivery
// after StaleRunAfter carries it out.
func TestHandle_AnAbandonedRunIsTakenOver(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	rule := tagRule(t, svc, org.ID, automation.Input{})
	event := tagEvent(org.ID, contact.ID, "VIP")

	require.NoError(t, db.Create(&models.AutomationRun{
		ID: uuid.New(), OrganizationID: org.ID, RuleID: rule.ID, EventID: event.ID,
		EventType: event.Type, ContactID: &contact.ID, Status: automation.RunRunning,
		StartedAt: time.Now().UTC().Add(-automation.StaleRunAfter - time.Minute), ActionResults: models.JSONB{},
	}).Error)

	runs, err := engine.Handle(ctx(), event)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, models.AutomationSucceeded, runs[0].Status)
	assert.Contains(t, contactTags(t, db, contact.ID), "Followed up")

	var count int64
	require.NoError(t, db.Model(&models.AutomationRun{}).Where("rule_id = ?", rule.ID).Count(&count).Error)
	assert.Equal(t, int64(1), count, "the abandoned run is taken over, not duplicated")
}

// A once-per-contact run that died after claiming its contact's slot is still
// carried out when taken over, rather than skipped as "already done".
func TestHandle_ATakenOverRunKeepsItsPolicySlot(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	rule := tagRule(t, svc, org.ID, automation.Input{
		RunPolicy: &automation.RunPolicy{OncePerContact: true},
	})
	event := tagEvent(org.ID, contact.ID, "VIP")
	startedAt := time.Now().UTC().Add(-automation.StaleRunAfter - time.Minute)

	require.NoError(t, db.Create(&models.AutomationRun{
		ID: uuid.New(), OrganizationID: org.ID, RuleID: rule.ID, EventID: event.ID,
		EventType: event.Type, ContactID: &contact.ID, Status: automation.RunRunning,
		StartedAt: startedAt, ActionResults: models.JSONB{},
	}).Error)
	require.NoError(t, db.Create(&models.AutomationContactState{
		RuleID: rule.ID, ContactID: contact.ID, LastRunAt: startedAt, RunCount: 1,
	}).Error)

	runs, err := engine.Handle(ctx(), event)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, models.AutomationSucceeded, runs[0].Status)
	assert.Contains(t, contactTags(t, db, contact.ID), "Followed up")

	// A different event for the same contact is still held to once.
	runs, err = engine.Handle(ctx(), tagEvent(org.ID, contact.ID, "Gold"))
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, models.SkipOncePerContact, runs[0].SkipReason)
}

// A run that is still going is not acknowledged as done: the event stays
// pending until it finishes or is abandoned.
func TestHandle_ARunStillInProgressLeavesTheEventPending(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	rule := tagRule(t, svc, org.ID, automation.Input{})
	event := tagEvent(org.ID, contact.ID, "VIP")

	require.NoError(t, db.Create(&models.AutomationRun{
		ID: uuid.New(), OrganizationID: org.ID, RuleID: rule.ID, EventID: event.ID,
		EventType: event.Type, ContactID: &contact.ID, Status: automation.RunRunning,
		StartedAt: time.Now().UTC(), ActionResults: models.JSONB{},
	}).Error)

	_, err := engine.Handle(ctx(), event)
	require.Error(t, err)
	assert.True(t, errors.Is(err, automation.ErrRunInProgress))
	assert.NotContains(t, contactTags(t, db, contact.ID), "Followed up")
}

// --- COR-07: the hourly cap counts real runs, and a capped subject fires later ---

func TestRunTimeTriggers_TheCapIsNotUsedUpBySubjectsAlreadyHandled(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	engine.Redis = testutil.SetupTestRedis(t)

	enabled := true
	rule, err := svc.Create(ctx(), org.ID, automation.Input{
		Name: "Chase", TriggerType: automation.TriggerNoCustomerReply, Enabled: &enabled,
		TriggerConfig: map[string]any{"after": map[string]any{"amount": 1.0, "unit": "days"}},
		RunPolicy:     &automation.RunPolicy{MaxRunsPerHour: 1},
		Actions:       []automation.ActionSpec{tagStep("a1", "Chased")},
	})
	require.NoError(t, err)

	waitingConversation(t, db, org.ID, contact.ID, time.Now().UTC().Add(-72*time.Hour))
	fired, err := engine.RunTimeTriggers(ctx())
	require.NoError(t, err)
	require.Equal(t, 1, fired)

	// The first subject is still quiet, so it still matches the query. It
	// must not be re-evaluated against the cap every tick.
	for i := 0; i < 3; i++ {
		fired, err = engine.RunTimeTriggers(ctx())
		require.NoError(t, err)
		assert.Zero(t, fired)
	}

	// A second subject arrives while the cap is spent: it is held back, not
	// written off.
	other := testutil.CreateTestContact(t, db, org.ID)
	waitingConversation(t, db, org.ID, other.ID, time.Now().UTC().Add(-72*time.Hour))
	fired, err = engine.RunTimeTriggers(ctx())
	require.NoError(t, err)
	assert.Zero(t, fired, "the hourly cap is spent")

	var parked int64
	require.NoError(t, db.Model(&models.AutomationRun{}).
		Where("rule_id = ? AND contact_id = ?", rule.ID, other.ID).Count(&parked).Error)
	assert.Zero(t, parked, "a capped subject keeps its slot")

	// The hour turns over.
	require.NoError(t, engine.Redis.FlushDB(ctx()).Err())
	fired, err = engine.RunTimeTriggers(ctx())
	require.NoError(t, err)
	assert.Equal(t, 1, fired, "the held-back subject fires once the cap allows")
	assert.Contains(t, contactTags(t, db, other.ID), "Chased")
}

// --- COR-10: a resume that dies part way is taken again ---

func TestResumeWaits_AnAbandonedResumeIsTakenAgain(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	enabled := true
	rule, err := svc.Create(ctx(), org.ID, automation.Input{
		Name: "Later", TriggerType: "contact.tag_added", Enabled: &enabled,
		Actions: []automation.ActionSpec{waitStep("w1", 1, "days"), tagStep("later", "Followed up")},
	})
	require.NoError(t, err)

	runs, err := engine.Handle(ctx(), tagEvent(org.ID, contact.ID, "Lead"))
	require.NoError(t, err)
	require.Len(t, runs, 1)

	// A replica claimed the wait and died before recording anything.
	makeDue(t, db, rule.ID)
	require.NoError(t, db.Model(&models.AutomationWait{}).Where("rule_id = ?", rule.ID).
		Updates(map[string]any{"status": automation.WaitResuming, "updated_at": time.Now().UTC()}).Error)

	resumed, err := engine.ResumeWaits(ctx())
	require.NoError(t, err)
	assert.Zero(t, resumed, "a resume still inside its lease belongs to whoever claimed it")

	require.NoError(t, db.Model(&models.AutomationWait{}).Where("rule_id = ?", rule.ID).
		Update("updated_at", time.Now().UTC().Add(-automation.ResumeLease-time.Minute)).Error)
	resumed, err = engine.ResumeWaits(ctx())
	require.NoError(t, err)
	assert.Equal(t, 1, resumed)
	assert.Contains(t, contactTags(t, db, contact.ID), "Followed up")

	var wait models.AutomationWait
	require.NoError(t, db.Where("rule_id = ?", rule.ID).First(&wait).Error)
	assert.Equal(t, models.WaitResumed, wait.Status)
	var run models.AutomationRun
	require.NoError(t, db.First(&run, runs[0].ID).Error)
	assert.Equal(t, models.AutomationSucceeded, run.Status)
}

// --- COR-16: the tester answers what a real run would ---

// "Tag VIP, then if tagged VIP" took the else branch in the tester and the
// then branch live, because the question read the real database.
func TestDryRun_LaterQuestionsSeeWhatEarlierStepsWouldHaveDone(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	rule, err := svc.Create(ctx(), org.ID, automation.Input{
		Name: "Tag then ask", TriggerType: "contact.tag_added",
		Actions: []automation.ActionSpec{
			tagStep("t1", "VIP"),
			{
				ID: "q1", Type: automation.StepCondition, Config: hasTag("VIP"),
				Then: []automation.ActionSpec{tagStep("yes", "Priority")},
				Else: []automation.ActionSpec{tagStep("no", "Standard")},
			},
		},
	})
	require.NoError(t, err)

	run, err := engine.DryRun(ctx(), rule, tagEvent(org.ID, contact.ID, "Lead"))
	require.NoError(t, err)
	assert.True(t, run.DryRun)

	list := run.ActionResults["list"].([]any)
	var branch string
	for _, item := range list {
		result := item.(map[string]any)
		if result["id"] == "q1" {
			branch = result["output"].(map[string]any)["branch"].(string)
		}
	}
	assert.Equal(t, "then", branch, "the question sees the tag the step before would have added")

	assert.Empty(t, contactTags(t, db, contact.ID), "a dry run keeps nothing")
	var outbox int64
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ? AND type = ?", org.ID, "contact.tag_added").Count(&outbox).Error)
	assert.Zero(t, outbox, "nor publishes anything")
}
