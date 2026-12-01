package handlers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/contactquery"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/reports"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// WidgetRequest represents the request body for creating/updating a widget
type WidgetRequest struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	DataSource   string         `json:"data_source"`    // messages, contacts, campaigns, transfers, sessions
	Metric       string         `json:"metric"`         // count, sum, avg
	Field        string         `json:"field"`          // Field for sum/avg
	Filters      []FilterInput  `json:"filters"`        // Filter conditions
	DisplayType  string         `json:"display_type"`   // number, percentage, chart
	ChartType    string         `json:"chart_type"`     // line, bar, pie
	GroupByField string         `json:"group_by_field"` // Field to group by
	ShowChange   *bool          `json:"show_change"`
	Color        string         `json:"color"`
	Size         string         `json:"size"` // small, medium, large
	Config       map[string]any `json:"config"`
	IsShared     *bool          `json:"is_shared"`
	GridX        *int           `json:"grid_x"`
	GridY        *int           `json:"grid_y"`
	GridW        *int           `json:"grid_w"`
	GridH        *int           `json:"grid_h"`
}

// FilterInput represents a filter condition from the request
type FilterInput struct {
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
}

// WidgetResponse represents the response for a widget
type WidgetResponse struct {
	ID           uuid.UUID      `json:"id"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	DataSource   string         `json:"data_source"`
	Metric       string         `json:"metric"`
	Field        string         `json:"field"`
	Filters      []FilterInput  `json:"filters"`
	DisplayType  string         `json:"display_type"`
	ChartType    string         `json:"chart_type"`
	GroupByField string         `json:"group_by_field"`
	ShowChange   bool           `json:"show_change"`
	Color        string         `json:"color"`
	Size         string         `json:"size"`
	DisplayOrder int            `json:"display_order"`
	GridX        int            `json:"grid_x"`
	GridY        int            `json:"grid_y"`
	GridW        int            `json:"grid_w"`
	GridH        int            `json:"grid_h"`
	Config       map[string]any `json:"config"`
	IsShared     bool           `json:"is_shared"`
	IsDefault    bool           `json:"is_default"`
	IsOwner      bool           `json:"is_owner"` // True if current user created this widget
	CreatedBy    string         `json:"created_by"`
	CreatedAt    string         `json:"created_at"`
	UpdatedAt    string         `json:"updated_at"`
}

// TableRow represents a single row in a table widget
type TableRow struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	SubLabel  string `json:"sub_label"`
	Status    string `json:"status"`
	Direction string `json:"direction,omitempty"`
	CreatedAt string `json:"created_at"`
}

// WidgetDataResponse represents the computed data for a widget
type WidgetDataResponse struct {
	WidgetID      uuid.UUID          `json:"widget_id"`
	Value         float64            `json:"value"`
	Change        float64            `json:"change"`         // Percentage change from previous period
	ChartData     []ChartPoint       `json:"chart_data"`     // For chart display type
	PrevValue     float64            `json:"prev_value"`     // Previous period value
	DataPoints    []DataPoint        `json:"data_points"`    // Breakdown data
	GroupedSeries *GroupedSeriesData `json:"grouped_series"` // For grouped time-series (line charts with group_by)
	TableRows     []TableRow         `json:"table_rows"`     // For table display type
	// For widgets built on a measure: how to read the number.
	Unit          string `json:"unit,omitempty"`     // "money", "minutes", "seconds"
	Currency      string `json:"currency,omitempty"` // for money
	LowerIsBetter bool   `json:"lower_is_better,omitempty"`
	// Snapshot is a count of right now, which the date range does not change.
	Snapshot bool `json:"snapshot,omitempty"`
}

// GroupedSeriesData represents multiple datasets for grouped time-series charts
type GroupedSeriesData struct {
	Labels   []string               `json:"labels"`
	Datasets []GroupedSeriesDataset `json:"datasets"`
}

// GroupedSeriesDataset represents a single series in a grouped chart
type GroupedSeriesDataset struct {
	Label string    `json:"label"`
	Data  []float64 `json:"data"`
}

// ChartPoint represents a data point for charts
type ChartPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
}

// DataPoint represents a breakdown data point
type DataPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
	Color string  `json:"color,omitempty"`
	// Key is the raw value behind the label, so an enum can be put into words
	// in the viewer's language.
	Key string `json:"key,omitempty"`
}

// Available data sources and their filterable fields
var widgetDataSources = map[string][]string{
	"messages":  {"status", "direction", "message_type", "whatsapp_account"},
	"contacts":  {"whatsapp_account", "is_read"},
	"campaigns": {"status", "message_status"},
	"transfers": {"status", "source"},
	"sessions":  {"status"},
	// CRM sources (plan 09). Without these the dashboard could only report on
	// what the product did before the CRM existed: a manager could pin
	// "messages this week" but not "tasks overdue" or "deals won".
	"tasks":         {"status", "priority", "source"},
	"deals":         {"status", "currency"},
	"conversations": {"status", "whatsapp_account", "resolution_reason"},
}

// crmWidgetTables maps a CRM data source to the table and timestamp a count
// is taken over.
var crmWidgetTables = map[string]struct{ Table, TimeColumn string }{
	"tasks":         {"tasks", "created_at"},
	"deals":         {"deals", "created_at"},
	"conversations": {"conversations", "opened_at"},
}

// Available metrics
var widgetMetrics = []string{"count", "sum", "avg"}

// Available display types
// Display types. funnel and leaderboard back the report cards plan 09 lets a
// manager pin to the dashboard: a funnel is a sequence of narrowing steps with
// conversion between them, and a leaderboard is a ranked list of people — both
// are shapes a bar chart renders badly.
var widgetDisplayTypes = []string{"number", "percentage", "chart", "table", "shortcuts", "funnel", "leaderboard"}

// Static display types that don't need a data source
var staticDisplayTypes = map[string]bool{
	"shortcuts": true,
}

// ListWidgets returns all widgets for the user (their own + shared)
func (a *App) ListWidgets(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Check analytics read permission
	if !a.HasPermission(userID, models.ResourceAnalytics, models.ActionRead, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You don't have permission to view analytics", nil, "")
	}

	// Get user's own widgets + shared widgets from org
	var widgets []models.Widget
	if err := a.DB.Where(
		"organization_id = ? AND (user_id = ? OR is_shared = true)",
		orgID, userID,
	).Order("display_order ASC, created_at ASC").Find(&widgets).Error; err != nil {
		a.Log.Error("Failed to list widgets", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list widgets", nil, "")
	}

	// Convert to response format
	response := make([]WidgetResponse, len(widgets))
	for i, w := range widgets {
		response[i] = widgetToResponse(w, userID)
	}

	return r.SendEnvelope(map[string]any{
		"widgets": response,
	})
}

// GetWidget returns a single widget
func (a *App) GetWidget(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Check analytics read permission
	if !a.HasPermission(userID, models.ResourceAnalytics, models.ActionRead, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You don't have permission to view analytics", nil, "")
	}

	id, err := parsePathUUID(r, "id", "widget")
	if err != nil {
		return nil
	}

	var widget models.Widget
	if err := a.DB.Where(
		"id = ? AND organization_id = ? AND (user_id = ? OR is_shared = true)",
		id, orgID, userID,
	).First(&widget).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Widget not found", nil, "")
	}

	return r.SendEnvelope(widgetToResponse(widget, userID))
}

// CreateWidget creates a new widget
func (a *App) CreateWidget(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Check analytics write permission
	if !a.HasPermission(userID, models.ResourceAnalytics, models.ActionWrite, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You don't have permission to create widgets", nil, "")
	}

	var req WidgetRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	// Validate required fields
	if req.Name == "" {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Name is required", nil, "")
	}

	// Validate display type
	displayType := req.DisplayType
	if displayType == "" {
		displayType = "number"
	}
	if !contains(widgetDisplayTypes, displayType) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid display type", nil, "")
	}

	isMeasure := measureKey(req.Config) != ""
	if isMeasure {
		if msg := normalizeMeasureWidget(&req); msg != "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msg, nil, "")
		}
		if msg := a.checkWidgetContactFilter(orgID, userID, req.Config); msg != "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msg, nil, "")
		}
		displayType = req.DisplayType
	}

	// For static display types (e.g. shortcuts), auto-set data_source and metric
	if isMeasure {
		// Checked against the measure above.
	} else if staticDisplayTypes[displayType] {
		req.DataSource = displayType
		req.Metric = "count"
	} else {
		if req.DataSource == "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Data source is required", nil, "")
		}
		if req.Metric == "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Metric is required", nil, "")
		}

		// Validate data source
		if _, ok := widgetDataSources[req.DataSource]; !ok {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid data source", nil, "")
		}

		// Validate metric
		if !contains(widgetMetrics, req.Metric) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid metric", nil, "")
		}
	}

	// Get max display order
	var maxOrder int
	a.DB.Model(&models.Widget{}).
		Where("organization_id = ? AND user_id = ?", orgID, userID).
		Select("COALESCE(MAX(display_order), 0)").
		Scan(&maxOrder)

	// Convert filters to JSONBArray
	filters := make(models.JSONBArray, len(req.Filters))
	for i, f := range req.Filters {
		filters[i] = map[string]any{
			"field":    f.Field,
			"operator": f.Operator,
			"value":    f.Value,
		}
	}

	showChange := true
	if req.ShowChange != nil {
		showChange = *req.ShowChange
	}

	isShared := false
	if req.IsShared != nil {
		isShared = *req.IsShared
	}

	size := req.Size
	if size == "" {
		size = "small"
	}

	// Validate group_by_field if provided (only for non-static types)
	if req.GroupByField != "" && !staticDisplayTypes[displayType] && !isMeasure {
		fields := widgetDataSources[req.DataSource]
		if !contains(fields, req.GroupByField) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid group by field for this data source", nil, "")
		}
	}

	// Default grid sizes based on display type
	gridW := 3
	gridH := 3
	switch displayType {
	case "chart":
		gridW = 6
		gridH = 5
	case "table", "shortcuts", "leaderboard", "funnel":
		gridW = 6
		gridH = 8
	}
	gridX := 0
	gridY := 0
	if req.GridX != nil {
		gridX = *req.GridX
	}
	if req.GridY != nil {
		gridY = *req.GridY
	}
	if req.GridW != nil {
		gridW = *req.GridW
	}
	if req.GridH != nil {
		gridH = *req.GridH
	}

	// Build config
	widgetConfig := models.JSONB{}
	if req.Config != nil {
		widgetConfig = models.JSONB(req.Config)
	}

	widget := models.Widget{
		OrganizationID: orgID,
		UserID:         &userID,
		Name:           req.Name,
		Description:    req.Description,
		DataSource:     req.DataSource,
		Metric:         req.Metric,
		Field:          req.Field,
		Filters:        filters,
		DisplayType:    displayType,
		ChartType:      req.ChartType,
		GroupByField:   req.GroupByField,
		ShowChange:     showChange,
		Color:          req.Color,
		Size:           size,
		Config:         widgetConfig,
		DisplayOrder:   maxOrder + 1,
		GridX:          gridX,
		GridY:          gridY,
		GridW:          gridW,
		GridH:          gridH,
		IsShared:       isShared,
	}

	if err := a.DB.Create(&widget).Error; err != nil {
		a.Log.Error("Failed to create widget", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to create widget", nil, "")
	}

	return r.SendEnvelope(widgetToResponse(widget, userID))
}

// UpdateWidget updates a widget
func (a *App) UpdateWidget(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Check analytics write permission
	if !a.HasPermission(userID, models.ResourceAnalytics, models.ActionWrite, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You don't have permission to edit widgets", nil, "")
	}

	id, err := parsePathUUID(r, "id", "widget")
	if err != nil {
		return nil
	}

	// Find the widget - must belong to same organization
	widget, err := findByIDAndOrg[models.Widget](a.DB, r, id, orgID, "Widget")
	if err != nil {
		return nil
	}

	// Only the owner can edit the widget
	if widget.UserID == nil || *widget.UserID != userID {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Only the widget owner can edit this widget", nil, "")
	}

	var req WidgetRequest
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if measureKey(req.Config) != "" {
		if msg := normalizeMeasureWidget(&req); msg != "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msg, nil, "")
		}
		if msg := a.checkWidgetContactFilter(orgID, userID, req.Config); msg != "" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, msg, nil, "")
		}
		if req.Name != "" {
			widget.Name = req.Name
		}
		widget.Description = req.Description
		widget.DataSource = req.DataSource
		widget.Metric = req.Metric
		widget.Field = req.Field
		widget.Filters = filtersToJSONB(req.Filters)
		widget.DisplayType = req.DisplayType
		widget.ChartType = req.ChartType
		widget.GroupByField = req.GroupByField
		widget.ShowChange = *req.ShowChange
		widget.Color = req.Color
		widget.Config = models.JSONB(req.Config)
		if req.IsShared != nil {
			widget.IsShared = *req.IsShared
		}
		if err := a.DB.Save(widget).Error; err != nil {
			a.Log.Error("Failed to update widget", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update widget", nil, "")
		}
		return r.SendEnvelope(widgetToResponse(*widget, userID))
	}

	// Update fields
	if req.Name != "" {
		widget.Name = req.Name
	}
	if req.Description != "" {
		widget.Description = req.Description
	}
	if req.DataSource != "" {
		if _, ok := widgetDataSources[req.DataSource]; !ok {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid data source", nil, "")
		}
		widget.DataSource = req.DataSource
	}
	if req.Metric != "" {
		if !contains(widgetMetrics, req.Metric) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid metric", nil, "")
		}
		widget.Metric = req.Metric
	}
	if req.Field != "" {
		widget.Field = req.Field
	}
	if req.Filters != nil {
		filters := make(models.JSONBArray, len(req.Filters))
		for i, f := range req.Filters {
			filters[i] = map[string]any{
				"field":    f.Field,
				"operator": f.Operator,
				"value":    f.Value,
			}
		}
		widget.Filters = filters
	}
	if req.DisplayType != "" {
		if !contains(widgetDisplayTypes, req.DisplayType) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid display type", nil, "")
		}
		widget.DisplayType = req.DisplayType
	}
	if req.ChartType != "" {
		widget.ChartType = req.ChartType
	}
	// Always update group_by_field (empty string clears it)
	if req.GroupByField != "" {
		ds := widget.DataSource
		if req.DataSource != "" {
			ds = req.DataSource
		}
		fields := widgetDataSources[ds]
		if !contains(fields, req.GroupByField) {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid group by field for this data source", nil, "")
		}
	}
	widget.GroupByField = req.GroupByField
	if req.ShowChange != nil {
		widget.ShowChange = *req.ShowChange
	}
	if req.Color != "" {
		widget.Color = req.Color
	}
	if req.Size != "" {
		widget.Size = req.Size
	}
	if req.Config != nil {
		widget.Config = models.JSONB(req.Config)
	}
	if req.IsShared != nil {
		widget.IsShared = *req.IsShared
	}
	if req.GridX != nil {
		widget.GridX = *req.GridX
	}
	if req.GridY != nil {
		widget.GridY = *req.GridY
	}
	if req.GridW != nil {
		widget.GridW = *req.GridW
	}
	if req.GridH != nil {
		widget.GridH = *req.GridH
	}

	if err := a.DB.Save(widget).Error; err != nil {
		a.Log.Error("Failed to update widget", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to update widget", nil, "")
	}

	return r.SendEnvelope(widgetToResponse(*widget, userID))
}

// DeleteWidget deletes a widget
func (a *App) DeleteWidget(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Check analytics delete permission
	if !a.HasPermission(userID, models.ResourceAnalytics, models.ActionDelete, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You don't have permission to delete widgets", nil, "")
	}

	id, err := parsePathUUID(r, "id", "widget")
	if err != nil {
		return nil
	}

	// Find the widget - must belong to same organization
	widget, err := findByIDAndOrg[models.Widget](a.DB, r, id, orgID, "Widget")
	if err != nil {
		return nil
	}

	// Only the owner can delete the widget
	if widget.UserID == nil || *widget.UserID != userID {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "Only the widget owner can delete this widget", nil, "")
	}

	if err := a.DB.Delete(widget).Error; err != nil {
		a.Log.Error("Failed to delete widget", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to delete widget", nil, "")
	}

	return r.SendEnvelope(map[string]string{"message": "Widget deleted successfully"})
}

// SaveWidgetLayout bulk saves grid positions for all widgets
func (a *App) SaveWidgetLayout(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceAnalytics, models.ActionRead)
	if err != nil {
		return nil
	}

	var req struct {
		Layout []struct {
			ID    uuid.UUID `json:"id"`
			GridX int       `json:"grid_x"`
			GridY int       `json:"grid_y"`
			GridW int       `json:"grid_w"`
			GridH int       `json:"grid_h"`
		} `json:"layout"`
	}
	if err := a.decodeRequest(r, &req); err != nil {
		return nil
	}

	if len(req.Layout) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Layout is required", nil, "")
	}

	// Shared widgets are laid out for the whole organization, so moving them
	// needs analytics:write; everyone else may only arrange their own widgets.
	editableCondition := "user_id = ?"
	if a.HasPermission(userID, models.ResourceAnalytics, models.ActionWrite, orgID) {
		editableCondition = "(user_id = ? OR is_shared = true)"
	}

	// Update all widgets in a transaction
	err = a.DB.Transaction(func(tx *gorm.DB) error {
		for i, item := range req.Layout {
			result := tx.Model(&models.Widget{}).
				Where("id = ? AND organization_id = ? AND "+editableCondition, item.ID, orgID, userID).
				Updates(map[string]any{
					"grid_x":        item.GridX,
					"grid_y":        item.GridY,
					"grid_w":        item.GridW,
					"grid_h":        item.GridH,
					"display_order": i,
				})
			if result.Error != nil {
				return result.Error
			}
		}
		return nil
	})

	if err != nil {
		a.Log.Error("Failed to save widget layout", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to save layout", nil, "")
	}

	return r.SendEnvelope(map[string]string{"message": "Layout saved successfully"})
}

// GetWidgetDataSources returns available data sources and their filterable fields
func (a *App) GetWidgetDataSources(r *fastglue.Request) error {
	if _, _, err := a.requireAuth(r, models.ResourceAnalytics, models.ActionRead); err != nil {
		return nil
	}
	sources := make([]map[string]any, 0)
	for source, fields := range widgetDataSources {
		sources = append(sources, map[string]any{
			"name":   source,
			"label":  formatLabel(source),
			"fields": fields,
		})
	}

	return r.SendEnvelope(map[string]any{
		"data_sources":  sources,
		"metrics":       widgetMetrics,
		"display_types": widgetDisplayTypes,
		"operators": []map[string]string{
			{"value": "equals", "label": "Equals"},
			{"value": "not_equals", "label": "Not Equals"},
			{"value": "contains", "label": "Contains"},
			{"value": "gt", "label": "Greater Than"},
			{"value": "lt", "label": "Less Than"},
			{"value": "gte", "label": "Greater Than or Equal"},
			{"value": "lte", "label": "Less Than or Equal"},
		},
	})
}

// Helper functions

func filtersToJSONB(filters []FilterInput) models.JSONBArray {
	out := make(models.JSONBArray, len(filters))
	for i, f := range filters {
		out[i] = map[string]any{"field": f.Field, "operator": f.Operator, "value": f.Value}
	}
	return out
}

func widgetToResponse(w models.Widget, currentUserID uuid.UUID) WidgetResponse {
	// Parse filters from JSONBArray
	filters := make([]FilterInput, 0)
	for _, f := range w.Filters {
		if filterMap, ok := f.(map[string]any); ok {
			filters = append(filters, FilterInput{
				Field:    widgetGetString(filterMap, "field"),
				Operator: widgetGetString(filterMap, "operator"),
				Value:    widgetGetString(filterMap, "value"),
			})
		}
	}

	config := map[string]any(w.Config)
	if config == nil {
		config = map[string]any{}
	}

	return WidgetResponse{
		ID:           w.ID,
		Name:         w.Name,
		Description:  w.Description,
		DataSource:   w.DataSource,
		Metric:       w.Metric,
		Field:        w.Field,
		Filters:      filters,
		DisplayType:  w.DisplayType,
		ChartType:    w.ChartType,
		GroupByField: w.GroupByField,
		ShowChange:   w.ShowChange,
		Color:        w.Color,
		Size:         w.Size,
		DisplayOrder: w.DisplayOrder,
		GridX:        w.GridX,
		GridY:        w.GridY,
		GridW:        w.GridW,
		GridH:        w.GridH,
		Config:       config,
		IsShared:     w.IsShared,
		IsDefault:    w.IsDefault,
		IsOwner:      w.UserID != nil && *w.UserID == currentUserID,
		CreatedAt:    w.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:    w.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}
}

func widgetGetString(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func formatLabel(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if len(s) > 0 {
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}

// GetWidgetData executes the widget query and returns the data
func (a *App) GetWidgetData(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceAnalytics, models.ActionRead)
	if err != nil {
		return nil
	}

	id, err := parsePathUUID(r, "id", "widget")
	if err != nil {
		return nil
	}

	// Parse date range from query params
	fromStr := string(r.RequestCtx.QueryArgs().Peek("from"))
	toStr := string(r.RequestCtx.QueryArgs().Peek("to"))

	// Get the widget
	var widget models.Widget
	if err := a.DB.Where(
		"id = ? AND organization_id = ? AND (user_id = ? OR is_shared = true)",
		id, orgID, userID,
	).First(&widget).Error; err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusNotFound, "Widget not found", nil, "")
	}

	// Execute the query
	data, err := a.executeWidgetQuery(orgID, userID, widget, fromStr, toStr)
	if err != nil {
		a.Log.Error("Failed to execute widget query", "error", err, "widget_id", id)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to get widget data", nil, "")
	}

	data.WidgetID = widget.ID
	return r.SendEnvelope(data)
}

// GetAllWidgetsData returns data for all user's widgets in a single request
func (a *App) GetAllWidgetsData(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceAnalytics, models.ActionRead)
	if err != nil {
		return nil
	}

	// Parse date range from query params
	fromStr := string(r.RequestCtx.QueryArgs().Peek("from"))
	toStr := string(r.RequestCtx.QueryArgs().Peek("to"))

	// Get user's widgets
	var widgets []models.Widget
	if err := a.DB.Where(
		"organization_id = ? AND (user_id = ? OR is_shared = true)",
		orgID, userID,
	).Order("display_order ASC").Find(&widgets).Error; err != nil {
		a.Log.Error("Failed to list widgets", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to list widgets", nil, "")
	}

	// Execute queries for all widgets
	results := make(map[string]WidgetDataResponse)
	for _, widget := range widgets {
		data, err := a.executeWidgetQuery(orgID, userID, widget, fromStr, toStr)
		if err != nil {
			a.Log.Error("Failed to execute widget query", "error", err, "widget_id", widget.ID)
			continue
		}
		data.WidgetID = widget.ID
		results[widget.ID.String()] = data
	}

	return r.SendEnvelope(map[string]any{
		"data": results,
	})
}

// executeWidgetQuery executes the query for a widget and returns the data.
//
// viewerID is who is looking: a shared widget filtered on "me" resolves against
// them, not against whoever saved it.
func (a *App) executeWidgetQuery(orgID, viewerID uuid.UUID, widget models.Widget, fromStr, toStr string) (WidgetDataResponse, error) {
	loc := a.OrgLocation(orgID)
	now := time.Now().In(loc)

	// The current month by default, and on a date that cannot be read — the
	// organization's month, not UTC's, or a New York dashboard on the 1st at
	// 8pm would still be showing last month (review COR-12).
	periodStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	periodEnd := now
	if fromStr != "" && toStr != "" {
		if start, end, errMsg := requiredDateRange(fromStr, toStr, loc); errMsg == "" {
			periodStart, periodEnd = start, end
		}
	}

	// Calculate previous period for comparison
	periodDuration := periodEnd.Sub(periodStart)
	previousPeriodStart := periodStart.Add(-periodDuration - time.Nanosecond)
	previousPeriodEnd := periodStart.Add(-time.Nanosecond)

	response := WidgetDataResponse{}

	// Early return for static display types (no data query needed)
	if staticDisplayTypes[widget.DisplayType] {
		return response, nil
	}

	// Parse filters
	filters := make([]FilterInput, 0)
	for _, f := range widget.Filters {
		if filterMap, ok := f.(map[string]any); ok {
			filters = append(filters, FilterInput{
				Field:    widgetGetString(filterMap, "field"),
				Operator: widgetGetString(filterMap, "operator"),
				Value:    widgetGetString(filterMap, "value"),
			})
		}
	}
	if m := measureOf(widget); m != nil {
		// "me" is resolved inside the measure, per dimension.
		return a.measureWidgetData(orgID, viewerID, widget, m, filters, periodStart, periodEnd, previousPeriodStart, previousPeriodEnd), nil
	}
	filters = resolveViewerFilters(filters, viewerID)

	// Funnel and leaderboard are shapes rather than aggregates over one table,
	// so they are served from the report queries that already compute them
	// (plan 09) instead of being rebuilt here.
	switch widget.DisplayType {
	case "funnel":
		response.DataPoints = a.widgetFunnelData(orgID, widget, periodStart, periodEnd)
		return response, nil
	case "leaderboard":
		response.DataPoints = a.widgetLeaderboardData(orgID, widget, periodStart, periodEnd)
		return response, nil
	}

	// Handle table display type
	if widget.DisplayType == "table" {
		if widget.GroupByField != "" {
			// Grouped table: reuse existing getGroupedData to populate DataPoints
			response.DataPoints = a.getGroupedData(orgID, widget, filters, periodStart, periodEnd)
		} else {
			// Table rows: query last 10 records
			response.TableRows = a.getTableRows(orgID, widget, filters, periodStart, periodEnd)
		}
		return response, nil
	}

	// Get the model and execute query based on data source
	var currentValue, previousValue float64

	switch widget.DataSource {
	case "messages":
		currentValue = a.queryMessages(orgID, widget.Metric, widget.Field, filters, periodStart, periodEnd)
		previousValue = a.queryMessages(orgID, widget.Metric, widget.Field, filters, previousPeriodStart, previousPeriodEnd)

	case "contacts":
		currentValue = a.queryContacts(orgID, widget.Metric, filters, periodStart, periodEnd)
		previousValue = a.queryContacts(orgID, widget.Metric, filters, previousPeriodStart, previousPeriodEnd)

	case "campaigns":
		currentValue = a.queryCampaigns(orgID, widget.Metric, filters, periodStart, periodEnd)
		previousValue = a.queryCampaigns(orgID, widget.Metric, filters, previousPeriodStart, previousPeriodEnd)

	case "transfers":
		currentValue = a.queryTransfers(orgID, widget.Metric, widget.Field, filters, periodStart, periodEnd)
		previousValue = a.queryTransfers(orgID, widget.Metric, widget.Field, filters, previousPeriodStart, previousPeriodEnd)

	case "sessions":
		currentValue = a.querySessions(orgID, widget.Metric, filters, periodStart, periodEnd)
		previousValue = a.querySessions(orgID, widget.Metric, filters, previousPeriodStart, previousPeriodEnd)

	case "tasks", "deals", "conversations":
		currentValue = a.queryCRMSource(orgID, widget, filters, periodStart, periodEnd)
		previousValue = a.queryCRMSource(orgID, widget, filters, previousPeriodStart, previousPeriodEnd)
	}

	response.Value = currentValue
	response.PrevValue = previousValue
	response.Change = calculatePercentageChange(int64(previousValue), int64(currentValue))

	// Get chart data if display type is chart
	if widget.DisplayType == "chart" {
		if widget.GroupByField != "" {
			if widget.ChartType == "line" {
				// Line chart with group by → grouped time-series
				groupedSeries := a.getGroupedTimeSeriesData(orgID, widget, filters, periodStart, periodEnd)
				response.GroupedSeries = &groupedSeries
			} else {
				// Bar/Pie chart with group by → data points (group → count)
				response.DataPoints = a.getGroupedData(orgID, widget, filters, periodStart, periodEnd)
			}
		} else {
			response.ChartData = a.getChartData(orgID, widget, filters, periodStart, periodEnd)
		}
	}

	return response, nil
}

// widgetOwnerColumns are the filter columns that name a person, and so the ones
// "me" can stand in for.
var widgetOwnerColumns = map[string]bool{
	"owner_id":         true,
	"assignee_id":      true,
	"assigned_user_id": true,
	"agent_id":         true,
	"sent_by_user_id":  true,
	"created_by_id":    true,
}

// resolveViewerFilters replaces the literal "me" with the viewer's id.
//
// A shared widget reading "My open tasks" has to mean a different set for each
// person who opens it (plan 10, 4.7). Storing the author's id instead would put
// their tasks on everybody's dashboard — worse than useless, because it looks
// personal and is not.
func resolveViewerFilters(filters []FilterInput, viewerID uuid.UUID) []FilterInput {
	if viewerID == uuid.Nil {
		return filters
	}
	for i, f := range filters {
		if f.Value == "me" && widgetOwnerColumns[f.Field] {
			filters[i].Value = viewerID.String()
		}
	}
	return filters
}

// Query helper functions for each data source
func (a *App) queryMessages(orgID uuid.UUID, metric, field string, filters []FilterInput, start, end time.Time) float64 {
	query := a.DB.Model(&models.Message{}).Where("organization_id = ? AND created_at >= ? AND created_at <= ?", orgID, start, end)

	// Apply filters
	for _, f := range filters {
		query = applyFilter("messages", query, f)
	}

	var result float64
	switch metric {
	case "count":
		var count int64
		query.Count(&count)
		result = float64(count)
	case "sum", "avg":
		// For messages, sum/avg might be on a numeric field. The field name
		// flows directly into SQL, so reject anything not in the whitelist
		// (allowedAggregateFields["messages"]) to block injection.
		if field != "" && allowedAggregateFields["messages"][field] {
			var val float64
			if metric == "sum" {
				query.Select("COALESCE(SUM(" + field + "), 0)").Scan(&val)
			} else {
				query.Select("COALESCE(AVG(" + field + "), 0)").Scan(&val)
			}
			result = val
		}
	}
	return result
}

func (a *App) queryContacts(orgID uuid.UUID, _ string, filters []FilterInput, start, end time.Time) float64 {
	// Filter by last_message_at to get "active" contacts with recent activity
	query := a.DB.Model(&models.Contact{}).Where("organization_id = ? AND last_message_at >= ? AND last_message_at <= ?", orgID, start, end)

	for _, f := range filters {
		query = applyFilter("contacts", query, f)
	}

	var count int64
	query.Count(&count)
	return float64(count)
}

func (a *App) queryCampaigns(orgID uuid.UUID, _ string, filters []FilterInput, start, end time.Time) float64 {
	query := a.DB.Model(&models.BulkMessageCampaign{}).Where("organization_id = ? AND created_at >= ? AND created_at <= ?", orgID, start, end)

	for _, f := range filters {
		query = applyFilter("campaigns", query, f)
	}

	var count int64
	query.Count(&count)
	return float64(count)
}

func (a *App) queryTransfers(orgID uuid.UUID, metric, field string, filters []FilterInput, start, end time.Time) float64 {
	query := a.DB.Model(&models.AgentTransfer{}).Where("organization_id = ? AND transferred_at >= ? AND transferred_at <= ?", orgID, start, end)

	for _, f := range filters {
		query = applyFilter("transfers", query, f)
	}

	var result float64
	switch metric {
	case "count":
		var count int64
		query.Count(&count)
		result = float64(count)
	case "avg":
		if field == "resolution_time" {
			var val float64
			query.Where("status = ? AND resumed_at IS NOT NULL", models.TransferStatusResumed).
				Select("COALESCE(AVG(EXTRACT(EPOCH FROM (resumed_at - transferred_at))/60), 0)").
				Scan(&val)
			result = val
		}
	}
	return result
}

func (a *App) querySessions(orgID uuid.UUID, _ string, filters []FilterInput, start, end time.Time) float64 {
	query := a.DB.Model(&models.ChatbotSession{}).Where("organization_id = ? AND created_at >= ? AND created_at <= ?", orgID, start, end)

	for _, f := range filters {
		query = applyFilter("sessions", query, f)
	}

	var count int64
	query.Count(&count)
	return float64(count)
}

func (a *App) getChartData(orgID uuid.UUID, widget models.Widget, filters []FilterInput, start, end time.Time) []ChartPoint {
	chartData := make([]ChartPoint, 0)

	tableName, dateField, ok := resolveDataSourceTable(widget.DataSource)
	if !ok {
		return chartData
	}

	// Build raw query for daily aggregation
	query := fmt.Sprintf(`
		SELECT DATE_TRUNC('day', %s) as date, COUNT(*) as count
		FROM %s
		WHERE organization_id = ? AND %s >= ? AND %s <= ?
	`, dateField, tableName, dateField, dateField)

	args := []any{orgID, start, end}
	query, args = appendFilterSQL(widget.DataSource, query, args, filters)

	query += fmt.Sprintf(" GROUP BY DATE_TRUNC('day', %s) ORDER BY date ASC", dateField)

	type DailyCount struct {
		Date  time.Time
		Count int64
	}

	var results []DailyCount
	a.DB.Raw(query, args...).Scan(&results)

	for _, r := range results {
		chartData = append(chartData, ChartPoint{
			Label: r.Date.Format("Jan 02"),
			Value: float64(r.Count),
		})
	}

	return chartData
}

// resolveDataSourceTable returns the table name and date field for a data source
// allowedFilterFields enumerates the columns each data source is allowed
// to be filtered on. Filter column names get interpolated directly into
// raw SQL (column identifiers can't be parameterized), so anything not
// in this whitelist is rejected — otherwise an authenticated user with
// widget-write permission can craft a malicious filter and inject SQL.
//
// Frontends should keep their filter pickers in sync with this list; any
// filter whose `field` is not allowed will be silently dropped at query
// time.
var allowedFilterFields = map[string]map[string]bool{
	"messages": {
		"status":           true,
		"direction":        true,
		"message_type":     true,
		"contact_id":       true,
		"sent_by_user_id":  true,
		"whatsapp_account": true,
		"conversation_id":  true,
		"template_name":    true,
	},
	"contacts": {
		"status":           true,
		"assigned_user_id": true,
		"whatsapp_account": true,
		// Offered in the picker; without this a filter an operator builds is
		// silently dropped at query time.
		"is_read": true,
	},
	"campaigns": {
		"status":           true,
		"template_name":    true,
		"created_by_id":    true,
		"whatsapp_account": true,
	},
	"transfers": {
		"status":    true,
		"team_id":   true,
		"agent_id":  true,
		"from_team": true,
		"to_team":   true,
		"source":    true,
	},
	"sessions": {
		"status":  true,
		"flow_id": true,
	},
	// CRM sources (plan 09). Column names flow into raw SQL, so a source that
	// is offered in the picker but missing here would have its filters
	// silently dropped rather than rejected.
	"tasks": {
		"status":     true,
		"priority":   true,
		"source":     true,
		"owner_id":   true,
		"type_id":    true,
		"contact_id": true,
	},
	"deals": {
		"status":      true,
		"currency":    true,
		"stage_id":    true,
		"pipeline_id": true,
		"owner_id":    true,
		"contact_id":  true,
	},
	"conversations": {
		"status":            true,
		"whatsapp_account":  true,
		"resolution_reason": true,
		"assignee_id":       true,
		"team_id":           true,
	},
}

// allowedGroupByFields enumerates the columns a widget may group by. The name
// is interpolated into raw SQL, so the same threat model as
// allowedFilterFields applies.
//
// Grouping and filtering are different permissions on a column: campaigns can
// be grouped by message_status (served from pre-aggregated counters) but there
// is no such column to filter on.
var allowedGroupByFields = map[string]bool{
	"status": true, "message_status": true, "direction": true,
	"message_type": true, "assigned_user_id": true, "channel": true,
	"is_active": true, "priority": true, "category": true,
	"type": true, "action_type": true, "provider": true,
	// CRM group-bys (plan 09).
	"source": true, "resolution_reason": true, "currency": true,
	"stage_id": true, "whatsapp_account": true,
}

// allowedAggregateFields enumerates the columns each data source is
// allowed to be summed/averaged over (the `field` argument to metric
// types "sum" / "avg"). Same threat model as allowedFilterFields — the
// column name flows into raw SQL.
var allowedAggregateFields = map[string]map[string]bool{
	// Messages have no obvious numeric column to aggregate on today;
	// leaving empty until a use case appears.
	"messages": {},
	// A deal's value is the one CRM number worth summing: "pipeline value this
	// quarter" is the question the board is for.
	"deals": {"value": true},
}

func resolveDataSourceTable(dataSource string) (tableName, dateField string, ok bool) {
	switch dataSource {
	case "messages":
		return "messages", "created_at", true
	case "contacts":
		return "contacts", "last_message_at", true
	case "campaigns":
		return "bulk_message_campaigns", "created_at", true
	case "transfers":
		return "agent_transfers", "transferred_at", true
	case "sessions":
		return "chatbot_sessions", "created_at", true
	// CRM sources (plan 09). Charting and grouping use this resolver, so a
	// source missing here would count correctly but draw an empty chart.
	case "tasks", "deals", "conversations":
		if spec, ok := crmWidgetTables[dataSource]; ok {
			return spec.Table, spec.TimeColumn, true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

// appendFilterSQL appends filter conditions to a raw SQL query string and args slice.
// Filters whose field is not in allowedFilterFields[dataSource] are silently dropped —
// they would otherwise be a SQL injection vector since column names interpolate raw.
func appendFilterSQL(dataSource string, query string, args []any, filters []FilterInput) (string, []any) {
	for _, f := range filters {
		condition, values, ok := buildFilterSQL(dataSource, f)
		if !ok {
			continue
		}
		query += " AND " + condition
		args = append(args, values...)
	}
	return query, args
}

// getGroupedData returns aggregated counts grouped by a field (for bar/pie charts)
// idLabelSources says which group-by columns hold a reference rather than a
// value, and where the name for that reference lives.
//
// Grouping by one of these used to put the raw column straight on the axis, so
// "Deals by stage" came out as three rotated UUIDs overflowing the card — a
// chart that could not be read at all, and the only thing on it that a person
// could not guess. Dashboards are built by picking a field from a menu, so any
// column offered there has to be presentable.
var idLabelSources = map[string]struct{ table, nameCol string }{
	"stage_id":         {"pipeline_stages", "name"},
	"assigned_user_id": {"users", "full_name"},
}

// resolveGroupLabels swaps reference IDs for the names they point at.
//
// One query for the whole set, not one per row. An ID with no row behind it
// keeps its own value: a deleted stage should still show its slice rather than
// vanish from the total.
func (a *App) resolveGroupLabels(orgID uuid.UUID, field string, labels []string) map[string]string {
	src, ok := idLabelSources[field]
	if !ok || len(labels) == 0 {
		return nil
	}

	ids := make([]string, 0, len(labels))
	for _, l := range labels {
		if _, err := uuid.Parse(l); err == nil {
			ids = append(ids, l)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	type row struct {
		ID   string
		Name string
	}
	var rows []row
	q := fmt.Sprintf("SELECT id::text AS id, %s AS name FROM %s WHERE id IN ?", src.nameCol, src.table)
	// users are global; everything else is scoped to the organization asking.
	if src.table != "users" {
		q += " AND organization_id = ?"
		a.DB.Raw(q, ids, orgID).Scan(&rows)
	} else {
		a.DB.Raw(q, ids).Scan(&rows)
	}

	names := make(map[string]string, len(rows))
	for _, r := range rows {
		if r.Name != "" {
			names[r.ID] = r.Name
		}
	}
	return names
}

func (a *App) getGroupedData(orgID uuid.UUID, widget models.Widget, filters []FilterInput, start, end time.Time) []DataPoint {
	dataPoints := make([]DataPoint, 0)

	// Special case: campaigns grouped by message_status uses pre-aggregated counters
	if widget.DataSource == "campaigns" && widget.GroupByField == "message_status" {
		return a.getCampaignMessageStatusData(orgID, filters, start, end)
	}

	tableName, dateField, ok := resolveDataSourceTable(widget.DataSource)
	if !ok {
		return dataPoints
	}

	// Validate GroupByField against whitelist to prevent SQL injection
	if !allowedGroupByFields[widget.GroupByField] {
		a.Log.Error("Invalid GroupByField", "field", widget.GroupByField)
		return dataPoints
	}

	query := fmt.Sprintf(`
		SELECT %s as label, COUNT(*) as value
		FROM %s
		WHERE organization_id = ? AND %s >= ? AND %s <= ?
	`, widget.GroupByField, tableName, dateField, dateField)

	args := []any{orgID, start, end}
	query, args = appendFilterSQL(widget.DataSource, query, args, filters)

	query += fmt.Sprintf(" GROUP BY %s ORDER BY value DESC", widget.GroupByField)

	type GroupedCount struct {
		Label string
		Value int64
	}

	var results []GroupedCount
	a.DB.Raw(query, args...).Scan(&results)

	raw := make([]string, 0, len(results))
	for _, r := range results {
		raw = append(raw, r.Label)
	}
	names := a.resolveGroupLabels(orgID, widget.GroupByField, raw)

	for _, r := range results {
		label := r.Label
		if name, ok := names[label]; ok {
			label = name
		}
		if label == "" {
			label = "(empty)"
		}
		dataPoints = append(dataPoints, DataPoint{
			Label: label,
			Value: float64(r.Value),
		})
	}

	return dataPoints
}

// getCampaignMessageStatusData returns sent/delivered/read/failed totals from campaign counters
func (a *App) getCampaignMessageStatusData(orgID uuid.UUID, filters []FilterInput, start, end time.Time) []DataPoint {
	query := `
		SELECT
			COALESCE(SUM(sent_count), 0) as sent,
			COALESCE(SUM(delivered_count), 0) as delivered,
			COALESCE(SUM(read_count), 0) as read_count,
			COALESCE(SUM(failed_count), 0) as failed
		FROM bulk_message_campaigns
		WHERE organization_id = ? AND created_at >= ? AND created_at <= ?
	`

	args := []any{orgID, start, end}
	query, args = appendFilterSQL("campaigns", query, args, filters)

	type CampaignCounts struct {
		Sent      int64
		Delivered int64
		ReadCount int64 `gorm:"column:read_count"`
		Failed    int64
	}

	var counts CampaignCounts
	a.DB.Raw(query, args...).Scan(&counts)

	return []DataPoint{
		{Label: "sent", Value: float64(counts.Sent)},
		{Label: "delivered", Value: float64(counts.Delivered)},
		{Label: "read", Value: float64(counts.ReadCount)},
		{Label: "failed", Value: float64(counts.Failed)},
	}
}

// getGroupedTimeSeriesData returns time-series data grouped by a field (for line charts with group_by)
func (a *App) getGroupedTimeSeriesData(orgID uuid.UUID, widget models.Widget, filters []FilterInput, start, end time.Time) GroupedSeriesData {
	result := GroupedSeriesData{
		Labels:   make([]string, 0),
		Datasets: make([]GroupedSeriesDataset, 0),
	}

	// Special case: campaigns grouped by message_status over time
	if widget.DataSource == "campaigns" && widget.GroupByField == "message_status" {
		return a.getCampaignMessageStatusTimeSeries(orgID, filters, start, end)
	}

	tableName, dateField, ok := resolveDataSourceTable(widget.DataSource)
	if !ok {
		return result
	}

	query := fmt.Sprintf(`
		SELECT DATE_TRUNC('day', %s) as date, %s as group_value, COUNT(*) as count
		FROM %s
		WHERE organization_id = ? AND %s >= ? AND %s <= ?
	`, dateField, widget.GroupByField, tableName, dateField, dateField)

	args := []any{orgID, start, end}
	query, args = appendFilterSQL(widget.DataSource, query, args, filters)

	query += fmt.Sprintf(" GROUP BY DATE_TRUNC('day', %s), %s ORDER BY date ASC", dateField, widget.GroupByField)

	type GroupedRow struct {
		Date       time.Time
		GroupValue string
		Count      int64
	}

	var rows []GroupedRow
	a.DB.Raw(query, args...).Scan(&rows)

	// Collect unique dates and groups
	dateSet := make(map[string]bool)
	groupSet := make(map[string]bool)
	dateOrder := make([]string, 0)
	groupOrder := make([]string, 0)

	for _, row := range rows {
		dateLabel := row.Date.Format("Jan 02")
		if !dateSet[dateLabel] {
			dateSet[dateLabel] = true
			dateOrder = append(dateOrder, dateLabel)
		}
		gv := row.GroupValue
		if gv == "" {
			gv = "(empty)"
		}
		if !groupSet[gv] {
			groupSet[gv] = true
			groupOrder = append(groupOrder, gv)
		}
	}

	result.Labels = dateOrder

	// Build a lookup: group → date → count
	lookup := make(map[string]map[string]float64)
	for _, row := range rows {
		gv := row.GroupValue
		if gv == "" {
			gv = "(empty)"
		}
		dateLabel := row.Date.Format("Jan 02")
		if lookup[gv] == nil {
			lookup[gv] = make(map[string]float64)
		}
		lookup[gv][dateLabel] = float64(row.Count)
	}

	// Build datasets. The series name gets the same treatment as an axis label:
	// a legend of UUIDs is no more readable than an axis of them.
	names := a.resolveGroupLabels(orgID, widget.GroupByField, groupOrder)
	for _, group := range groupOrder {
		data := make([]float64, len(dateOrder))
		for i, dateLabel := range dateOrder {
			data[i] = lookup[group][dateLabel]
		}
		label := group
		if name, ok := names[label]; ok {
			label = name
		}
		result.Datasets = append(result.Datasets, GroupedSeriesDataset{
			Label: label,
			Data:  data,
		})
	}

	return result
}

// getCampaignMessageStatusTimeSeries returns daily sent/delivered/read/failed from campaign counters over time
func (a *App) getCampaignMessageStatusTimeSeries(orgID uuid.UUID, filters []FilterInput, start, end time.Time) GroupedSeriesData {
	result := GroupedSeriesData{
		Labels:   make([]string, 0),
		Datasets: make([]GroupedSeriesDataset, 0),
	}

	query := `
		SELECT DATE_TRUNC('day', created_at) as date,
			COALESCE(SUM(sent_count), 0) as sent,
			COALESCE(SUM(delivered_count), 0) as delivered,
			COALESCE(SUM(read_count), 0) as read_count,
			COALESCE(SUM(failed_count), 0) as failed
		FROM bulk_message_campaigns
		WHERE organization_id = ? AND created_at >= ? AND created_at <= ?
	`

	args := []any{orgID, start, end}
	query, args = appendFilterSQL("campaigns", query, args, filters)

	query += " GROUP BY DATE_TRUNC('day', created_at) ORDER BY date ASC"

	type DailyCampaignCounts struct {
		Date      time.Time
		Sent      int64
		Delivered int64
		ReadCount int64 `gorm:"column:read_count"`
		Failed    int64
	}

	var rows []DailyCampaignCounts
	a.DB.Raw(query, args...).Scan(&rows)

	labels := make([]string, len(rows))
	sentData := make([]float64, len(rows))
	deliveredData := make([]float64, len(rows))
	readData := make([]float64, len(rows))
	failedData := make([]float64, len(rows))

	for i, row := range rows {
		labels[i] = row.Date.Format("Jan 02")
		sentData[i] = float64(row.Sent)
		deliveredData[i] = float64(row.Delivered)
		readData[i] = float64(row.ReadCount)
		failedData[i] = float64(row.Failed)
	}

	result.Labels = labels
	result.Datasets = []GroupedSeriesDataset{
		{Label: "sent", Data: sentData},
		{Label: "delivered", Data: deliveredData},
		{Label: "read", Data: readData},
		{Label: "failed", Data: failedData},
	}

	return result
}

// applyFilter chains a single user-supplied filter onto a GORM query. Skips
// filters whose field isn't in the data-source whitelist — that's the SQL
// injection guard. The query is unchanged in that case.
func applyFilter(dataSource string, query *gorm.DB, filter FilterInput) *gorm.DB {
	condition, values, ok := buildFilterSQL(dataSource, filter)
	if !ok {
		return query
	}
	return query.Where(condition, values...)
}

// buildFilterSQL turns a user-supplied filter into a parameterized SQL
// fragment. The value is always parameterized (`?`); the column name is
// interpolated raw, which is why we whitelist the field against
// allowedFilterFields[dataSource]. Returns ok=false (no condition, nil
// value) for any field that isn't in the whitelist for this data source.
func buildFilterSQL(dataSource string, filter FilterInput) (string, []any, bool) {
	if dataSource == "contacts" {
		if compiled, ok := legacyContactFilter(filter); ok {
			return compiled.SQL, compiled.Args, true
		}
	}
	if !allowedFilterFields[dataSource][filter.Field] {
		return "", nil, false
	}
	field := filter.Field
	value := filter.Value

	switch filter.Operator {
	case "equals":
		return fmt.Sprintf("%s = ?", field), []any{value}, true
	case "not_equals":
		return fmt.Sprintf("%s != ?", field), []any{value}, true
	case "contains":
		return fmt.Sprintf("%s ILIKE ?", field), []any{"%" + value + "%"}, true
	case "gt":
		return fmt.Sprintf("%s > ?", field), []any{value}, true
	case "lt":
		return fmt.Sprintf("%s < ?", field), []any{value}, true
	case "gte":
		return fmt.Sprintf("%s >= ?", field), []any{value}, true
	case "lte":
		return fmt.Sprintf("%s <= ?", field), []any{value}, true
	default:
		return fmt.Sprintf("%s = ?", field), []any{value}, true
	}
}

// coreContactRegistry holds the built-in contact fields, which are the same
// for every organization; a saved legacy filter only ever names those.
var coreContactRegistry = contactquery.NewRegistry()

// legacyContactFilter compiles a filter saved by the original widget builder
// on the contacts source through contactquery, the language segments use
// (review DUP-09).
//
// The old builder wrote {field, operator, value} rows and interpolated the
// field as a column. "whatsapp_account" is not a column on contacts (GORM
// names it whats_app_account), so that filter failed and the widget read
// zero. Going through the registry fixes the column and keeps the operator
// semantics identical to a segment's. Fields the registry does not know, such
// as is_read, keep the column-allowlist path.
func legacyContactFilter(f FilterInput) (contactquery.Compiled, bool) {
	var node contactquery.Node
	negate := f.Operator == "not_equals"
	if f.Operator != "equals" && f.Operator != "not_equals" && f.Operator != "" {
		return contactquery.Compiled{}, false
	}
	switch f.Field {
	case "whatsapp_account":
		op := contactquery.OpIn
		if negate {
			op = contactquery.OpNotIn
		}
		node = contactquery.Node{Field: "whatsapp_account", Operator: op, Value: []any{f.Value}}
	case "assigned_user_id":
		op := contactquery.OpIs
		if negate {
			op = contactquery.OpIsNot
		}
		node = contactquery.Node{Field: "assigned_user_id", Operator: op, Value: f.Value}
	default:
		return contactquery.Compiled{}, false
	}
	compiled, err := contactquery.Compile(coreContactRegistry, contactquery.Viewer{Location: time.UTC}, node)
	if err != nil || compiled.SQL == "" {
		return contactquery.Compiled{}, false
	}
	return compiled, true
}

// tableQuerySQL maps each data source to its SELECT + WHERE clause and ORDER BY suffix.
// Each query must select: id, label, sub_label, status, direction, created_at
// and use positional args: $1=orgID, $2=start, $3=end.
var tableQuerySQL = map[string]struct{ base, orderBy string }{
	"messages": {
		base: `SELECT m.id, COALESCE(c.profile_name, c.phone_number) as label,
			LEFT(m.content, 80) as sub_label, m.status, m.direction, m.created_at
			FROM messages m LEFT JOIN contacts c ON c.id = m.contact_id
			WHERE m.organization_id = ? AND m.created_at >= ? AND m.created_at <= ?`,
		orderBy: " ORDER BY m.created_at DESC LIMIT 10",
	},
	"contacts": {
		base: `SELECT id, COALESCE(profile_name, phone_number) as label,
			phone_number as sub_label, '' as status, '' as direction, last_message_at as created_at
			FROM contacts
			WHERE organization_id = ? AND last_message_at >= ? AND last_message_at <= ?`,
		orderBy: " ORDER BY last_message_at DESC LIMIT 10",
	},
	"campaigns": {
		base: `SELECT id, name as label, status as sub_label, status, '' as direction, created_at
			FROM bulk_message_campaigns
			WHERE organization_id = ? AND created_at >= ? AND created_at <= ?`,
		orderBy: " ORDER BY created_at DESC LIMIT 10",
	},
	"transfers": {
		base: `SELECT t.id, COALESCE(c.profile_name, c.phone_number) as label,
			t.source as sub_label, t.status, '' as direction, t.transferred_at as created_at
			FROM agent_transfers t LEFT JOIN contacts c ON c.id = t.contact_id
			WHERE t.organization_id = ? AND t.transferred_at >= ? AND t.transferred_at <= ?`,
		orderBy: " ORDER BY t.transferred_at DESC LIMIT 10",
	},
	"sessions": {
		base: `SELECT s.id, COALESCE(c.profile_name, c.phone_number) as label,
			s.status as sub_label, s.status, '' as direction, s.created_at
			FROM chatbot_sessions s LEFT JOIN contacts c ON c.id = s.contact_id
			WHERE s.organization_id = ? AND s.created_at >= ? AND s.created_at <= ?`,
		orderBy: " ORDER BY s.created_at DESC LIMIT 10",
	},
}

// getTableRows returns the last 10 rows for a table widget based on the data source.
func (a *App) getTableRows(orgID uuid.UUID, widget models.Widget, filters []FilterInput, periodStart, periodEnd time.Time) []TableRow {
	sql, ok := tableQuerySQL[widget.DataSource]
	if !ok {
		return nil
	}

	query := sql.base
	args := []any{orgID, periodStart, periodEnd}
	query, args = appendFilterSQL(widget.DataSource, query, args, filters)
	query += sql.orderBy

	type row struct {
		ID        string
		Label     string
		SubLabel  string `gorm:"column:sub_label"`
		Status    string
		Direction string
		CreatedAt time.Time
	}
	var results []row
	a.DB.Raw(query, args...).Scan(&results)

	// Phone masking applies here too (plan 10, X8). Every contact-derived
	// source labels its rows COALESCE(profile_name, phone_number), so a contact
	// who never set a WhatsApp profile name is labelled with their raw number —
	// the dashboard would show what the inbox is configured to hide.
	maskPhones := a.ShouldMaskPhoneNumbers(orgID)
	// Only the contacts source puts a phone number in the second column; the
	// others carry message previews, statuses and transfer sources.
	subLabelIsPhone := widget.DataSource == "contacts"

	tableRows := make([]TableRow, len(results))
	for i, r := range results {
		label, subLabel := r.Label, r.SubLabel
		if maskPhones {
			if subLabelIsPhone {
				label, subLabel = a.MaskContactFields(orgID, label, subLabel)
			} else {
				label, _ = a.MaskContactFields(orgID, label, "")
			}
		}
		tableRows[i] = TableRow{
			ID:        r.ID,
			Label:     label,
			SubLabel:  subLabel,
			Status:    r.Status,
			Direction: r.Direction,
			CreatedAt: r.CreatedAt.Format(time.RFC3339),
		}
	}
	return tableRows
}

// queryCRMSource counts rows for the CRM data sources (plan 09).
//
// Tasks, deals and conversations are ordinary counts over one table, so they do
// not need a bespoke query per source the way messages and campaigns do — the
// table and the timestamp a period is measured against are the only things that
// differ.
func (a *App) queryCRMSource(orgID uuid.UUID, widget models.Widget, filters []FilterInput, start, end time.Time) float64 {
	spec, ok := crmWidgetTables[widget.DataSource]
	if !ok {
		return 0
	}

	query := a.DB.Table(spec.Table).
		Where("organization_id = ?", orgID).
		Where(spec.TimeColumn+" >= ? AND "+spec.TimeColumn+" <= ?", start, end)

	// Soft-deleted rows are not part of any count; the raw table bypasses
	// GORM's default scope.
	query = query.Where("deleted_at IS NULL")

	for _, f := range filters {
		query = applyFilter(widget.DataSource, query, f)
	}

	// Only deals carry an amount worth summing; count is the metric everywhere
	// else, and summing a task would mean nothing.
	if widget.Metric == "sum" && widget.DataSource == "deals" {
		var total float64
		query.Select("COALESCE(SUM(value), 0)").Scan(&total)
		return total
	}

	var count int64
	query.Count(&count)
	return float64(count)
}

// widgetFunnelData serves a funnel widget from the report that already computes
// it, so a pinned card and the report page cannot disagree (plan 09).
//
// config.funnel selects which: "lifecycle" (the default) or "pipeline".
func (a *App) widgetFunnelData(orgID uuid.UUID, widget models.Widget, start, end time.Time) []DataPoint {
	viewer := reports.Viewer{OrgID: orgID, SeesEveryone: true}
	period := a.widgetReportRange(orgID, start, end)

	kind, _ := widget.Config["funnel"].(string)
	if kind == "pipeline" {
		pipelineID, err := a.defaultPipelineID(orgID)
		if err != nil {
			return nil
		}
		result, err := a.Reports().PipelineFunnel(context.Background(), viewer, period, pipelineID)
		if err != nil {
			a.Log.Error("widget pipeline funnel", "error", err, "widget", widget.ID)
			return nil
		}
		out := make([]DataPoint, 0, len(result.Steps))
		for _, step := range result.Steps {
			out = append(out, DataPoint{Label: step.Label, Value: float64(step.Reached)})
		}
		return out
	}

	result, err := a.Reports().LifecycleFunnel(context.Background(), viewer, period)
	if err != nil {
		a.Log.Error("widget lifecycle funnel", "error", err, "widget", widget.ID)
		return nil
	}
	out := make([]DataPoint, 0, len(result.Steps))
	for _, step := range result.Steps {
		out = append(out, DataPoint{Label: step.Label, Value: float64(step.Reached)})
	}
	return out
}

// widgetLeaderboardData serves a ranked list of agents (plan 09).
//
// config.leaderboard picks the measure: "tasks_completed" (the default),
// "tasks_open" or "tasks_overdue".
func (a *App) widgetLeaderboardData(orgID uuid.UUID, widget models.Widget, start, end time.Time) []DataPoint {
	viewer := reports.Viewer{OrgID: orgID, SeesEveryone: true}
	period := a.widgetReportRange(orgID, start, end)

	result, err := a.Reports().TasksByAgent(context.Background(), viewer, period, nil, "")
	if err != nil {
		a.Log.Error("widget leaderboard", "error", err, "widget", widget.ID)
		return nil
	}

	measure, _ := widget.Config["leaderboard"].(string)
	out := make([]DataPoint, 0, len(result.Rows))
	for _, row := range result.Rows {
		var value float64
		switch measure {
		case "tasks_open":
			value = float64(row.Open)
		case "tasks_overdue":
			value = float64(row.Overdue)
		default:
			value = float64(row.Completed)
		}
		out = append(out, DataPoint{Label: row.Name, Value: value})
	}

	// Ranked, because a leaderboard that is not ordered is a list.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Value > out[j].Value })
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

// defaultPipelineID returns the organization's default pipeline.
func (a *App) defaultPipelineID(orgID uuid.UUID) (uuid.UUID, error) {
	var pipeline models.Pipeline
	err := a.DB.Where("organization_id = ?", orgID).
		Order("is_default DESC, position").First(&pipeline).Error
	return pipeline.ID, err
}

// widgetReportRange builds a report range for a widget's period.
//
// Constructed through NewRange rather than as a literal: the range carries the
// organization's timezone and a bucket interval, and a zero Location makes the
// day boundaries the reports group on meaningless.
func (a *App) widgetReportRange(orgID uuid.UUID, start, end time.Time) reports.Range {
	from, to := start, end
	return reports.NewRange(&from, &to, string(reports.Day), a.OrgLocation(orgID))
}
