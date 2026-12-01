package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/notify"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AutoDisableAfter is how many consecutive failed runs turn a rule off.
//
// A rule that has failed ten times in a row is broken, and leaving it running
// only buries the evidence under more failures.
const AutoDisableAfter = 10

// ActionResult is one action's outcome, stored on the run.
type ActionResult struct {
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	Status string         `json:"status"` // succeeded | failed | skipped | waiting
	Error  string         `json:"error,omitempty"`
	Output map[string]any `json:"output,omitempty"`
	// Attempts is how many times the action ran, when it was retried.
	Attempts int `json:"attempts,omitempty"`
}

// Engine runs rules against events.
type Engine struct {
	Rules *Service
	Deps  crmactions.Deps

	// Redis backs the per-rule hourly rate limit. Without it the limit is not
	// enforced, which is stated rather than silently ignored.
	Redis *redis.Client

	Log Logger

	// Location resolves an organization's timezone for date-sensitive actions.
	Location func(orgID uuid.UUID) *time.Location

	// RetryDelays overrides DefaultRetryDelays. An empty, non-nil slice
	// turns retries off.
	RetryDelays []time.Duration
}

func (e *Engine) db() *gorm.DB { return e.Deps.DB }

func (e *Engine) log() Logger {
	if e.Log != nil {
		return e.Log
	}
	return slogLogger{slog.Default()}
}

// Handle runs every rule that matches an event.
//
// It returns the runs it recorded, which is what the tests assert on and what
// the caller acknowledges the stream entry against.
func (e *Engine) Handle(ctx context.Context, event crmevents.Event) ([]*models.AutomationRun, error) {
	rules, err := e.Rules.Enabled(ctx, event.OrgID, event.Type)
	if err != nil {
		return nil, err
	}

	out := make([]*models.AutomationRun, 0, len(rules))
	var failed []error
	for i := range rules {
		run, err := e.runRule(ctx, &rules[i], event, false)
		if err != nil {
			// One broken rule must not stop the others: they are independent
			// promises to different people. But the failure is returned once
			// every rule has had its turn, so the consumer leaves the event
			// pending and it is delivered again (COR-09). Rules that already
			// ran are protected by their claim and do not run twice.
			e.log().Error("Automation rule failed", "error", err,
				"rule_id", rules[i].ID, "event_type", event.Type)
			failed = append(failed, fmt.Errorf("rule %s: %w", rules[i].ID, err))
			continue
		}
		if run != nil {
			out = append(out, run)
		}
	}
	if len(failed) > 0 {
		return out, errors.Join(failed...)
	}
	return out, nil
}

// RunRunning marks a run that has been claimed and is executing. A run left
// in it past StaleRunAfter was abandoned by a process that died mid-run, and
// the next delivery of its event takes it over (COR-09).
const RunRunning = "running"

// StaleRunAfter is how long a claimed run may stay running before it counts
// as abandoned. It is well past the longest a run can legitimately take
// (MaxStepsPerRule webhook calls at their maximum timeout), so a slow run is
// never taken over while it is still going.
const StaleRunAfter = 15 * time.Minute

// ErrRunInProgress means another delivery of the same event is running the
// rule right now. The event is left pending: either that run finishes and the
// next delivery finds it done, or it was abandoned and the next delivery after
// StaleRunAfter takes it over.
var ErrRunInProgress = errors.New("automation: this event is already being run by this rule")

// DryRun evaluates a rule against an event without changing anything.
func (e *Engine) DryRun(ctx context.Context, rule *models.AutomationRule, event crmevents.Event) (*models.AutomationRun, error) {
	return e.runRule(ctx, rule, event, true)
}

func (e *Engine) runRule(ctx context.Context, rule *models.AutomationRule, event crmevents.Event, dryRun bool) (*models.AutomationRun, error) {
	started := time.Now().UTC()

	run := &models.AutomationRun{
		ID:             uuid.New(),
		OrganizationID: rule.OrganizationID,
		RuleID:         rule.ID,
		EventID:        event.ID,
		EventType:      event.Type,
		ContactID:      event.ContactID,
		Depth:          event.Origin.Depth,
		DryRun:         dryRun,
		StartedAt:      started,
		ActionResults:  models.JSONB{},
	}

	reason, err := e.skipReason(ctx, rule, event, dryRun)
	if err != nil {
		// A condition that could not be evaluated is not "did not match":
		// the event goes back for another try (COR-09).
		return nil, err
	}
	if reason != "" {
		if reason == models.SkipTriggerNotMet && !dryRun {
			// Not recorded: every rule on an org is asked about every event of
			// its type, so logging the ones whose settings did not match would
			// bury the runs that mean something.
			return nil, nil
		}
		run.Status = models.AutomationSkipped
		run.SkipReason = reason
		return e.finish(ctx, rule, run)
	}

	if dryRun {
		results, _ := e.execute(ctx, rule, event, true)
		run.Status = statusFor(results)
		run.ActionResults = models.JSONB{"list": toAnySlice(results)}
		return e.finish(ctx, rule, run)
	}

	// Claim the run before doing anything. The unique (rule_id, event_id)
	// index is what makes a redelivered stream entry a no-op rather than a
	// second message to the customer.
	run.Status = RunRunning
	claimed, abandonedAt, err := e.claimRun(ctx, run)
	if err != nil || !claimed {
		return nil, err
	}

	// Only a run that is really going ahead is counted against the hourly
	// cap, and it is counted after the claim, so re-evaluating subjects that
	// already ran cannot use the cap up (COR-07).
	policy := RulePolicy(rule)
	counted := false
	if e.Redis != nil && policy.MaxRunsPerHour > 0 {
		limited, ok := e.rateLimited(ctx, rule, policy)
		counted = ok
		if limited {
			e.uncount(ctx, rule, counted)
			return e.rateLimitedSkip(ctx, rule, run, event)
		}
	}

	// Once-per-contact and cooldown are claimed in one statement, so two
	// deliveries for the same contact cannot both pass the check (COR-08).
	// A run taken over from a process that died may already hold its
	// contact's policy slot; claiming it again would skip the run as
	// "already done" when nothing was done.
	if event.ContactID != nil && !e.heldPolicy(ctx, rule, *event.ContactID, subjectKey(event), abandonedAt) {
		reason, err := e.claimPolicy(ctx, rule, policy, *event.ContactID, subjectKey(event), started)
		if err != nil {
			e.uncount(ctx, rule, counted)
			e.release(ctx, run)
			return nil, err
		}
		if reason != "" {
			e.uncount(ctx, rule, counted)
			run.Status = models.AutomationSkipped
			run.SkipReason = reason
			return e.finish(ctx, rule, run)
		}
	}

	results, paused := e.execute(ctx, rule, event, false)
	run.Status = statusFor(results)
	if paused != nil {
		run.Status = models.AutomationWaiting
	}
	run.ActionResults = models.JSONB{"list": toAnySlice(results)}

	out, err := e.finish(ctx, rule, run)
	if err != nil || paused == nil {
		return out, err
	}
	if err := e.park(ctx, e.db(), rule, run, event, paused); err != nil {
		return nil, err
	}
	return out, nil
}

// skipReason decides whether the rule should not act, and says why. The run
// policies and the rate limit are not here: they are claimed after the run
// itself, so judging them cannot use up a slot (COR-07, COR-08).
func (e *Engine) skipReason(ctx context.Context, rule *models.AutomationRule, event crmevents.Event, dryRun bool) (string, error) {
	// A dry run asks "suppose this happened to this contact — what then?".
	// The event is a stand-in with none of the details a real one carries
	// (which tag, which stage), so judging it against the trigger's settings
	// would answer every test with "it would not have started".
	if !dryRun && !MatchTrigger(rule, event) {
		return models.SkipTriggerNotMet, nil
	}

	// Loop protection. A rule must never react to its own output, and a chain
	// of rules reacting to each other has to stop somewhere.
	if event.Origin.RuleID != nil && *event.Origin.RuleID == rule.ID {
		return models.SkipSelfTrigger, nil
	}
	if event.Origin.Depth >= MaxDepth {
		return models.SkipLoopDepth, nil
	}

	if event.ContactID != nil {
		matched, err := e.conditionsMatch(ctx, e.db(), rule, *event.ContactID)
		if err != nil {
			e.log().Error("Automation conditions failed to evaluate", "error", err, "rule_id", rule.ID)
			return "", fmt.Errorf("automation: evaluating the rule's conditions: %w", err)
		}
		if !matched {
			return models.SkipConditionsNotMet, nil
		}
	}
	return "", nil
}

// conditionsMatch asks whether this contact satisfies the rule's own filter,
// the "only if" that gates the whole rule.
func (e *Engine) conditionsMatch(ctx context.Context, db *gorm.DB, rule *models.AutomationRule, contactID uuid.UUID) (bool, error) {
	filter, ok := RuleFilter(rule)
	if !ok {
		return true, nil
	}
	return e.filterMatches(ctx, db, rule.OrganizationID, filter, contactID)
}

// claimPolicy enforces once-per-contact and cooldown, and records that the
// rule is acting on this contact, in one statement (COR-08).
//
// Reading the state and writing it after the actions ran let two deliveries
// for the same contact both pass the check, and a "once per contact" welcome
// went out twice. The upsert only touches an existing row when the policy
// allows another run, and returns a row only when it inserted or updated one,
// so exactly one of two concurrent runs gets it.
//
// It returns the skip reason when the policy refuses.
func (e *Engine) claimPolicy(ctx context.Context, rule *models.AutomationRule, policy RunPolicy, contactID uuid.UUID, subject string, now time.Time) (string, error) {
	allow := "TRUE"
	args := []any{rule.ID, contactID, subject, now}
	switch {
	case policy.OncePerContact:
		allow = "FALSE"
	case policy.CooldownMinutes > 0:
		allow = "automation_contact_state.last_run_at < ?"
		args = append(args, now.Add(-time.Duration(policy.CooldownMinutes)*time.Minute))
	}

	var claimed []uuid.UUID
	err := e.db().WithContext(ctx).Raw(`
		INSERT INTO automation_contact_state (rule_id, contact_id, subject_key, last_run_at, run_count)
		VALUES (?, ?, ?, ?, 1)
		ON CONFLICT (rule_id, contact_id, subject_key) DO UPDATE
			SET last_run_at = EXCLUDED.last_run_at,
			    run_count   = automation_contact_state.run_count + 1
			WHERE `+allow+`
		RETURNING rule_id`, args...).Scan(&claimed).Error
	if err != nil {
		return "", err
	}
	if len(claimed) > 0 {
		return "", nil
	}
	if policy.OncePerContact {
		return models.SkipOncePerContact, nil
	}
	return models.SkipCooldown, nil
}

// rateLimited enforces the per-rule hourly cap with a Redis counter. It
// reports whether the cap is exceeded, and whether this run was counted.
//
// The counter is per clock hour rather than a sliding window: an exact window
// costs a sorted set per rule, and "no more than N in an hour" is the promise
// the setting makes.
func (e *Engine) rateLimited(ctx context.Context, rule *models.AutomationRule, policy RunPolicy) (limited, counted bool) {
	if e.Redis == nil || policy.MaxRunsPerHour <= 0 {
		return false, false
	}

	key := rateKey(rule)
	count, err := e.Redis.Incr(ctx, key).Result()
	if err != nil {
		// A Redis outage must not stop automations; the other limits still
		// apply and the failure is visible in the logs.
		e.log().Warn("Automation rate limit unavailable", "error", err, "rule_id", rule.ID)
		return false, false
	}
	if count == 1 {
		e.Redis.Expire(ctx, key, 2*time.Hour)
	}
	return count > int64(policy.MaxRunsPerHour), true
}

// uncount takes back a count for a run that did not go ahead, so the cap
// counts real runs only.
func (e *Engine) uncount(ctx context.Context, rule *models.AutomationRule, counted bool) {
	if !counted || e.Redis == nil {
		return
	}
	if err := e.Redis.Decr(ctx, rateKey(rule)).Err(); err != nil {
		e.log().Warn("Automation rate limit could not be corrected", "error", err, "rule_id", rule.ID)
	}
}

func rateKey(rule *models.AutomationRule) string {
	return fmt.Sprintf("wacrm:auto:rate:%s:%d", rule.ID, time.Now().UTC().Unix()/3600)
}

// rateLimitedSkip records a run the hourly cap stopped.
//
// A time trigger's subject keeps its deterministic event id, so a permanent
// row would take its only slot and it would never fire, even after the hour
// resets (COR-07). Its claim is released instead and the next tick tries
// again. A stream event happens once, so its skip is kept for the history.
func (e *Engine) rateLimitedSkip(ctx context.Context, rule *models.AutomationRule, run *models.AutomationRun, event crmevents.Event) (*models.AutomationRun, error) {
	run.Status = models.AutomationSkipped
	run.SkipReason = models.SkipRateLimited
	if subjectKey(event) != "" {
		if err := e.release(ctx, run); err != nil {
			return nil, err
		}
		return run, nil
	}
	return e.finish(ctx, rule, run)
}

// release deletes a claim that did not turn into a run.
func (e *Engine) release(ctx context.Context, run *models.AutomationRun) error {
	return e.db().WithContext(ctx).Where("id = ?", run.ID).Delete(&models.AutomationRun{}).Error
}

// claim inserts the run row, returning false when this event has already been
// handled by this rule.
//
// A run left running past StaleRunAfter was abandoned by a process that died
// between the claim and the finish; it is taken over, so the event's actions
// are not lost (COR-09). A run still running inside that window is another
// delivery working on it right now, and ErrRunInProgress leaves the event
// pending rather than acknowledging work that may yet fail.
func (e *Engine) claim(ctx context.Context, run *models.AutomationRun) (bool, error) {
	claimed, _, err := e.claimRun(ctx, run)
	return claimed, err
}

// claimRun is claim, also returning when an abandoned run it took over had
// started.
func (e *Engine) claimRun(ctx context.Context, run *models.AutomationRun) (bool, *time.Time, error) {
	res := e.db().WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(run)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected > 0 || run.Status != RunRunning {
		return res.RowsAffected > 0, nil, nil
	}

	var existing models.AutomationRun
	if err := e.db().WithContext(ctx).
		Where("rule_id = ? AND event_id = ?", run.RuleID, run.EventID).
		First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil, ErrRunInProgress
		}
		return false, nil, err
	}
	if existing.Status != RunRunning && existing.Status != "" {
		// Finished, skipped or parked: this event has been handled.
		return false, nil, nil
	}
	if time.Since(existing.StartedAt) < StaleRunAfter {
		return false, nil, ErrRunInProgress
	}

	// Take the abandoned run over, guarded on what was read so two
	// deliveries cannot both take it.
	takeover := e.db().WithContext(ctx).Model(&models.AutomationRun{}).
		Where("id = ? AND status = ? AND started_at = ?", existing.ID, existing.Status, existing.StartedAt).
		Updates(map[string]any{"status": RunRunning, "started_at": run.StartedAt})
	if takeover.Error != nil {
		return false, nil, takeover.Error
	}
	if takeover.RowsAffected == 0 {
		return false, nil, ErrRunInProgress
	}
	e.log().Warn("Automation took over an abandoned run", "rule_id", run.RuleID, "run_id", existing.ID)
	run.ID = existing.ID
	abandonedAt := existing.StartedAt
	return true, &abandonedAt, nil
}

// heldPolicy reports whether an abandoned run, now taken over, had already
// claimed its contact's policy slot: claimPolicy stamps the slot with the
// run's start.
func (e *Engine) heldPolicy(ctx context.Context, rule *models.AutomationRule, contactID uuid.UUID, subject string, abandonedAt *time.Time) bool {
	if abandonedAt == nil {
		return false
	}
	var state models.AutomationContactState
	if err := e.db().WithContext(ctx).
		Where("rule_id = ? AND contact_id = ? AND subject_key = ?", rule.ID, contactID, subject).
		First(&state).Error; err != nil {
		return false
	}
	diff := state.LastRunAt.Sub(*abandonedAt)
	return diff > -time.Millisecond && diff < time.Millisecond
}

// execute walks the rule's path for the event's contact. It returns what each
// step did, and where the run is parked when it reached a wait.
//
// A dry run walks the path inside a transaction that is always rolled back
// (COR-16). The steps that only change CRM records really run in it, so a
// later question sees what an earlier step would have done — "tag VIP, then
// if tagged VIP" takes the same branch in the tester as it does live — and
// none of it is kept. Steps that reach outside the database (a message, a
// webhook, a notification, a team handoff) are only rendered, as before.
func (e *Engine) execute(ctx context.Context, rule *models.AutomationRule, event crmevents.Event, dryRun bool) ([]ActionResult, *pause) {
	runner := &stepRunner{
		e: e, ctx: ctx, rule: rule, dryRun: dryRun,
		rc:   e.runContext(ctx, rule, event, dryRun),
		db:   e.db(),
		deps: e.Deps,
	}
	if !dryRun {
		runner.run(RuleActions(rule))
		return runner.results, runner.paused
	}

	err := e.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		runner.db = tx
		// Nothing that can reach a customer or another system is wired into
		// the simulation: a step that slipped past simulatedOnly fails
		// rather than sending.
		runner.deps = crmactions.Deps{DB: tx}
		runner.run(RuleActions(rule))
		return errDryRunRollback
	})
	if err != nil && !errors.Is(err, errDryRunRollback) {
		e.log().Warn("Automation dry run could not be rolled back cleanly", "error", err, "rule_id", rule.ID)
	}
	return runner.results, runner.paused
}

// errDryRunRollback ends a dry run's transaction.
var errDryRunRollback = errors.New("automation: dry run rolled back")

// variables are what a rule's templated text can refer to.
//
// They come from the shared CRM context (plan 10, S6), the same namespace the
// variable picker offers for automations: the contact with its custom fields
// and owner, the live conversation, and the organization. The engine used to
// build its own three-key map, so a message written as "Hi
// {{contact.fields.first_name}}" or "{{contact.owner.name}} will call you"
// went out with the blanks empty although the picker had offered them.
func (e *Engine) variables(ctx context.Context, rule *models.AutomationRule, event crmevents.Event, contactID uuid.UUID) map[string]any {
	extra := map[string]any{
		"rule":  map[string]any{"name": rule.Name},
		"event": map[string]any{"type": event.Type, "data": event.Data},
	}
	vars, err := crmcontext.New(e.db()).Build(ctx, rule.OrganizationID, crmcontext.Opts{
		ContactID:     contactID,
		IncludeFields: true,
		Extra:         extra,
	})
	if err != nil {
		e.log().Warn("Automation variables unavailable", "error", err, "rule_id", rule.ID)
		vars = extra
	}
	// "now" as a person reads it, in the organization's own clock, rather
	// than a machine timestamp in a customer's message.
	vars["now"] = time.Now().In(e.location(rule.OrganizationID)).Format("2006-01-02 15:04")
	return vars
}

// finish records the outcome and keeps the rule's counters honest.
//
// The contact's policy state is not written here: it was claimed before the
// actions ran (claimPolicy), which is what makes once-per-contact hold under
// concurrent deliveries and keeps a waiting run from starting a second journey.
func (e *Engine) finish(ctx context.Context, rule *models.AutomationRule, run *models.AutomationRun) (*models.AutomationRun, error) {
	finished := time.Now().UTC()
	run.FinishedAt = &finished

	if run.DryRun {
		// A dry run is still recorded, marked dry_run, so "I tested it and it
		// said X" is checkable rather than remembered. It is the only thing a
		// test writes.
		if err := e.db().WithContext(ctx).Create(run).Error; err != nil {
			return nil, err
		}
		return run, nil
	}

	if run.Status == models.AutomationSkipped && run.SkipReason != "" {
		// A skip decided after the claim updates the claimed row; one decided
		// before it is inserted. A duplicate means the same event was already
		// judged; leave it alone.
		res := e.db().WithContext(ctx).Model(&models.AutomationRun{}).
			Where("id = ?", run.ID).
			Updates(map[string]any{
				"status":      run.Status,
				"skip_reason": run.SkipReason,
				"finished_at": finished,
			})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 0 {
			if _, err := e.claim(ctx, run); err != nil {
				return nil, err
			}
		}
		return run, nil
	}

	if run.Status == models.AutomationWaiting {
		// Parked, not finished: the counters move when the run completes.
		run.FinishedAt = nil
		if err := e.db().WithContext(ctx).Model(&models.AutomationRun{}).
			Where("id = ?", run.ID).
			Updates(map[string]any{
				"status":         run.Status,
				"action_results": run.ActionResults,
			}).Error; err != nil {
			return nil, err
		}
		return run, nil
	}

	if err := e.db().WithContext(ctx).Model(&models.AutomationRun{}).
		Where("id = ?", run.ID).
		Updates(map[string]any{
			"status":         run.Status,
			"action_results": run.ActionResults,
			"finished_at":    finished,
		}).Error; err != nil {
		return nil, err
	}

	e.updateRuleCounters(ctx, rule, run)
	return run, nil
}

func (e *Engine) updateRuleCounters(ctx context.Context, rule *models.AutomationRule, run *models.AutomationRun) {
	updates := map[string]any{
		"last_run_at": run.StartedAt,
		"run_count":   gorm.Expr("run_count + 1"),
	}

	failed := run.Status == models.AutomationFailed
	if failed {
		updates["error_count"] = gorm.Expr("error_count + 1")
		updates["consecutive_failures"] = gorm.Expr("consecutive_failures + 1")
	} else {
		updates["consecutive_failures"] = 0
	}

	if err := e.db().WithContext(ctx).Model(&models.AutomationRule{}).
		Where("id = ?", rule.ID).Updates(updates).Error; err != nil {
		e.log().Error("Failed to update automation counters", "error", err, "rule_id", rule.ID)
		return
	}

	if failed {
		e.maybeAutoDisable(ctx, rule)
	}
}

// maybeAutoDisable turns off a rule that keeps failing and tells its author.
func (e *Engine) maybeAutoDisable(ctx context.Context, rule *models.AutomationRule) {
	var current models.AutomationRule
	if err := e.db().WithContext(ctx).Where("id = ?", rule.ID).First(&current).Error; err != nil {
		return
	}
	if current.ConsecutiveFailures < AutoDisableAfter || !current.Enabled {
		return
	}

	if err := e.db().WithContext(ctx).Model(&models.AutomationRule{}).
		Where("id = ?", rule.ID).Update("enabled", false).Error; err != nil {
		return
	}
	e.log().Warn("Automation rule auto-disabled after repeated failures",
		"rule_id", rule.ID, "failures", current.ConsecutiveFailures)

	if current.CreatedByID == nil {
		return
	}
	_ = notify.New(e.db()).Send(ctx, notify.Input{
		OrgID:   rule.OrganizationID,
		UserIDs: []uuid.UUID{*current.CreatedByID},
		Type:    models.NotificationAutomation,
		Title:   "Automation disabled",
		Body: fmt.Sprintf("%q failed %d times in a row and has been turned off.",
			current.Name, current.ConsecutiveFailures),
		Entity: notify.Entity{Type: "automation", ID: &rule.ID},
	})
}

func (e *Engine) location(orgID uuid.UUID) *time.Location {
	if e.Location == nil {
		return time.UTC
	}
	if loc := e.Location(orgID); loc != nil {
		return loc
	}
	return time.UTC
}

// statusFor summarises a run from its actions.
func statusFor(results []ActionResult) string {
	if len(results) == 0 {
		return models.AutomationSucceeded
	}

	succeeded, failed := 0, 0
	for _, result := range results {
		switch result.Status {
		case "succeeded":
			succeeded++
		case "failed":
			failed++
		}
	}
	switch {
	case failed == 0:
		return models.AutomationSucceeded
	case succeeded == 0:
		return models.AutomationFailed
	default:
		// Partially failed is its own status because "it sent the message but
		// did not create the task" is a different problem from either.
		return models.AutomationPartiallyFailed
	}
}

// subjectKey separates repeats that are about different things. Time triggers
// set it from the event so a rule re-arms per waiting period.
func subjectKey(event crmevents.Event) string {
	if event.Data == nil {
		return ""
	}
	key, _ := event.Data["subject_key"].(string)
	return key
}

func toAnySlice(results []ActionResult) []any {
	raw, err := json.Marshal(results)
	if err != nil {
		return nil
	}
	var out []any
	_ = json.Unmarshal(raw, &out)
	return out
}
