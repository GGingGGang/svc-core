package api

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/service"
)

type weekReviewWindow struct {
	firstDate  time.Time
	timezone   string
	boundaries [8]time.Time
}

// The first instant of a civil date can follow a skipped midnight. Both
// sides of a repeated midnight belong to that date, so use the earlier one.
func reviewDayStart(date time.Time, zone *time.Location) time.Time {
	if candidates := localCandidates(date, zone); len(candidates) > 0 {
		return candidates[0]
	}
	y, m, d := date.Date()
	near := time.Date(y, m, d, 0, 0, 0, 0, zone)
	before, after := near.ZoneBounds()
	if near.Format(time.DateOnly) < date.Format(time.DateOnly) {
		return after.UTC()
	}
	return before.UTC()
}

func parseWeekReview(raw string) (weekReviewWindow, error) {
	var window weekReviewWindow
	q, err := url.ParseQuery(raw)
	if err != nil || len(q["from_date"]) != 1 || len(q["timezone"]) != 1 {
		return window, errors.New("from_date and timezone are required exactly once")
	}
	window.timezone = q.Get("timezone")
	zone, err := time.LoadLocation(window.timezone)
	if err != nil || window.timezone == "" || window.timezone == "Local" {
		return window, errors.New("timezone must be an IANA timezone")
	}
	window.firstDate, err = time.Parse(time.DateOnly, q.Get("from_date"))
	if err != nil || window.firstDate.Year() < 1000 || window.firstDate.AddDate(0, 0, 7).Year() > 9999 {
		return window, errors.New("from_date must begin a supported week in YYYY-MM-DD format")
	}
	for i := range window.boundaries {
		window.boundaries[i] = reviewDayStart(window.firstDate.AddDate(0, 0, i), zone)
	}
	if window.boundaries[0].Year() < 1000 || window.boundaries[7].Year() > 9999 {
		return window, errors.New("week falls outside the supported UTC date range")
	}
	return window, nil
}

func (h *Handler) WeekReview(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	window, err := parseWeekReview(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	days, err := h.svc.WeekReview(r.Context(), userID, window.firstDate, window.boundaries)
	if errors.Is(err, service.ErrWeekReviewLimit) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "week_review_limit_exceeded"})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to review schedules")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from_date": window.firstDate.Format(time.DateOnly),
		"timezone":  window.timezone,
		"days":      days,
	})
}
