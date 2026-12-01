package handlers

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/customfields"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/internal/utils"
	"github.com/valyala/fasthttp"
	"github.com/zerodha/fastglue"
	"gorm.io/gorm"
)

// ExportConfig defines allowed tables and their exportable columns
type ExportConfig struct {
	Model           any
	Resource        string // For permission check
	AllowedColumns  []string
	DefaultColumns  []string
	ColumnLabels    map[string]string // Column name -> CSV header label
	ColumnTransform map[string]func(any) string
}

// ImportConfig defines allowed tables and their importable columns
type ImportConfig struct {
	Model           any
	Resource        string // For permission check
	RequiredColumns []string
	OptionalColumns []string
	ColumnTransform map[string]func(string) (any, error)
	UniqueColumn    string // Column to check for duplicates (e.g., "phone_number")
	BeforeCreate    func(db *gorm.DB, orgID uuid.UUID, record map[string]any) error
}

// Supported export/import configurations
var exportConfigs = map[string]ExportConfig{
	"contacts": {
		Model:    &models.Contact{},
		Resource: "contacts",
		AllowedColumns: []string{
			"phone_number", "profile_name", "whats_app_account", "tags",
			"assigned_user_id", "last_message_at", "created_at", "updated_at",
		},
		DefaultColumns: []string{"phone_number", "profile_name", "tags"},
		ColumnLabels: map[string]string{
			"phone_number":      "Phone Number",
			"profile_name":      "Name",
			"whats_app_account": "WhatsApp Account",
			"tags":              "Tags",
			"assigned_user_id":  "Assigned User ID",
			"last_message_at":   "Last Message At",
			"created_at":        "Created At",
			"updated_at":        "Updated At",
		},
		ColumnTransform: map[string]func(any) string{
			"tags": func(v any) string {
				if v == nil {
					return ""
				}
				if tags, ok := v.(models.JSONBArray); ok {
					var tagStrs []string
					for _, t := range tags {
						if s, ok := t.(string); ok {
							tagStrs = append(tagStrs, s)
						}
					}
					return strings.Join(tagStrs, ",")
				}
				return ""
			},
			"last_message_at": func(v any) string {
				if v == nil {
					return ""
				}
				if t, ok := v.(*time.Time); ok && t != nil {
					return t.Format(time.RFC3339)
				}
				return ""
			},
			"created_at": func(v any) string {
				if t, ok := v.(time.Time); ok {
					return t.Format(time.RFC3339)
				}
				return ""
			},
			"updated_at": func(v any) string {
				if t, ok := v.(time.Time); ok {
					return t.Format(time.RFC3339)
				}
				return ""
			},
			"assigned_user_id": func(v any) string {
				if v == nil {
					return ""
				}
				if id, ok := v.(*uuid.UUID); ok && id != nil {
					return id.String()
				}
				return ""
			},
		},
	},
	"tags": {
		Model:          &models.Tag{},
		Resource:       "tags",
		AllowedColumns: []string{"name", "color", "description", "created_at"},
		DefaultColumns: []string{"name", "color", "description"},
		ColumnLabels: map[string]string{
			"name":        "Name",
			"color":       "Color",
			"description": "Description",
			"created_at":  "Created At",
		},
	},
}

var importConfigs = map[string]ImportConfig{
	"contacts": {
		Model:           &models.Contact{},
		Resource:        "contacts",
		RequiredColumns: []string{"phone_number"},
		OptionalColumns: []string{"profile_name", "whats_app_account", "tags", "assigned_user_id"},
		UniqueColumn:    "phone_number",
		ColumnTransform: map[string]func(string) (any, error){
			"phone_number": func(s string) (any, error) {
				// Normalize phone number - remove + prefix
				phone := strings.TrimSpace(s)
				if len(phone) > 0 && phone[0] == '+' {
					phone = phone[1:]
				}
				if phone == "" {
					return nil, fmt.Errorf("phone number is required")
				}
				return phone, nil
			},
			"assigned_user_id": func(s string) (any, error) {
				s = strings.TrimSpace(s)
				if s == "" {
					return nil, nil
				}
				parsed, err := uuid.Parse(s)
				if err != nil {
					return nil, fmt.Errorf("invalid user ID: %s", s)
				}
				return &parsed, nil
			},
			"tags": func(s string) (any, error) {
				if s == "" {
					return nil, nil
				}
				parts := strings.Split(s, ",")
				tags := make(models.JSONBArray, 0, len(parts))
				for _, p := range parts {
					p = strings.TrimSpace(p)
					if p != "" {
						tags = append(tags, p)
					}
				}
				return tags, nil
			},
		},
	},
	"tags": {
		Model:           &models.Tag{},
		Resource:        "tags",
		RequiredColumns: []string{"name"},
		OptionalColumns: []string{"color", "description"},
		UniqueColumn:    "name",
	},
}

// ExportRequest represents an export request
type ExportRequest struct {
	Table   string            `json:"table"`
	Columns []string          `json:"columns"`
	Filters map[string]string `json:"filters"`
	Format  string            `json:"format"` // csv (default), json

	// SegmentID narrows a contacts export to one saved segment (plan 05).
	//
	// A segment is the audience an organization has already defined; exporting
	// it should not mean rebuilding the same filter by hand in a second place
	// and hoping the two agree.
	SegmentID string `json:"segment_id"`
}

// ExportData handles generic data export
func (a *App) ExportData(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	var req ExportRequest
	if err := json.Unmarshal(r.RequestCtx.PostBody(), &req); err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
	}

	config, ok := exportConfigs[req.Table]
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid table", nil, "")
	}
	if !a.HasPermission(userID, config.Resource, models.ActionExport, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You do not have permission to export "+req.Table, nil, "")
	}

	return a.exportData(r, orgID, userID, req, config)
}

// ExportSegment exports the contacts of one saved segment (plan 05).
//
// It is the same export, aimed by the segment rather than by whatever filters
// the caller reassembles: the audience an organization defined once is the
// audience that leaves the product.
func (a *App) ExportSegment(r *fastglue.Request) error {
	orgID, userID, err := a.requireAuth(r, models.ResourceSegments, models.ActionRead)
	if err != nil {
		return err
	}
	segment, err := a.segmentFor(r, orgID, userID)
	if err != nil {
		return nil
	}

	var req ExportRequest
	if body := r.RequestCtx.PostBody(); len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid request body", nil, "")
		}
	}
	req.Table = "contacts"
	req.SegmentID = segment.ID.String()

	// Reading a segment is not the same as taking its contents out of the
	// product, so the contacts export permission is required as well.
	if !a.HasPermission(userID, models.ResourceContacts, models.ActionExport, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You do not have permission to export contacts", nil, "")
	}

	return a.exportData(r, orgID, userID, req, exportConfigs["contacts"])
}

// exportData writes the CSV for a request whose table and permission the
// caller has already checked.
func (a *App) exportData(r *fastglue.Request, orgID, userID uuid.UUID,
	req ExportRequest, config ExportConfig) error {

	// Validate and set columns
	columns := req.Columns
	if len(columns) == 0 {
		columns = config.DefaultColumns
	}

	// Custom field columns are namespaced, so a field called "tags" cannot
	// shadow the built-in column of the same name.
	fieldLabels := map[string]string{}
	for _, def := range a.exportableContactFields(req.Table, orgID) {
		fieldLabels[def.Key] = def.Label
	}

	// Validate columns against allowed set
	allowedSet := make(map[string]bool)
	for _, col := range config.AllowedColumns {
		allowedSet[col] = true
	}
	requestedCols := make(map[string]bool, len(columns))
	fieldCols := make([]string, 0, len(columns))
	for _, col := range columns {
		if key, isField := strings.CutPrefix(col, customfields.FieldKeyPrefix); isField {
			if _, known := fieldLabels[key]; !known {
				return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
					fmt.Sprintf("Field '%s' is not a field on this organization's contacts", key), nil, "")
			}
			fieldCols = append(fieldCols, key)
			continue
		}
		if !allowedSet[col] {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, fmt.Sprintf("Column '%s' is not allowed for export", col), nil, "")
		}
		requestedCols[col] = true
	}

	// Build query
	query := a.DB.Model(config.Model).Where("organization_id = ?", orgID)

	// A contacts export is scoped to what the viewer may see whether or not a
	// segment narrows it (review SEC-15). Leaving out segment_id used to
	// export every contact in the organization.
	if req.Table == "contacts" {
		query = a.scopeAssignedContact(query, userID, orgID)
	}

	if req.SegmentID != "" {
		if req.Table != "contacts" {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest,
				"A segment can only narrow a contacts export", nil, "")
		}
		segmentID, parseErr := uuid.Parse(req.SegmentID)
		if parseErr != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid segment id", nil, "")
		}
		registry, regErr := a.contactRegistry(orgID)
		if regErr != nil {
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to load contact fields", nil, "")
		}
		// The viewer's own scope applies, as it does when they browse the
		// segment: an export must not be a way around the contacts an agent
		// cannot see in the list.
		members, memberErr := a.Segments().Apply(context.Background(),
			a.DB.Model(&models.Contact{}).Select("contacts.id"),
			registry, a.contactViewer(orgID, userID), segmentID)
		if memberErr != nil {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, memberErr.Error(), nil, "")
		}
		query = query.Where("id IN (?)", members)
	}

	// Apply filters
	if search, ok := req.Filters["search"]; ok && search != "" {
		searchPattern := "%" + search + "%"
		switch req.Table {
		case "contacts":
			// Use ILIKE for case-insensitive search on profile_name
			query = query.Where("phone_number LIKE ? OR profile_name ILIKE ?", searchPattern, searchPattern)
		case "tags":
			query = query.Where("name ILIKE ? OR description ILIKE ?", searchPattern, searchPattern)
		}
	}

	if tags, ok := req.Filters["tags"]; ok && tags != "" {
		tagList := strings.Split(tags, ",")
		conditions := make([]string, 0, len(tagList))
		args := make([]any, 0, len(tagList))
		for _, tag := range tagList {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				// Use proper JSONB containment with explicit cast
				conditions = append(conditions, "tags @> ?::jsonb")
				tagJSON, _ := json.Marshal([]string{tag})
				args = append(args, string(tagJSON))
			}
		}
		if len(conditions) > 0 {
			query = query.Where("("+strings.Join(conditions, " OR ")+")", args...)
		}
	}

	// Select only needed columns plus id for scoping.
	// Build the list from server-controlled AllowedColumns to prevent SQL injection.
	// This ensures only server-defined strings are passed to GORM, not user input.
	safeColumns := make([]string, 0, len(columns))
	for _, col := range config.AllowedColumns {
		if requestedCols[col] {
			safeColumns = append(safeColumns, col)
		}
	}
	selectCols := append([]string{"id"}, safeColumns...)
	query = query.Select(selectCols)

	// Execute query
	rows, err := query.Rows()
	if err != nil {
		a.Log.Error("Failed to export data", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, "Failed to export data", nil, "")
	}
	defer rows.Close() //nolint:errcheck

	// Build CSV
	var buf strings.Builder
	writer := csv.NewWriter(&buf)

	// Write header using safe (server-controlled) column names
	header := make([]string, len(safeColumns))
	for i, col := range safeColumns {
		if label, ok := config.ColumnLabels[col]; ok {
			header[i] = label
		} else {
			header[i] = col
		}
	}
	for _, key := range fieldCols {
		header = append(header, fieldLabels[key])
	}
	_ = writer.Write(header)

	// Field values are fetched once for the whole export rather than per row,
	// so adding fields to an export does not turn it into an N+1.
	exportedIDs := make([]uuid.UUID, 0)
	buffered := make([][]string, 0)

	// Write rows
	for rows.Next() {
		// Create a slice of any to scan into
		values := make([]any, len(selectCols))
		valuePtrs := make([]any, len(selectCols))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			continue
		}

		// Convert to CSV row (skip id column which is at index 0)
		csvRow := make([]string, len(safeColumns))
		for i, col := range safeColumns {
			val := values[i+1] // +1 to skip id

			// Apply transform if available
			if transform, ok := config.ColumnTransform[col]; ok {
				csvRow[i] = transform(val)
			} else {
				csvRow[i] = formatExportValue(val)
			}
		}
		// Apply phone masking for contacts export
		if req.Table == "contacts" && a.ShouldMaskPhoneNumbers(orgID) {
			for i, col := range safeColumns {
				switch col {
				case "phone_number":
					csvRow[i] = utils.MaskPhoneNumber(csvRow[i])
				case "profile_name":
					csvRow[i] = utils.MaskIfPhoneNumber(csvRow[i])
				}
			}
		}

		// Escape CSV injection: prefix dangerous first chars with a single quote
		// Only escape '=' and '@' which trigger formulas. '+' and '-' are skipped
		// because they appear in legitimate data (phone numbers, negative values).
		for j, cell := range csvRow {
			if len(cell) > 0 && (cell[0] == '=' || cell[0] == '@') {
				csvRow[j] = "'" + cell
			}
		}
		if len(fieldCols) == 0 {
			_ = writer.Write(csvRow)
			continue
		}
		// The driver hands a uuid column back as a value, bytes or a string
		// depending on the column type, so all three are read. A row whose id
		// cannot be read still exports — without its field values rather than
		// not at all.
		exportedIDs = append(exportedIDs, scanUUID(values[0]))
		buffered = append(buffered, csvRow)
	}

	if len(fieldCols) > 0 {
		byContact, err := customfields.New(a.DB).ValuesFor(context.Background(), orgID,
			exportedIDs, models.FieldEntityContact)
		if err != nil {
			a.Log.Error("Failed to load field values for export", "error", err, "org_id", orgID)
			byContact = nil
		}
		for i, csvRow := range buffered {
			var values map[string]any
			if i < len(exportedIDs) {
				values = byContact[exportedIDs[i]]
			}
			for _, key := range fieldCols {
				csvRow = append(csvRow, formatExportValue(values[key]))
			}
			_ = writer.Write(csvRow)
		}
	}

	writer.Flush()

	// Set response headers for CSV download
	filename := fmt.Sprintf("%s_export_%s.csv", req.Table, time.Now().Format("20060102_150405"))
	r.RequestCtx.Response.Header.Set("Content-Type", "text/csv")
	r.RequestCtx.Response.Header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	r.RequestCtx.SetBody([]byte(buf.String()))

	return nil
}

// ImportDataRequest represents an import request metadata
type ImportDataRequest struct {
	Table         string            `json:"table"`
	ColumnMapping map[string]string `json:"column_mapping"` // CSV header -> DB column
	UpdateOnDup   bool              `json:"update_on_duplicate"`
}

// ImportData handles generic data import
func (a *App) ImportData(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	// Parse multipart form
	form, err := r.RequestCtx.MultipartForm()
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid multipart form", nil, "")
	}

	// Get table name
	tableValues := form.Value["table"]
	if len(tableValues) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "table is required", nil, "")
	}
	tableName := tableValues[0]

	// Get import config
	config, ok := importConfigs[tableName]
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid table", nil, "")
	}

	// Check permission
	if !a.HasPermission(userID, config.Resource, models.ActionImport, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You do not have permission to import "+tableName, nil, "")
	}

	// What to do with a row that names somebody the organization already has
	// (plan 06). The older update_on_duplicate boolean is still honoured, so a
	// client that has not been updated keeps working — it said "update", and
	// its absence said "skip", which is exactly two of the three answers.
	importOpts := ContactImportOpts{OnMatch: OnMatchSkip}
	if onMatchValues := form.Value["on_match"]; len(onMatchValues) > 0 {
		importOpts.OnMatch = onMatchValues[0]
	} else if updateValues := form.Value["update_on_duplicate"]; len(updateValues) > 0 &&
		updateValues[0] == "true" {
		importOpts.OnMatch = OnMatchUpdate
	}
	updateOnDup := importOpts.onMatch() == OnMatchUpdate

	// Get column mapping (optional)
	columnMapping := make(map[string]string)
	if mappingValues := form.Value["column_mapping"]; len(mappingValues) > 0 {
		_ = json.Unmarshal([]byte(mappingValues[0]), &columnMapping)
	}

	// Get CSV file
	files := form.File["file"]
	if len(files) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "file is required", nil, "")
	}
	fileHeader := files[0]

	file, err := fileHeader.Open()
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Failed to read file", nil, "")
	}
	defer file.Close() //nolint:errcheck

	// Limit CSV file size to 10MB
	const maxCSVSize = 10 << 20
	limitedReader := io.LimitReader(file, maxCSVSize+1)

	// Contacts have their own importer (plan 01, S2). The reflection importer
	// matched on the exact phone string, so "+923…" and "923…" produced two
	// contacts, and a row colliding with a soft-deleted contact failed the
	// whole file with a unique-constraint error. It also had no idea custom
	// fields existed. It stays for the simple tables.
	if tableName == "contacts" {
		return a.importContacts(r, orgID, userID, limitedReader, columnMapping, importOpts)
	}

	// Parse CSV
	reader := csv.NewReader(limitedReader)

	// Read header
	header, err := reader.Read()
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Failed to read CSV header", nil, "")
	}

	// Build column index mapping
	colIndex := make(map[string]int)
	for i, h := range header {
		h = strings.TrimSpace(h)
		// Apply column mapping if provided
		if mapped, ok := columnMapping[h]; ok {
			colIndex[mapped] = i
		} else {
			// Try to match by lowercase
			colIndex[strings.ToLower(h)] = i
		}
	}

	// Validate required columns exist
	for _, reqCol := range config.RequiredColumns {
		found := false
		for col := range colIndex {
			if strings.EqualFold(col, reqCol) || strings.EqualFold(col, strings.ReplaceAll(reqCol, "_", " ")) {
				found = true
				break
			}
		}
		if !found {
			return r.SendErrorEnvelope(fasthttp.StatusBadRequest, fmt.Sprintf("Required column '%s' not found in CSV", reqCol), nil, "")
		}
	}

	// Normalize column index keys
	normalizedIndex := make(map[string]int)
	for col, idx := range colIndex {
		// Match against allowed columns
		for _, allowed := range append(config.RequiredColumns, config.OptionalColumns...) {
			if strings.EqualFold(col, allowed) ||
				strings.EqualFold(col, strings.ReplaceAll(allowed, "_", " ")) ||
				strings.EqualFold(col, config.getColumnLabel(allowed)) {
				normalizedIndex[allowed] = idx
				break
			}
		}
	}

	// Process rows (limit to 10,000)
	const maxImportRows = 10000
	var created, updated, skipped, errors int
	var errorMessages []string

	rowNum := 1
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		rowNum++
		if rowNum > maxImportRows+1 { // +1 for header row
			errorMessages = append(errorMessages, fmt.Sprintf("Import limited to %d rows", maxImportRows))
			break
		}
		if err != nil {
			errors++
			errorMessages = append(errorMessages, fmt.Sprintf("Row %d: failed to parse", rowNum))
			continue
		}

		// Build record map
		recordMap := make(map[string]any)
		recordMap["organization_id"] = orgID

		hasError := false
		for col, idx := range normalizedIndex {
			if idx >= len(record) {
				continue
			}
			val := strings.TrimSpace(record[idx])

			// Validate field length
			if len(val) > 10000 {
				hasError = true
				errorMessages = append(errorMessages, fmt.Sprintf("Row %d: %s exceeds max length", rowNum, col))
				break
			}

			// Apply transform if available
			if transform, ok := config.ColumnTransform[col]; ok {
				transformed, err := transform(val)
				if err != nil {
					hasError = true
					errorMessages = append(errorMessages, fmt.Sprintf("Row %d: %s - %s", rowNum, col, err.Error()))
					break
				}
				if transformed != nil {
					recordMap[col] = transformed
				}
			} else if val != "" {
				recordMap[col] = val
			}
		}

		if hasError {
			errors++
			continue
		}

		// Check for required fields
		for _, reqCol := range config.RequiredColumns {
			if _, ok := recordMap[reqCol]; !ok {
				hasError = true
				errorMessages = append(errorMessages, fmt.Sprintf("Row %d: missing required field '%s'", rowNum, reqCol))
				break
			}
		}

		if hasError {
			errors++
			continue
		}

		// Check for duplicate based on unique column
		if config.UniqueColumn != "" {
			uniqueVal := recordMap[config.UniqueColumn]
			var existing any

			// Use reflection to create a new instance of the model type
			modelType := reflect.TypeOf(config.Model).Elem()
			existing = reflect.New(modelType).Interface()

			err := a.DB.Where("organization_id = ? AND "+config.UniqueColumn+" = ?", orgID, uniqueVal).First(existing).Error
			if err == nil {
				// Record exists
				if updateOnDup {
					// Update existing record
					delete(recordMap, "organization_id")
					delete(recordMap, config.UniqueColumn)
					if len(recordMap) > 0 {
						if err := a.DB.Model(existing).Updates(recordMap).Error; err != nil {
							errors++
							errorMessages = append(errorMessages, fmt.Sprintf("Row %d: failed to update", rowNum))
						} else {
							updated++
						}
					} else {
						skipped++
					}
				} else {
					skipped++
				}
				continue
			}
		}

		// Run BeforeCreate hook if defined
		if config.BeforeCreate != nil {
			if err := config.BeforeCreate(a.DB, orgID, recordMap); err != nil {
				errors++
				errorMessages = append(errorMessages, fmt.Sprintf("Row %d: %s", rowNum, err.Error()))
				continue
			}
		}

		// Create new record using model type
		recordMap["id"] = uuid.New()

		// Create instance of the model type and populate it via reflection
		modelType := reflect.TypeOf(config.Model).Elem()
		newRecordVal := reflect.New(modelType).Elem()

		// Populate struct fields from recordMap
		for key, val := range recordMap {
			// Convert snake_case to PascalCase for struct field names
			fieldName := snakeToPascal(key)
			field := newRecordVal.FieldByName(fieldName)
			if !field.IsValid() || !field.CanSet() {
				continue
			}

			// Set the value based on type
			if val != nil {
				valReflect := reflect.ValueOf(val)
				if valReflect.Type().AssignableTo(field.Type()) {
					field.Set(valReflect)
				} else if valReflect.Type().ConvertibleTo(field.Type()) {
					field.Set(valReflect.Convert(field.Type()))
				}
			}
		}

		// Use GORM to create the populated struct - this handles PostgreSQL properly
		newRecord := newRecordVal.Addr().Interface()
		if err := a.DB.Create(newRecord).Error; err != nil {
			errors++
			errorMessages = append(errorMessages, fmt.Sprintf("Row %d: failed to create - %s", rowNum, err.Error()))
			continue
		}
		created++
	}

	return r.SendEnvelope(map[string]any{
		"created":  created,
		"updated":  updated,
		"skipped":  skipped,
		"errors":   errors,
		"messages": errorMessages,
	})
}

// importContacts runs the dedicated contacts importer and answers in the shape
// the import dialog already reads.
func (a *App) importContacts(r *fastglue.Request, orgID, userID uuid.UUID,
	source io.Reader, columnMapping map[string]string, opts ContactImportOpts) error {

	body, err := io.ReadAll(source)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Failed to read file", nil, "")
	}

	// The importer matches on header names, so the dialog's mapping has to
	// land on the header before it sees the file.
	body, err = remapCSVHeader(body, columnMapping)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Failed to read CSV header", nil, "")
	}

	result, err := a.ImportContactsCSV(orgID, userID, bytes.NewReader(body), opts)
	if err != nil {
		a.Log.Error("Failed to import contacts", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, err.Error(), nil, "")
	}

	messages := make([]string, 0, len(result.Errors))
	for _, e := range result.Errors {
		if e.Phone != "" {
			messages = append(messages, fmt.Sprintf("Row %d (%s): %s", e.Line, e.Phone, e.Message))
			continue
		}
		messages = append(messages, fmt.Sprintf("Row %d: %s", e.Line, e.Message))
	}

	// An import is the change people come to the audit log to find: it can
	// touch thousands of records at once and "updated" on each of them says
	// nothing about where they came from (plan 10, 4.10).
	a.logAudit(orgID, userID, models.ResourceContacts, uuid.Nil, models.AuditActionImported, nil,
		map[string]any{
			"created":        result.Created,
			"updated":        result.Updated,
			"skipped":        result.Skipped,
			"merged_in_file": result.MergedInFile,
			"flagged":        result.Flagged,
			"on_match":       opts.onMatch(),
		})

	return r.SendEnvelope(map[string]any{
		"created":        result.Created,
		"updated":        result.Updated,
		"skipped":        result.Skipped,
		"merged_in_file": result.MergedInFile,
		"flagged":        result.Flagged,
		"errors":         len(result.Errors),
		"messages":       messages,
	})
}

// remapCSVHeader renames the header cells the dialog mapped, leaving every row
// untouched. An empty mapping returns the file as it came.
func remapCSVHeader(body []byte, columnMapping map[string]string) ([]byte, error) {
	if len(columnMapping) == 0 {
		return body, nil
	}

	reader := csv.NewReader(bytes.NewReader(body))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return body, nil
	}

	for i, cell := range records[0] {
		if mapped, ok := columnMapping[strings.TrimSpace(cell)]; ok {
			records[0][i] = mapped
		}
	}

	var out bytes.Buffer
	writer := csv.NewWriter(&out)
	if err := writer.WriteAll(records); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// GetExportConfig returns the export configuration for a table
func (a *App) GetExportConfig(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	tableName := r.RequestCtx.UserValue("table").(string)

	config, ok := exportConfigs[tableName]
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid table", nil, "")
	}

	// Check permission
	if !a.HasPermission(userID, config.Resource, models.ActionExport, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You do not have permission to export "+tableName, nil, "")
	}

	// Build column info
	columns := make([]map[string]string, len(config.AllowedColumns))
	for i, col := range config.AllowedColumns {
		label := col
		if l, ok := config.ColumnLabels[col]; ok {
			label = l
		}
		columns[i] = map[string]string{
			"key":   col,
			"label": label,
		}
	}

	// Custom fields are exportable too (plan 01): an export that silently drops
	// the fields an organization added is an export of somebody else's record.
	for _, field := range a.exportableContactFields(tableName, orgID) {
		columns = append(columns, map[string]string{
			"key":   customfields.FieldKeyPrefix + field.Key,
			"label": field.Label,
		})
	}

	return r.SendEnvelope(map[string]any{
		"table":           tableName,
		"columns":         columns,
		"default_columns": config.DefaultColumns,
	})
}

// exportableContactFields lists the organization's live custom fields, for the
// contacts export only. Archived fields are left out: their values are still
// readable on a record, but offering them as an export column would suggest
// they are still part of the shape of a contact.
func (a *App) exportableContactFields(tableName string, orgID uuid.UUID) []models.CustomFieldDefinition {
	if tableName != "contacts" {
		return nil
	}
	defs, err := customfields.New(a.DB).Definitions(context.Background(), orgID, models.FieldEntityContact)
	if err != nil {
		a.Log.Error("Failed to load contact fields for export", "error", err, "org_id", orgID)
		return nil
	}

	out := make([]models.CustomFieldDefinition, 0, len(defs))
	for _, def := range defs {
		if def.IsArchived() {
			continue
		}
		out = append(out, def)
	}
	return out
}

// scanUUID reads an id out of a raw scanned value.
func scanUUID(value any) uuid.UUID {
	switch v := value.(type) {
	case uuid.UUID:
		return v
	case []byte:
		if parsed, err := uuid.ParseBytes(v); err == nil {
			return parsed
		}
	case string:
		if parsed, err := uuid.Parse(v); err == nil {
			return parsed
		}
	}
	return uuid.Nil
}

// GetImportConfig returns the import configuration for a table
func (a *App) GetImportConfig(r *fastglue.Request) error {
	orgID, userID, err := a.getOrgAndUserID(r)
	if err != nil {
		return r.SendErrorEnvelope(fasthttp.StatusUnauthorized, "Unauthorized", nil, "")
	}

	tableName := r.RequestCtx.UserValue("table").(string)

	config, ok := importConfigs[tableName]
	if !ok {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, "Invalid table", nil, "")
	}

	// Check permission
	if !a.HasPermission(userID, config.Resource, models.ActionImport, orgID) {
		return r.SendErrorEnvelope(fasthttp.StatusForbidden, "You do not have permission to import "+tableName, nil, "")
	}

	// Get labels from export config if available
	var columnLabels map[string]string
	if expConfig, ok := exportConfigs[tableName]; ok {
		columnLabels = expConfig.ColumnLabels
	}

	// Build column info
	requiredCols := make([]map[string]string, len(config.RequiredColumns))
	for i, col := range config.RequiredColumns {
		label := col
		if columnLabels != nil {
			if l, ok := columnLabels[col]; ok {
				label = l
			}
		}
		requiredCols[i] = map[string]string{
			"key":   col,
			"label": label,
		}
	}

	optionalCols := make([]map[string]string, len(config.OptionalColumns))
	for i, col := range config.OptionalColumns {
		label := col
		if columnLabels != nil {
			if l, ok := columnLabels[col]; ok {
				label = l
			}
		}
		optionalCols[i] = map[string]string{
			"key":   col,
			"label": label,
		}
	}

	return r.SendEnvelope(map[string]any{
		"table":            tableName,
		"required_columns": requiredCols,
		"optional_columns": optionalCols,
		"unique_column":    config.UniqueColumn,
	})
}

// Helper function to convert snake_case to PascalCase
// Handles common acronyms like ID, URL, API, etc.
func snakeToPascal(s string) string {
	// Common acronyms that should be all uppercase
	acronyms := map[string]string{
		"id":   "ID",
		"url":  "URL",
		"api":  "API",
		"uuid": "UUID",
		"ip":   "IP",
		"http": "HTTP",
		"sql":  "SQL",
		"json": "JSON",
	}

	parts := strings.Split(s, "_")
	for i, part := range parts {
		lower := strings.ToLower(part)
		if acronym, ok := acronyms[lower]; ok {
			parts[i] = acronym
		} else if len(part) > 0 {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, "")
}

// Helper function to format values for CSV export
func formatExportValue(v any) string {
	if v == nil {
		return ""
	}

	switch val := v.(type) {
	case string:
		return val
	case []byte:
		return string(val)
	case int, int32, int64:
		return fmt.Sprintf("%d", val)
	case float32, float64:
		return fmt.Sprintf("%f", val)
	case bool:
		if val {
			return "true"
		}
		return "false"
	case time.Time:
		return val.Format(time.RFC3339)
	case *time.Time:
		if val != nil {
			return val.Format(time.RFC3339)
		}
		return ""
	case uuid.UUID:
		return val.String()
	case *uuid.UUID:
		if val != nil {
			return val.String()
		}
		return ""
	default:
		// Try JSON marshal for complex types
		if b, err := json.Marshal(val); err == nil {
			return string(b)
		}
		return fmt.Sprintf("%v", val)
	}
}

// Helper method to get column label
func (c ImportConfig) getColumnLabel(col string) string {
	if expConfig, ok := exportConfigs[c.Resource]; ok {
		if label, ok := expConfig.ColumnLabels[col]; ok {
			return label
		}
	}
	return col
}
