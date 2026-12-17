package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/service"
)

type weekAvailability struct {
	availabilityWindow
	Weekdays []int                 `json:"weekdays"`
	Days     []weekAvailabilityDay `json:"days"`
	queries  []service.AvailabilityDay
}

type weekAvailabilityDay struct {
	Date  string             `json:"date"`
	Slots []availabilitySlot `json:"slots"`
	Error string             `json:"error,omitempty"`
}

func parseWeekAvailability(raw string) (weekAvailability, error) {
	var week weekAvailability
	query, err := url.ParseQuery(raw)
	if err != nil {
		return week, errors.New("invalid query encoding")
	}
	for key, values := range query {
		switch key {
		case "date", "timezone", "start_time", "end_time", "duration_minutes", "buffer_minutes", "weekdays":
			if len(values) != 1 {
				return week, errors.New(key + " must be specified once")
			}
		default:
			return week, errors.New("unexpected weekly availability parameter")
		}
	}
	week.availabilityWindow, err = availabilitySettings(query)
	if err != nil {
		return week, err
	}
	first, err := time.Parse(time.DateOnly, week.Date)
	if err != nil || first.Year() < 1000 || first.AddDate(0, 0, 6).Year() > 9999 {
		return week, errors.New("date must start a supported seven-day period")
	}

	var selected [8]bool
	for _, value := range strings.Split(query.Get("weekdays"), ",") {
		if len(value) != 1 || value[0] < '1' || value[0] > '7' || selected[value[0]-'0'] {
			return week, errors.New("weekdays must list distinct ISO weekdays from 1 to 7")
		}
		selected[value[0]-'0'] = true
	}
	for day := 1; day <= 7; day++ {
		if selected[day] {
			week.Weekdays = append(week.Weekdays, day)
		}
	}
	// Walk date labels rather than instants so offset changes never shift
	// the selected weekdays. Resolve each pair of local boundaries separately.
	for offset := 0; offset < 7; offset++ {
		date := first.AddDate(0, 0, offset)
		isoDay := (int(date.Weekday())+6)%7 + 1
		if !selected[isoDay] {
			continue
		}
		day := weekAvailabilityDay{Date: date.Format(time.DateOnly), Slots: []availabilitySlot{}}
		window := week.availabilityWindow
		switch err := window.resolveDate(day.Date); err {
		case nil:
			week.queries = append(week.queries, service.AvailabilityDay{Date: day.Date, Start: window.start, End: window.end})
		case errNonexistentLocalTime:
			day.Error = "nonexistent_local_time"
		case errAmbiguousLocalTime:
			day.Error = "ambiguous_local_time"
		default:
			return week, err
		}
		week.Days = append(week.Days, day)
	}
	return week, nil
}

func (h *Handler) WeekAvailability(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	week, err := parseWeekAvailability(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	slots, err := h.svc.WeekAvailability(r.Context(), userID, week.queries, time.Duration(week.DurationMinutes)*time.Minute, week.buffer())
	if err != nil {
		writeAvailabilityError(w, err)
		return
	}
	for i, day := range week.Days {
		if day.Error == "" {
			week.Days[i].Slots = week.formatSlots(slots[day.Date])
		}
	}
	writeJSON(w, http.StatusOK, week)
}
