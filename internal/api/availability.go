package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/service"
	"github.com/google/uuid"
)

type availabilityWindow struct {
	Date            string `json:"date"`
	Timezone        string `json:"timezone"`
	StartTime       string `json:"start_time"`
	EndTime         string `json:"end_time"`
	DurationMinutes int    `json:"duration_minutes"`
	BufferMinutes   *int   `json:"buffer_minutes,omitempty"`

	MovingID       *uuid.UUID `json:"moving_id,omitempty"`
	MovingRevision int64      `json:"moving_revision,omitempty"`

	zone       *time.Location
	start, end time.Time
}

type availabilitySlot struct {
	StartAt        time.Time `json:"start_at"`
	EndAt          time.Time `json:"end_at"`
	AvailableUntil time.Time `json:"available_until"`
	StartFold      string    `json:"start_fold,omitempty"`
	EndFold        string    `json:"end_fold,omitempty"`
}

func parseBufferMinutes(value string) (int, bool) {
	minutes, err := strconv.ParseUint(value, 10, 8)
	return int(minutes), err == nil && minutes <= service.MaxBufferMinutes
}

func parseAvailability(raw string) (availabilityWindow, error) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return availabilityWindow{}, errors.New("invalid query encoding")
	}
	window, err := availabilitySettings(query)
	if err == nil {
		err = window.resolveDate(window.Date)
	}
	return window, err
}

func availabilitySettings(query url.Values) (availabilityWindow, error) {
	var window availabilityWindow
	var err error
	for _, key := range []string{"date", "timezone", "start_time", "end_time", "duration_minutes"} {
		if len(query[key]) != 1 || query.Get(key) == "" {
			return window, errors.New(key + " is required exactly once")
		}
	}
	if values, present := query["buffer_minutes"]; present {
		minutes, ok := parseBufferMinutes(query.Get("buffer_minutes"))
		if len(values) != 1 || !ok {
			return window, errors.New("buffer_minutes must be one integer between 0 and 120")
		}
		window.BufferMinutes = &minutes
	}
	if query.Has("moving_id") || query.Has("moving_revision") {
		idText, revisionText := query.Get("moving_id"), query.Get("moving_revision")
		id, idErr := uuid.Parse(idText)
		revision, revisionErr := strconv.ParseInt(revisionText, 10, 64)
		if len(query["moving_id"]) != 1 || len(query["moving_revision"]) != 1 || idErr != nil || len(idText) != 36 || revisionErr != nil || revision < 1 || strings.Trim(revisionText, "0123456789") != "" {
			return window, errors.New("moving_id and moving_revision must be one UUID and one positive revision")
		}
		window.MovingID = &id
		window.MovingRevision = revision
	}
	window.Date, window.Timezone = query.Get("date"), query.Get("timezone")
	window.StartTime, window.EndTime = query.Get("start_time"), query.Get("end_time")
	minutes := query.Get("duration_minutes")
	window.DurationMinutes, err = strconv.Atoi(minutes)
	if err != nil || strings.Trim(minutes, "0123456789") != "" || window.DurationMinutes < 1 || window.DurationMinutes > 720 {
		return window, errors.New("duration_minutes must be an integer between 1 and 720")
	}
	window.zone, err = time.LoadLocation(window.Timezone)
	if err != nil || window.Timezone == "Local" {
		return window, errors.New("timezone must be an IANA timezone")
	}
	return window, nil
}

func (window *availabilityWindow) resolveDate(date string) error {
	window.Date = date
	var err error
	const layout = "2006-01-02T15:04"
	start, errStart := time.Parse(layout, window.Date+"T"+window.StartTime)
	end, errEnd := time.Parse(layout, window.Date+"T"+window.EndTime)
	if errStart != nil || errEnd != nil || start.Year() < 1000 || len(window.StartTime) != 5 || len(window.EndTime) != 5 || !start.Before(end) {
		return errors.New("expected date YYYY-MM-DD and HH:MM times with start_time before end_time")
	}
	window.start, err = resolveWallTime(start, window.zone, "")
	if err != nil {
		return err
	}
	window.end, err = resolveWallTime(end, window.zone, "")
	if err == nil && !service.AvailabilityInRange(window.start, window.end, window.buffer()) {
		return errors.New("search window falls outside the supported UTC date range")
	}
	return err
}

func (window availabilityWindow) buffer() time.Duration {
	if window.BufferMinutes == nil {
		return 0
	}
	return time.Duration(*window.BufferMinutes) * time.Minute
}

func availabilityFold(at time.Time, zone *time.Location) string {
	candidates := localCandidates(at.In(zone), zone)
	if len(candidates) < 2 {
		return ""
	}
	if at.Equal(candidates[0]) {
		return "earlier"
	}
	return "later"
}

func (h *Handler) Availability(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	window, err := parseAvailability(r.URL.RawQuery)
	if err != nil {
		switch err {
		case errNonexistentLocalTime:
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "nonexistent_local_time"})
		case errAmbiguousLocalTime:
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "choose search hours outside the repeated local time", "code": "ambiguous_local_time"})
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	var moving *service.MoveTarget
	if window.MovingID != nil {
		moving = &service.MoveTarget{ID: *window.MovingID, Revision: window.MovingRevision}
	}
	slots, err := h.svc.Availability(r.Context(), userID, window.Date, window.Timezone, window.start, window.end, time.Duration(window.DurationMinutes)*time.Minute, window.buffer(), moving)
	if moving != nil && err != nil {
		writeMoveError(w, err)
		return
	}
	if err != nil {
		writeAvailabilityError(w, err)
		return
	}
	response := struct {
		availabilityWindow
		Slots []availabilitySlot `json:"slots"`
	}{window, window.formatSlots(slots)}
	writeJSON(w, http.StatusOK, response)
}

func writeAvailabilityError(w http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrAvailabilityLimit) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "availability_limit_exceeded"})
		return
	}
	writeError(w, http.StatusInternalServerError, "failed to check availability")
}

func (window availabilityWindow) formatSlots(slots []service.FreeSlot) []availabilitySlot {
	formatted := make([]availabilitySlot, 0, len(slots))
	for _, slot := range slots {
		formatted = append(formatted, availabilitySlot{
			StartAt: slot.StartAt, EndAt: slot.EndAt, AvailableUntil: slot.AvailableUntil,
			StartFold: availabilityFold(slot.StartAt, window.zone), EndFold: availabilityFold(slot.EndAt, window.zone),
		})
	}
	return formatted
}
