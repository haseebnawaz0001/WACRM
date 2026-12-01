package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/deals"
	"github.com/shridarpatil/whatomate/internal/entityrefs"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// ListPipelines returns the organization's boards with their stages.
func (a *App) ListPipelines(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourcePipelines, models.ActionRead)
	if err != nil {
		return err
	}

	includeArchived := string(r.RequestCtx.QueryArgs().Peek("include_archived")) == "true"
	rows, err := a.Deals().ListPipelines(context.Background(), orgID, includeArchived)
	if err != nil {
		a.Log.Error("Failed to list pipelines", "error", err, "org_id", orgID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load pipelines", nil, "")
	}
	return r.SendEnvelope(map[string]any{"pipelines": rows})
}

type pipelineRequest struct {
	Name                *string `json:"name"`
	ObjectLabelSingular *string `json:"object_label_singular"`
	ObjectLabelPlural   *string `json:"object_label_plural"`
	Currency            *string `json:"currency"`
	IsDefault           *bool   `json:"is_default"`
	Position            *int    `json:"position"`
}

// CreatePipeline adds a board with its default stages.
func (a *App) CreatePipeline(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionWrite)
	if err != nil {
		return err
	}

	var req pipelineRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}
	name := ""
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
	}
	currency := ""
	if req.Currency != nil {
		currency = strings.ToUpper(*req.Currency)
	}

	var pipeline *models.Pipeline
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		svc := deals.New(tx)
		var err error
		if pipeline, err = svc.CreatePipeline(context.Background(), orgID, name, currency, &userID); err != nil {
			return err
		}
		// Labels are an edit rather than part of creation, so the create path has
		// one job and the validation lives in one place.
		if req.ObjectLabelSingular != nil || req.ObjectLabelPlural != nil {
			pipeline, err = svc.UpdatePipeline(context.Background(), orgID, pipeline.ID, deals.PipelineInput{
				ObjectLabelSingular: req.ObjectLabelSingular,
				ObjectLabelPlural:   req.ObjectLabelPlural,
			})
			if err != nil {
				return err
			}
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, pipeline.ID, models.AuditActionCreated, nil,
			map[string]any{"name": pipeline.Name})
	})
	if err != nil {
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to create pipeline")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	return r.SendEnvelope(map[string]any{"pipeline": pipeline})
}

// GetPipeline returns one board with its stages.
func (a *App) GetPipeline(r *fastglue.Request) error {
	orgID, _, err := a.requireAuth(r, models.ResourcePipelines, models.ActionRead)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	pipeline, err := a.Deals().GetPipeline(context.Background(), orgID, pipelineID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
	}
	return r.SendEnvelope(map[string]any{"pipeline": pipeline})
}

// UpdatePipeline edits a board's settings.
func (a *App) UpdatePipeline(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionWrite)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	var req pipelineRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	var pipeline *models.Pipeline
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		pipeline, err = deals.New(tx).UpdatePipeline(context.Background(), orgID, pipelineID, deals.PipelineInput{
			Name:                req.Name,
			ObjectLabelSingular: req.ObjectLabelSingular,
			ObjectLabelPlural:   req.ObjectLabelPlural,
			Currency:            req.Currency,
			IsDefault:           req.IsDefault,
			Position:            req.Position,
		})
		if err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, pipeline.ID, models.AuditActionUpdated, nil,
			map[string]any{"name": pipeline.Name})
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
		}
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to update pipeline")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	return r.SendEnvelope(map[string]any{"pipeline": pipeline})
}

// DeletePipeline removes a board, or archives it when asked.
func (a *App) DeletePipeline(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionDelete)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	// Archiving is the safe retirement: it keeps closed deals reportable.
	if string(r.RequestCtx.QueryArgs().Peek("archive")) == "true" {
		var pipeline *models.Pipeline
		archiveErr := a.DB.Transaction(func(tx *gorm.DB) error {
			var err error
			if pipeline, err = deals.New(tx).ArchivePipeline(context.Background(), orgID, pipelineID, true); err != nil {
				return err
			}
			return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, pipelineID, models.AuditActionUpdated, nil,
				map[string]any{"archived": true})
		})
		if archiveErr != nil {
			if errors.Is(archiveErr, errAuditWrite) {
				return a.sendAuditFailure(r, archiveErr, "Failed to archive pipeline")
			}
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
		}
		return r.SendEnvelope(map[string]any{"pipeline": pipeline})
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := deals.New(tx).DeletePipeline(context.Background(), orgID, pipelineID); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, pipelineID, models.AuditActionDeleted, nil, nil)
	})
	if err != nil {
		switch {
		case errors.Is(err, deals.ErrNotFound):
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
		case errors.Is(err, deals.ErrPipelineInUse):
			return r.SendErrorEnvelope(fasthttp.StatusConflict, err.Error(), nil, "")
		}
		a.Log.Error("Failed to delete pipeline", "error", err, "pipeline_id", pipelineID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete pipeline", nil, "")
	}
	return r.SendEnvelope(map[string]any{"deleted": true})
}

type stageRequest struct {
	Name        *string `json:"name"`
	StageType   *string `json:"stage_type"`
	Probability *int    `json:"probability"`
	Color       *string `json:"color"`
	RottingDays *int    `json:"rotting_days"`
	Position    *int    `json:"position"`
}

func (req stageRequest) input() deals.StageInput {
	return deals.StageInput{
		Name:        req.Name,
		StageType:   req.StageType,
		Probability: req.Probability,
		Color:       req.Color,
		RottingDays: req.RottingDays,
		Position:    req.Position,
	}
}

// CreateStage adds a column to a board.
func (a *App) CreateStage(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionWrite)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	var req stageRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	var stage *models.PipelineStage
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if stage, err = deals.New(tx).CreateStage(context.Background(), orgID, pipelineID, req.input()); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, stage.ID, models.AuditActionCreated, nil,
			map[string]any{"stage": stage.Name})
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
		}
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to create stage")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	return r.SendEnvelope(map[string]any{"stage": stage})
}

// UpdateStage edits a column.
func (a *App) UpdateStage(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionWrite)
	if err != nil {
		return err
	}
	stageID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid stage id", nil, "")
	}

	var req stageRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	var stage *models.PipelineStage
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		if stage, err = deals.New(tx).UpdateStage(context.Background(), orgID, stageID, req.input()); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, stage.ID, models.AuditActionUpdated, nil,
			map[string]any{"stage": stage.Name})
	})
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Stage not found", nil, "")
		}
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to update stage")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	return r.SendEnvelope(map[string]any{"stage": stage})
}

// ReorderStages writes a new column order.
func (a *App) ReorderStages(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionWrite)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	var req struct {
		StageIDs []string `json:"stage_ids"`
	}
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	order := make([]uuid.UUID, 0, len(req.StageIDs))
	for _, raw := range req.StageIDs {
		parsed, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid stage id", nil, "")
		}
		order = append(order, parsed)
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := deals.New(tx).ReorderStages(context.Background(), orgID, pipelineID, order); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, pipelineID, models.AuditActionUpdated, nil,
			map[string]any{"reordered": len(order)})
	})
	if err != nil {
		if errors.Is(err, errAuditWrite) {
			return a.sendAuditFailure(r, err, "Failed to reorder stages")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	pipeline, err := a.Deals().GetPipeline(context.Background(), orgID, pipelineID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
	}
	return r.SendEnvelope(map[string]any{"pipeline": pipeline})
}

// DeleteStage removes a column, moving any cards to move_deals_to.
func (a *App) DeleteStage(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourcePipelines, models.ActionDelete)
	if err != nil {
		return err
	}
	stageID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid stage id", nil, "")
	}

	moveTo, _ := optionalUUIDArg(r.RequestCtx.QueryArgs(), "move_deals_to")

	// Segment filters and automation triggers can name a stage (plan 10, S8).
	// Removing it silently leaves them matching nothing, which reads as "the
	// rule stopped working" with no visible cause.
	dependents, depErr := entityrefs.FindDependents(a.DB, orgID, stageID.String())
	if depErr != nil {
		a.Log.Error("Failed to check stage references", "error", depErr, "stage_id", stageID)
	} else if len(dependents) > 0 && !boolParam(r, "force") {
		return r.SendErrorEnvelope(fasthttp.StatusConflict,
			"This stage is still used by "+entityrefs.DescribeDependents(dependents),
			map[string]any{"dependents": dependents}, "")
	}

	err = a.DB.Transaction(func(tx *gorm.DB) error {
		if err := deals.New(tx).DeleteStage(context.Background(), orgID, stageID, moveTo); err != nil {
			return err
		}
		return a.logAuditTx(tx, orgID, userID, models.ResourcePipelines, stageID, models.AuditActionDeleted, nil, nil)
	})
	if err != nil {
		switch {
		case errors.Is(err, deals.ErrNotFound):
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Stage not found", nil, "")
		case errors.Is(err, deals.ErrStageHasDeals):
			// 409 with the reason: the UI turns this into "move them where?".
			return r.SendErrorEnvelope(fasthttp.StatusConflict, err.Error(), nil, "")
		case errors.Is(err, errAuditWrite):
			return a.sendAuditFailure(r, err, "Failed to delete stage")
		}
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}
	return r.SendEnvelope(map[string]any{"deleted": true})
}

// boardFilterFrom reads the shared board filters off the query string.
//
// contact_filter is a JSON contactquery filter, the one segments use, so the
// board can show "deals for contacts tagged VIP in the Lead stage". An
// unreadable or invalid one is an error rather than ignored: a board that
// silently drops a filter shows more than the user asked for.
func (a *App) boardFilterFrom(r *fastglue.Request, orgID, userID uuid.UUID) (deals.BoardFilter, error) {
	args := r.RequestCtx.QueryArgs()
	f := deals.BoardFilter{
		Status: strings.ToLower(string(args.Peek("status"))),
		Search: string(args.Peek("search")),
		Scope:  a.dealScope(orgID, userID),
	}
	// Dates in the organization's calendar (COR-12); unreadable ones are ignored.
	f.CloseFrom, f.CloseTo, _ = a.dateRange(r, orgID, "close_from", "close_to")
	if id, ok := optionalUUIDArg(args, "owner_id"); ok {
		f.OwnerID = id
	}
	// "me" saves the client from knowing its own id to filter its own board.
	if strings.EqualFold(string(args.Peek("owner_id")), "me") {
		f.OwnerID = &userID
	}
	if n, ok := optionalIntArg(args, "limit"); ok {
		f.Limit = n
	}
	if raw := args.Peek("contact_filter"); len(raw) > 0 {
		filter, err := contactquery.ParseFilter(raw)
		if err != nil {
			return f, err
		}
		if f.Contacts, err = a.relatedContactFilter(orgID, userID, "deals.contact_id", filter); err != nil {
			return f, err
		}
	}
	return f, nil
}

// BoardColumnResponse is one column as the board draws it.
type BoardColumnResponse struct {
	Stage    models.PipelineStage `json:"stage"`
	Count    int64                `json:"count"`
	Value    float64              `json:"total_value"`
	Weighted float64              `json:"weighted_value"`
	Deals    []DealResponse       `json:"deals"`
	HasMore  bool                 `json:"has_more"`
}

// Board returns a pipeline's columns, cards and totals.
func (a *App) Board(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}

	filter, err := a.boardFilterFrom(r, orgID, userID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact filter: "+err.Error(), nil, "")
	}
	pipeline, columns, err := a.Deals().Board(context.Background(), orgID, pipelineID, filter)
	if err != nil {
		if errors.Is(err, deals.ErrNotFound) {
			return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Pipeline not found", nil, "")
		}
		a.Log.Error("Failed to load board", "error", err, "pipeline_id", pipelineID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load board", nil, "")
	}

	out := make([]BoardColumnResponse, 0, len(columns))
	for _, column := range columns {
		cards := make([]DealResponse, 0, len(column.Deals))
		for _, card := range column.Deals {
			// The stage is the column, so attaching it here is what lets each
			// card report whether it is rotting without another query.
			stage := column.Stage
			card.Stage = &stage
			cards = append(cards, a.toDealResponse(orgID, card))
		}
		out = append(out, BoardColumnResponse{
			Stage:    column.Stage,
			Count:    column.Count,
			Value:    column.Value,
			Weighted: column.Weighted,
			Deals:    cards,
			HasMore:  column.HasMore,
		})
	}

	return r.SendEnvelope(map[string]any{"pipeline": pipeline, "columns": out})
}

// StageDeals loads one more page of cards for a column.
func (a *App) StageDeals(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceDeals, models.ActionRead)
	if err != nil {
		return err
	}
	pipelineID, err := uuid.Parse(r.RequestCtx.UserValue("id").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid pipeline id", nil, "")
	}
	stageID, err := uuid.Parse(r.RequestCtx.UserValue("stageId").(string))
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid stage id", nil, "")
	}

	cursor := string(r.RequestCtx.QueryArgs().Peek("cursor"))
	filter, err := a.boardFilterFrom(r, orgID, userID)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid contact filter: "+err.Error(), nil, "")
	}
	cards, more, err := a.Deals().StageDeals(context.Background(), orgID, pipelineID, stageID, cursor, filter)
	if err != nil {
		a.Log.Error("Failed to load stage deals", "error", err, "stage_id", stageID)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load deals", nil, "")
	}

	items := make([]DealResponse, 0, len(cards))
	for _, card := range cards {
		items = append(items, a.toDealResponse(orgID, card))
	}
	next := ""
	if more && len(cards) > 0 {
		next = cards[len(cards)-1].BoardPosition
	}
	return r.SendEnvelope(map[string]any{"deals": items, "has_more": more, "next_cursor": next})
}
