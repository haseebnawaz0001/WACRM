package automation_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/automation"
	"github.com/shridarpatil/whatomate/internal/contacts"
	"github.com/shridarpatil/whatomate/internal/conversation"
	"github.com/shridarpatil/whatomate/internal/crmactions"
	"github.com/shridarpatil/whatomate/internal/crmevents"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/deals"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// stagesOf returns a pipeline's stages in board order.
func stagesOf(t *testing.T, db *gorm.DB, pipelineID uuid.UUID) []models.PipelineStage {
	t.Helper()
	var stages []models.PipelineStage
	require.NoError(t, db.Where("pipeline_id = ?", pipelineID).Order("position").Find(&stages).Error)
	require.NotEmpty(t, stages)
	return stages
}

func stageOfType(stages []models.PipelineStage, kind string) models.PipelineStage {
	for _, s := range stages {
		if s.StageType == kind {
			return s
		}
	}
	return models.PipelineStage{}
}

// eventFromOutbox rebuilds an event the way the relay hands it to the engine.
func eventFromOutbox(row models.CRMEventOutbox) crmevents.Event {
	return crmevents.Event{
		ID:         row.ID,
		Type:       row.Type,
		OrgID:      row.OrganizationID,
		ContactID:  row.ContactID,
		Subject:    crmevents.Subject{Type: row.SubjectType, ID: row.SubjectID},
		Actor:      crmevents.Actor{Type: row.ActorType, ID: row.ActorID, Name: row.ActorName},
		Data:       map[string]any(row.Data),
		OccurredAt: row.OccurredAt,
		Origin:     crmevents.Origin{RuleID: row.OriginRuleID, Depth: row.OriginDepth},
	}
}

// Every event an automation's action causes must carry the rule and the
// chain's length, whichever service published it (COR-01). Only the contact
// actions used to; a task, deal or conversation change arrived with no origin,
// so "task created → create a task" ran for ever.
func TestOrigin_EveryActionTypeCarriesTheRulesOrigin(t *testing.T) {
	db, svc, engine, org, contact, user := setup(t)
	require.NoError(t, customfields.SeedOrganization(db, org.ID))
	require.NoError(t, tasks.SeedOrganization(db, org.ID))
	pipeline, err := deals.New(db).CreatePipeline(ctx(), org.ID, "Sales", "USD", nil)
	require.NoError(t, err)
	stages := stagesOf(t, db, pipeline.ID)
	_, err = conversation.New(db).TouchInbound(ctx(), org.ID, contact.ID, "acct", time.Now().UTC(), false)
	require.NoError(t, err)

	enabled := true
	rule, err := svc.Create(ctx(), org.ID, automation.Input{
		Name: "Everything", TriggerType: "contact.tag_added", Enabled: &enabled,
		Actions: []automation.ActionSpec{
			{ID: "a1", Type: crmactions.TypeAddTags, Config: crmactions.Config{"tags": []any{"Origin"}}},
			{ID: "a2", Type: crmactions.TypeRemoveTags, Config: crmactions.Config{"tags": []any{"Origin"}}},
			{ID: "a3", Type: crmactions.TypeSetField, Config: crmactions.Config{"field": "company", "value": "Acme"}},
			{ID: "a4", Type: crmactions.TypeSetContactOwner, Config: crmactions.Config{"mode": "user", "user_id": user.ID.String()}},
			{ID: "a5", Type: crmactions.TypeAssignConversation, Config: crmactions.Config{"mode": "user", "user_id": user.ID.String()}},
			{ID: "a6", Type: crmactions.TypeCreateTask, Config: crmactions.Config{"title": "Call back"}},
			{ID: "a7", Type: crmactions.TypeCreateDeal, Config: crmactions.Config{"title": "Deal", "pipeline_id": pipeline.ID.String()}},
			{ID: "a8", Type: crmactions.TypeMoveDealStage, Config: crmactions.Config{"stage_id": stages[1].ID.String()}},
			{ID: "a9", Type: crmactions.TypeSetConversationStatus, Config: crmactions.Config{"status": "resolved"}},
		},
	})
	require.NoError(t, err)

	other := uuid.New()
	event := tagEvent(org.ID, contact.ID, "VIP")
	event.Origin = crmevents.Origin{RuleID: &other, Depth: 1}
	var before []uuid.UUID
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).Where("organization_id = ?", org.ID).
		Pluck("id", &before).Error)

	runs, err := engine.Handle(ctx(), event)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, models.AutomationSucceeded, runs[0].Status, "%v", runs[0].ActionResults)

	var produced []models.CRMEventOutbox
	query := db.Where("organization_id = ?", org.ID)
	if len(before) > 0 {
		query = query.Where("id NOT IN ?", before)
	}
	require.NoError(t, query.Find(&produced).Error)

	want := []string{
		"contact.tag_added", "contact.tag_removed", "contact.field_changed",
		"contact.assigned", "conversation.assigned", "task.created",
		"deal.created", "deal.stage_changed", "conversation.status_changed",
	}
	seen := map[string]bool{}
	for _, row := range produced {
		seen[row.Type] = true
		if assert.NotNil(t, row.OriginRuleID, "%s has no origin", row.Type) {
			assert.Equal(t, rule.ID, *row.OriginRuleID, "%s names the wrong rule", row.Type)
		}
		assert.Equal(t, 2, row.OriginDepth, "%s is one step further down the chain", row.Type)
	}
	for _, eventType := range want {
		assert.True(t, seen[eventType], "%s was not published", eventType)
	}
}

// The loop the review describes: "task created → create a task" with no filter
// must create one task and stop at its own output.
func TestOrigin_ASelfTriggeringRuleStops(t *testing.T) {
	db, svc, engine, org, contact, user := setup(t)
	require.NoError(t, tasks.SeedOrganization(db, org.ID))

	enabled := true
	rule, err := svc.Create(ctx(), org.ID, automation.Input{
		Name: "Echo", TriggerType: "task.created", Enabled: &enabled,
		Actions: []automation.ActionSpec{
			{ID: "a1", Type: crmactions.TypeCreateTask, Config: crmactions.Config{
				"title": "Again", "owner": map[string]any{"mode": "user", "user_id": user.ID.String()},
			}},
		},
	})
	require.NoError(t, err)

	first := crmevents.New(org.ID, "task.created", crmevents.SystemActor(),
		map[string]any{"type_key": "follow_up"}).ForContact(contact.ID)
	runs, err := engine.Handle(ctx(), first)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, models.AutomationSucceeded, runs[0].Status, "%v", runs[0].ActionResults)

	// Feed the rule's own output back in, as the relay would.
	var produced models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ? AND type = ?", org.ID, "task.created").
		Order("occurred_at DESC").First(&produced).Error)
	require.NotNil(t, produced.OriginRuleID)
	assert.Equal(t, rule.ID, *produced.OriginRuleID)

	runs, err = engine.Handle(ctx(), eventFromOutbox(produced))
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, models.SkipSelfTrigger, runs[0].SkipReason)

	var count int64
	require.NoError(t, db.Model(&models.Task{}).Where("contact_id = ?", contact.ID).Count(&count).Error)
	assert.Equal(t, int64(1), count, "the rule must not react to the task it created")
}

// Two rules moving a deal back and forth reach the depth limit rather than
// ping-ponging for ever.
func TestOrigin_TwoRulesPingPongingStopAtTheDepthLimit(t *testing.T) {
	db, svc, engine, org, contact, _ := setup(t)
	pipeline, err := deals.New(db).CreatePipeline(ctx(), org.ID, "Sales", "USD", nil)
	require.NoError(t, err)
	stages := stagesOf(t, db, pipeline.ID)
	a, b := stages[0], stages[1]

	deal, err := deals.New(db).Create(ctx(), deals.CreateInput{
		OrgID: org.ID, ContactID: contact.ID, Title: "Deal", PipelineID: &pipeline.ID, StageID: &a.ID,
	})
	require.NoError(t, err)

	enabled := true
	for _, pair := range [][2]models.PipelineStage{{a, b}, {b, a}} {
		_, err := svc.Create(ctx(), org.ID, automation.Input{
			Name: "Move", TriggerType: "deal.stage_changed", Enabled: &enabled,
			TriggerConfig: map[string]any{"to_stage_ids": []any{pair[0].ID.String()}},
			Actions: []automation.ActionSpec{
				{ID: "m", Type: crmactions.TypeMoveDealStage, Config: crmactions.Config{"stage_id": pair[1].ID.String()}},
			},
		})
		require.NoError(t, err)
	}

	_, err = deals.New(db).MoveStage(ctx(), org.ID, deal.ID, b.ID, crmevents.SystemActor())
	require.NoError(t, err)
	_, err = deals.New(db).MoveStage(ctx(), org.ID, deal.ID, a.ID, crmevents.SystemActor())
	require.NoError(t, err)

	// Drive the chain by hand: hand every new stage change to the engine
	// until nothing new appears.
	handled := map[uuid.UUID]bool{}
	for round := 0; round < 20; round++ {
		var pending []models.CRMEventOutbox
		require.NoError(t, db.Where("organization_id = ? AND type = ?", org.ID, "deal.stage_changed").
			Order("occurred_at").Find(&pending).Error)
		progressed := false
		for _, row := range pending {
			if handled[row.ID] {
				continue
			}
			handled[row.ID] = true
			progressed = true
			_, err := engine.Handle(ctx(), eventFromOutbox(row))
			require.NoError(t, err)
		}
		if !progressed {
			break
		}
	}

	var deepest int
	require.NoError(t, db.Model(&models.CRMEventOutbox{}).
		Where("organization_id = ? AND type = ?", org.ID, "deal.stage_changed").
		Select("COALESCE(MAX(origin_depth), 0)").Scan(&deepest).Error)
	assert.LessOrEqual(t, deepest, automation.MaxDepth, "the chain must stop at the depth limit")
	assert.Less(t, len(handled), 20, "the chain must not run away")
}

// --- Trigger filters against real payloads (COR-06, DUP-18) ---

// Every trigger setting filters on a key of the event's payload. A filter on a
// key the producer never writes can never match, and the rule silently never
// fires — which is what happened to the task-type, inbox and team filters. This
// publishes each event through its real producer and checks that its payload
// carries every key the catalog says a filter reads.
func TestTriggerFilters_EveryPayloadCarriesTheKeysItsFiltersRead(t *testing.T) {
	db, _, _, org, contact, user := setup(t)
	require.NoError(t, customfields.SeedOrganization(db, org.ID))
	require.NoError(t, tasks.SeedOrganization(db, org.ID))
	actor := crmevents.UserActor(user.ID, "Tester")

	// Contacts.
	_, _, err := contacts.New(db).Resolve(ctx(), org.ID, contacts.Identity{Phone: "+15550001111"},
		contacts.ResolveOpts{CreateIfMissing: true, Source: "manual", Actor: actor})
	require.NoError(t, err)

	rc := crmactions.RunContext{OrgID: org.ID, ContactID: contact.ID, Actor: actor}
	deps := crmactions.Deps{DB: db}
	for _, step := range []struct {
		typ string
		cfg crmactions.Config
	}{
		{crmactions.TypeAddTags, crmactions.Config{"tags": []any{"VIP"}}},
		{crmactions.TypeRemoveTags, crmactions.Config{"tags": []any{"VIP"}}},
		{crmactions.TypeSetField, crmactions.Config{"field": "company", "value": "Acme"}},
		{crmactions.TypeSetField, crmactions.Config{"field": models.FieldKeyLifecycleStage, "value": models.LifecycleCustomer}},
		{crmactions.TypeSetContactOwner, crmactions.Config{"mode": "user", "user_id": user.ID.String()}},
	} {
		_, err := crmactions.Execute(ctx(), deps, rc, step.typ, step.cfg)
		require.NoError(t, err, step.typ)
	}

	// Conversations.
	conv := conversation.New(db)
	live, err := conv.TouchInbound(ctx(), org.ID, contact.ID, "acct", time.Now().UTC(), false)
	require.NoError(t, err)
	team := models.Team{BaseModel: models.BaseModel{ID: uuid.New()}, OrganizationID: org.ID, Name: "Support"}
	require.NoError(t, db.Create(&team).Error)
	_, err = conv.Assign(ctx(), org.ID, contact.ID, &user.ID, &team.ID, actor)
	require.NoError(t, err)
	_, err = conv.Resolve(ctx(), org.ID, contact.ID, models.ResolutionAgent, actor)
	require.NoError(t, err)
	require.NoError(t, conv.PublishCampaignReplied(db, live, uuid.New()))

	// Tasks.
	task, err := tasks.New(db).Create(ctx(), tasks.CreateInput{
		OrgID: org.ID, ContactID: contact.ID, Title: "Call", CreatedBy: &user.ID,
	})
	require.NoError(t, err)
	_, err = tasks.New(db).Complete(ctx(), org.ID, task.ID, actor)
	require.NoError(t, err)

	// Deals.
	dealSvc := deals.New(db)
	pipeline, err := dealSvc.CreatePipeline(ctx(), org.ID, "Sales", "USD", nil)
	require.NoError(t, err)
	stages := stagesOf(t, db, pipeline.ID)
	for _, target := range []models.PipelineStage{stages[1], stageOfType(stages, models.StageWon), stageOfType(stages, models.StageLost)} {
		deal, err := dealSvc.Create(ctx(), deals.CreateInput{
			OrgID: org.ID, ContactID: contact.ID, Title: "Deal", PipelineID: &pipeline.ID, StageID: &stages[0].ID,
		})
		require.NoError(t, err)
		_, err = dealSvc.Move(ctx(), org.ID, deal.ID, deals.MoveInput{StageID: target.ID, LostReason: "price"}, actor)
		require.NoError(t, err)
	}

	// Producers this test cannot reach from here. Each is named so a new
	// trigger has to be either exercised above or consciously listed.
	elsewhere := map[string]string{
		"call.missed":               "internal/calling/events.go publishes direction",
		"call.completed":            "internal/calling/events.go publishes direction",
		"chatbot.flow_completed":    "internal/handlers/chatbot_graph_runner.go publishes flow_id",
		"task.overdue":              "internal/handlers/jobs.go publishes type_key",
		"conversation.sla_breached": "has no filters",
	}

	var rows []models.CRMEventOutbox
	require.NoError(t, db.Where("organization_id = ?", org.ID).Find(&rows).Error)
	payloads := map[string][]map[string]any{}
	for _, row := range rows {
		payloads[row.Type] = append(payloads[row.Type], map[string]any(row.Data))
	}

	for _, spec := range crmevents.Specs() {
		if spec.Trigger == nil {
			continue
		}
		if _, ok := elsewhere[spec.Type]; ok {
			continue
		}
		published := payloads[spec.Type]
		if !assert.NotEmpty(t, published, "%s was not published by any producer in this test", spec.Type) {
			continue
		}
		for _, filter := range spec.Trigger.Filters {
			found := false
			for _, data := range published {
				if _, ok := data[filter.Reads]; ok {
					found = true
					break
				}
			}
			assert.True(t, found, "%s: the %q filter reads %q, which no payload carries",
				spec.Type, filter.Key, filter.Reads)
		}
	}
}

// The matcher reads exactly the payload key the catalog declares for each
// filter, so the producer test above checks what the matcher really uses.
func TestTriggerFilters_TheMatcherReadsTheDeclaredKeys(t *testing.T) {
	for _, spec := range crmevents.Specs() {
		if spec.Trigger == nil {
			continue
		}
		for _, filter := range spec.Trigger.Filters {
			value := "x-" + filter.Key
			rule := &models.AutomationRule{
				TriggerType:   spec.Type,
				TriggerConfig: models.JSONB{filter.Key: []any{value}},
			}
			// A single-value setting is stored as a string, not a list.
			if filter.Key == "pipeline_id" || filter.Key == "direction" || filter.Key == "field" {
				rule.TriggerConfig = models.JSONB{filter.Key: value}
			}
			hit := crmevents.Event{Type: spec.Type, Data: map[string]any{filter.Reads: value}}
			miss := crmevents.Event{Type: spec.Type, Data: map[string]any{filter.Reads: "other"}}
			assert.True(t, automation.MatchTrigger(rule, hit), "%s/%s should match on %q", spec.Type, filter.Key, filter.Reads)
			assert.False(t, automation.MatchTrigger(rule, miss), "%s/%s should not match another value", spec.Type, filter.Key)
		}
	}
}
