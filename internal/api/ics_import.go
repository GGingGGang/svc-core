package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/service"
	"github.com/google/uuid"
)

const maxICSImportBytes = 1 << 20

var errICSImportLimit = errors.New("ICS file exceeds 100 events")

type icsProperty struct {
	Params map[string]string
	Value  string
	Issues []string
}

func (h *Handler) PreviewICSImport(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxICSImportBytes+(64<<10))
	if err := r.ParseMultipartForm(maxICSImportBytes); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeError(w, http.StatusRequestEntityTooLarge, "ICS upload exceeds size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "multipart file is invalid or too large")
		return
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "file is required")
		return
	}
	defer file.Close()
	if header.Size > maxICSImportBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "ICS file exceeds 1 MiB")
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxICSImportBytes+1))
	if err != nil || len(data) > maxICSImportBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "ICS file exceeds 1 MiB")
		return
	}
	items, err := parseICSImport(data)
	if err != nil {
		if errors.Is(err, errICSImportLimit) {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	preview, err := h.svc.StoreICSImportPreview(r.Context(), userID, sha256.Sum256(data), items)
	if errors.Is(err, service.ErrAccountDeleted) {
		writeError(w, http.StatusGone, "account has been deleted")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create import preview")
		return
	}
	writeJSON(w, http.StatusCreated, preview)
}

func (h *Handler) ConfirmICSImport(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		PreviewID string   `json:"preview_id"`
		ItemIDs   []string `json:"item_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	previewID, err := uuid.Parse(req.PreviewID)
	if err != nil || len(req.ItemIDs) == 0 || len(req.ItemIDs) > 100 {
		writeError(w, http.StatusBadRequest, "preview_id and 1 to 100 item_ids are required")
		return
	}
	ids := make([]uuid.UUID, len(req.ItemIDs))
	for index, value := range req.ItemIDs {
		ids[index], err = uuid.Parse(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid item_id")
			return
		}
	}
	key, validKey := idempotencyKey(r)
	if !validKey {
		writeError(w, http.StatusBadRequest, "invalid Idempotency-Key")
		return
	}
	canonicalIDs := append([]uuid.UUID(nil), ids...)
	sort.Slice(canonicalIDs, func(i, j int) bool { return canonicalIDs[i].String() < canonicalIDs[j].String() })
	requestBytes, _ := json.Marshal(struct {
		PreviewID uuid.UUID   `json:"preview_id"`
		ItemIDs   []uuid.UUID `json:"item_ids"`
	}{previewID, canonicalIDs})
	hash := sha256.Sum256(requestBytes)
	schedules, err := h.svc.ConfirmICSImport(r.Context(), userID, previewID, ids, key, hash)
	switch {
	case errors.Is(err, service.ErrAccountDeleted):
		writeError(w, http.StatusGone, "account has been deleted")
	case errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrImportPreviewExpired):
		writeError(w, http.StatusGone, "import preview is missing, expired, or already confirmed")
	case errors.Is(err, service.ErrInvalidImportSelection), errors.Is(err, service.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to confirm import")
	default:
		writeJSON(w, http.StatusCreated, map[string]any{"schedules": toScheduleResponses(schedules)})
	}
}

func parseICSImport(data []byte) ([]service.ICSImportItem, error) {
	if len(data) == 0 || !strings.Contains(strings.ToUpper(string(data)), "BEGIN:VCALENDAR") {
		return nil, errors.New("file is not an ICS calendar")
	}
	lines := unfoldICS(string(data))
	items := make([]service.ICSImportItem, 0, 16)
	var props map[string][]icsProperty
	calendarStarted, calendarEnded := false, false
	calendarIssues := []string{}
	calendarComponent := ""
	for _, line := range lines {
		upper := strings.ToUpper(line)
		if upper == "BEGIN:VCALENDAR" {
			if calendarStarted || calendarEnded || props != nil {
				return nil, errors.New("nested VCALENDAR is invalid")
			}
			calendarStarted = true
			continue
		}
		if upper == "END:VCALENDAR" {
			if !calendarStarted || calendarEnded || props != nil || calendarComponent != "" {
				return nil, errors.New("VCALENDAR boundary is invalid")
			}
			calendarEnded = true
			continue
		}
		if !calendarStarted || calendarEnded {
			if strings.TrimSpace(line) != "" {
				return nil, errors.New("content outside VCALENDAR")
			}
			continue
		}
		if calendarComponent != "" {
			if upper == "END:VTIMEZONE" {
				calendarComponent = ""
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if upper == "BEGIN:VEVENT" {
			if props != nil {
				return nil, errors.New("nested VEVENT is invalid")
			}
			props = make(map[string][]icsProperty)
			continue
		}
		if upper == "END:VEVENT" {
			if props == nil {
				return nil, errors.New("VEVENT boundary is invalid")
			}
			item := parseICSImportEvent(props)
			item.Issues = append(item.Issues, calendarIssues...)
			sort.Strings(item.Issues)
			id, err := uuid.NewV7()
			if err != nil {
				return nil, err
			}
			item.ID = id.String()
			items = append(items, item)
			if len(items) > 100 {
				return nil, errICSImportLimit
			}
			props = nil
			continue
		}
		if props == nil {
			if upper == "BEGIN:VTIMEZONE" {
				calendarComponent = "VTIMEZONE"
				continue
			}
			name, property, ok := parseICSProperty(line)
			if !ok {
				return nil, errors.New("malformed calendar property")
			}
			calendarIssues = append(calendarIssues, property.Issues...)
			// Export scope is calendar metadata, never the imported event's origin.
			if name == icsSourceProperty && len(property.Params) == 0 && validScheduleSource(property.Value) {
				continue
			}
			if name != "VERSION" && name != "PRODID" && name != "CALSCALE" {
				calendarIssues = append(calendarIssues, "unsupported_calendar_property:"+strings.ToLower(name))
			}
			continue
		}
		name, property, ok := parseICSProperty(line)
		if ok {
			props[name] = append(props[name], property)
		} else if strings.TrimSpace(line) != "" {
			props["__MALFORMED_PROPERTY__"] = append(props["__MALFORMED_PROPERTY__"], icsProperty{})
		}
	}
	if !calendarStarted || !calendarEnded || props != nil || len(items) == 0 {
		return nil, errors.New("ICS file must contain 1 to 100 complete events")
	}
	return items, nil
}

func parseICSImportEvent(props map[string][]icsProperty) service.ICSImportItem {
	item := service.ICSImportItem{Timezone: "UTC", Status: "confirmed", Issues: []string{}}
	allowed := map[string]bool{"UID": true, "DTSTAMP": true, "DTSTART": true, "DTEND": true, "SUMMARY": true, "DESCRIPTION": true, "LOCATION": true, "STATUS": true}
	for name := range props {
		if name == "__MALFORMED_PROPERTY__" {
			item.Issues = append(item.Issues, "malformed_property")
		} else if !allowed[name] {
			item.Issues = append(item.Issues, "unsupported_property:"+strings.ToLower(name))
		}
	}
	for _, name := range []string{"UID", "DTSTAMP", "DTSTART", "DTEND", "SUMMARY", "DESCRIPTION", "LOCATION", "STATUS"} {
		if len(props[name]) > 1 {
			item.Issues = append(item.Issues, "duplicate_property:"+strings.ToLower(name))
		}
	}
	for name, values := range props {
		for _, property := range values {
			item.Issues = append(item.Issues, property.Issues...)
			allowedParams := map[string]bool{}
			if name == "DTSTART" || name == "DTEND" {
				allowedParams["TZID"] = true
				allowedParams["VALUE"] = true
			}
			for parameter, value := range property.Params {
				if !allowedParams[parameter] {
					item.Issues = append(item.Issues, "unsupported_parameter:"+strings.ToLower(name)+":"+strings.ToLower(parameter))
					continue
				}
				if parameter == "VALUE" && value != "DATE" && value != "DATE-TIME" {
					item.Issues = append(item.Issues, "unsupported_parameter_value:"+strings.ToLower(name)+":value")
				}
			}
		}
	}
	sort.Strings(item.Issues)
	first := func(name string) (icsProperty, bool) {
		values := props[name]
		if len(values) != 1 {
			return icsProperty{}, false
		}
		return values[0], true
	}
	summary, ok := first("SUMMARY")
	if !ok || strings.TrimSpace(summary.Value) == "" {
		item.Issues = append(item.Issues, "missing_or_duplicate_summary")
	} else {
		item.Title, ok = normalizeTitle(unescapeICSText(summary.Value))
		if !ok {
			item.Issues = append(item.Issues, "invalid_summary_length")
		}
	}
	if description, ok := first("DESCRIPTION"); ok {
		value := unescapeICSText(description.Value)
		item.Description = &value
	}
	if location, ok := first("LOCATION"); ok {
		value := unescapeICSText(location.Value)
		item.Location = &value
	}
	start, ok := first("DTSTART")
	if !ok {
		item.Issues = append(item.Issues, "missing_or_duplicate_dtstart")
		return item
	}
	allDay, startAt, startDate, zoneName, issue := parseICSDateTime(start)
	if issue != "" {
		item.Issues = append(item.Issues, "invalid_dtstart:"+issue)
		return item
	}
	item.AllDay, item.StartAt, item.StartDate, item.Timezone = allDay, startAt, startDate, zoneName
	if end, exists := first("DTEND"); exists {
		endAllDay, endAt, endDate, endZone, endIssue := parseICSDateTime(end)
		if endIssue != "" || endAllDay != allDay || endZone != zoneName {
			item.Issues = append(item.Issues, "invalid_dtend")
		} else if allDay {
			item.EndDate = endDate
			if item.EndDate == nil || item.StartDate == nil || *item.EndDate <= *item.StartDate {
				item.Issues = append(item.Issues, "invalid_all_day_range")
			} else {
				endInstant, err := dateAtTimezoneMidnight(*endDate, zoneName)
				if err != nil {
					item.Issues = append(item.Issues, "invalid_dtend")
				} else {
					item.EndAt = &endInstant
				}
			}
		} else if !endAt.After(startAt) {
			item.Issues = append(item.Issues, "invalid_time_range")
		} else {
			item.EndAt = &endAt
		}
	} else if allDay {
		if item.StartDate == nil {
			item.Issues = append(item.Issues, "invalid_all_day_range")
			return item
		}
		startDateValue, _ := time.Parse("2006-01-02", *item.StartDate)
		endDateValue := startDateValue.AddDate(0, 0, 1).Format("2006-01-02")
		item.EndDate = &endDateValue
		endInstant, err := dateAtTimezoneMidnight(endDateValue, zoneName)
		if err != nil {
			item.Issues = append(item.Issues, "invalid_all_day_range")
		} else {
			item.EndAt = &endInstant
		}
	}
	if status, ok := first("STATUS"); ok {
		switch strings.ToUpper(status.Value) {
		case "CONFIRMED":
			item.Status = "confirmed"
		case "TENTATIVE":
			item.Status = "tentative"
		case "CANCELLED":
			item.Status = "cancelled"
		default:
			item.Issues = append(item.Issues, "unsupported_status")
		}
	}
	if message := scheduleInputError(item.Description, item.Location, item.StartAt, item.EndAt); message != "" {
		item.Issues = append(item.Issues, "invalid_schedule_fields")
	}
	sort.Strings(item.Issues)
	return item
}

func parseICSDateTime(property icsProperty) (bool, time.Time, *string, string, string) {
	zoneName := property.Params["TZID"]
	if property.Params["VALUE"] == "DATE" || len(property.Value) == 8 {
		date, err := time.Parse("20060102", property.Value)
		if err != nil {
			return true, time.Time{}, nil, "", "date"
		}
		if zoneName == "" {
			zoneName = "UTC"
		}
		instant, err := dateAtTimezoneMidnight(date.Format("2006-01-02"), zoneName)
		if err != nil {
			return true, time.Time{}, nil, "", "timezone"
		}
		value := date.Format("2006-01-02")
		return true, instant, &value, zoneName, ""
	}
	if strings.HasSuffix(property.Value, "Z") {
		if zoneName != "" {
			return false, time.Time{}, nil, "", "timezone"
		}
		instant, err := time.Parse("20060102T150405Z", property.Value)
		if err != nil {
			return false, time.Time{}, nil, "", "datetime"
		}
		return false, instant, nil, "UTC", ""
	}
	if zoneName == "" {
		zoneName = "UTC"
	}
	if _, err := time.LoadLocation(zoneName); err != nil {
		return false, time.Time{}, nil, "", "timezone"
	}
	localValue, err := parseICSLocalDateTime(property.Value)
	if err != nil {
		return false, time.Time{}, nil, "", "datetime"
	}
	instant, err := resolveLocalDateTime(localValue, zoneName, "")
	if err != nil {
		return false, time.Time{}, nil, "", "local_time"
	}
	return false, instant, nil, zoneName, ""
}

func parseICSLocalDateTime(value string) (string, error) {
	for _, layout := range []string{"20060102T150405", "20060102T1504"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.Format("2006-01-02T15:04:05"), nil
		}
	}
	return "", errors.New("invalid ICS local date-time")
}

func parseICSProperty(line string) (string, icsProperty, bool) {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return "", icsProperty{}, false
	}
	parts := strings.Split(line[:colon], ";")
	name := strings.ToUpper(parts[0])
	for _, r := range name {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return "", icsProperty{}, false
		}
	}
	property := icsProperty{Params: make(map[string]string), Value: line[colon+1:]}
	for _, part := range parts[1:] {
		key, value, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(key) == "" {
			property.Issues = append(property.Issues, "malformed_parameter:"+strings.ToLower(name))
			continue
		}
		key = strings.ToUpper(strings.TrimSpace(key))
		validKey := true
		for _, r := range key {
			if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				validKey = false
			}
		}
		if !validKey {
			property.Issues = append(property.Issues, "malformed_parameter:"+strings.ToLower(name))
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, `"`) != strings.HasSuffix(value, `"`) {
			property.Issues = append(property.Issues, "malformed_parameter:"+strings.ToLower(name))
		}
		value = strings.Trim(value, `"`)
		if key == "VALUE" {
			value = strings.ToUpper(value)
		}
		if _, exists := property.Params[key]; exists {
			property.Issues = append(property.Issues, "duplicate_parameter:"+strings.ToLower(name)+":"+strings.ToLower(key))
			continue
		}
		property.Params[key] = value
	}
	return name, property, true
}

func unfoldICS(raw string) []string {
	physical := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	lines := make([]string, 0, len(physical))
	for _, line := range physical {
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(lines) > 0 {
			lines[len(lines)-1] += line[1:]
		} else {
			lines = append(lines, strings.TrimSuffix(line, "\r"))
		}
	}
	return lines
}

func unescapeICSText(value string) string {
	var result strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] != '\\' || index+1 >= len(value) {
			result.WriteByte(value[index])
			continue
		}
		index++
		switch value[index] {
		case 'n', 'N':
			result.WriteByte('\n')
		case ',', ';', '\\':
			result.WriteByte(value[index])
		default:
			result.WriteByte('\\')
			result.WriteByte(value[index])
		}
	}
	return result.String()
}
