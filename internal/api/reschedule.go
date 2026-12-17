package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/service"
)

var moveTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:00(\.0+)?Z$`)

// Token parsing also rejects duplicate fields and case-insensitive aliases.
func readMoveStart(body io.Reader) (time.Time, bool) {
	decoder := json.NewDecoder(body)
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return time.Time{}, false
	}
	key, err := decoder.Token()
	if err != nil || key != "start_at" {
		return time.Time{}, false
	}
	var value string
	if decoder.Decode(&value) != nil || !moveTimestamp.MatchString(value) || decoder.More() {
		return time.Time{}, false
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') {
		return time.Time{}, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return time.Time{}, false
	}
	start, err := time.Parse(time.RFC3339, value)
	return start, err == nil && start.Year() >= 1000
}

func (h *Handler) Reschedule(w http.ResponseWriter, r *http.Request) {
	userID, ok := authmw.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid schedule id")
		return
	}
	revision, ok := parseIfMatch(r.Header.Get("If-Match"))
	if !ok || len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") != `"`+strconv.FormatInt(revision, 10)+`"` {
		writeError(w, http.StatusPreconditionRequired, "If-Match with schedule ETag is required")
		return
	}
	key, ok := idempotencyKey(r)
	if !ok || key == "" || len(r.Header.Values("Idempotency-Key")) != 1 {
		writeError(w, http.StatusBadRequest, "one valid Idempotency-Key is required")
		return
	}
	start, ok := readMoveStart(http.MaxBytesReader(w, r.Body, 4096))
	if !ok {
		writeError(w, http.StatusBadRequest, "expected only start_at as a whole-minute UTC timestamp ending in Z")
		return
	}
	schedule, err := h.svc.Reschedule(r.Context(), userID, service.MoveTarget{ID: id, Revision: revision}, start, key)
	if err != nil {
		writeMoveError(w, err)
		return
	}
	writeScheduleJSON(w, http.StatusOK, schedule)
}

func writeMoveError(w http.ResponseWriter, err error) {
	coded := func(status int, code string, reason error) {
		writeJSON(w, status, map[string]string{"error": reason.Error(), "code": code})
	}
	switch {
	case errors.Is(err, service.ErrRevisionConflict):
		writeError(w, http.StatusPreconditionFailed, "schedule changed; reload and retry")
	case errors.Is(err, service.ErrNotFound):
		writeError(w, http.StatusNotFound, "schedule not found")
	case errors.Is(err, service.ErrAccountDeleted):
		writeError(w, http.StatusGone, "account has been deleted")
	case errors.Is(err, service.ErrIdempotencyConflict):
		coded(http.StatusConflict, "idempotency_conflict", service.ErrIdempotencyConflict)
	case errors.Is(err, service.ErrSlotUnavailable):
		coded(http.StatusConflict, "slot_unavailable", service.ErrSlotUnavailable)
	case errors.Is(err, service.ErrMoveUnchanged):
		coded(http.StatusUnprocessableEntity, "move_unchanged", service.ErrMoveUnchanged)
	case errors.Is(err, service.ErrMoveNotSupported), errors.Is(err, service.ErrPastOccurrence):
		coded(http.StatusUnprocessableEntity, "move_not_supported", service.ErrMoveNotSupported)
	case errors.Is(err, service.ErrAvailabilityLimit):
		coded(http.StatusUnprocessableEntity, "availability_limit_exceeded", service.ErrAvailabilityLimit)
	default:
		writeError(w, http.StatusInternalServerError, "failed to process schedule move")
	}
}
