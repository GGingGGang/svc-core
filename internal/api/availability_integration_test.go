//go:build integration

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAvailabilityIntegration(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	id := uuid.New()
	user := jwks.mint(t, id.String(), time.Hour)
	other := jwks.mint(t, uuid.New().String(), time.Hour)
	get := func(token, query string, want int) string {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules/availability?"+query, token, nil)
		require.Equal(t, want, status, string(body))
		return string(body)
	}
	create := func(token string, body map[string]any) string {
		t.Helper()
		body["title"] = "Busy"
		status, result := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, body)
		require.Equal(t, http.StatusCreated, status, string(result))
		var event scheduleJSON
		require.NoError(t, json.Unmarshal(result, &event))
		return event.ID
	}
	const query = "date=2026-10-01&timezone=Asia%2FSeoul&start_time=00%3A00&end_time=02%3A00&duration_minutes=30"
	get("", query, 401)
	get(user, query+"&date=2026-10-02", 400)
	create(other, map[string]any{"all_day": true, "start_date": "2026-10-01", "end_date": "2026-10-02", "timezone": "UTC"})
	for _, status := range []string{"tentative", "cancelled"} {
		create(user, map[string]any{"status": status, "start_at": "2026-09-30T15:00:00Z", "end_at": "2026-09-30T17:00:00Z"})
	}
	create(user, map[string]any{"source": "ai", "start_at": "2026-09-30T14:45:00Z"})
	create(user, map[string]any{"start_at": "2026-09-30T15:45:00Z", "end_at": "2026-09-30T16:00:10Z"})
	const expected = `{"date":"2026-10-01","timezone":"Asia/Seoul","start_time":"00:00","end_time":"02:00","duration_minutes":30,"slots":[
		{"start_at":"2026-09-30T15:15:00Z","end_at":"2026-09-30T15:45:00Z","available_until":"2026-09-30T15:45:00Z"},
		{"start_at":"2026-09-30T16:01:00Z","end_at":"2026-09-30T16:31:00Z","available_until":"2026-09-30T17:00:00Z"}]}`
	require.JSONEq(t, expected, get(user, query+"&source=manual&q=absent&status=cancelled", 200))
	day := create(user, map[string]any{"all_day": true, "start_date": "2026-10-01", "end_date": "2026-10-02", "timezone": "America/Los_Angeles"})
	t.Run("reject mixed all-day inputs without changing the calendar", func(t *testing.T) {
		const local = "2026-10-01T09:00:00"
		recurrence := map[string]any{"frequency": "DAILY", "interval": 1, "count": 2}
		for _, tc := range []struct {
			method, path string
			body         map[string]any
		}{
			{http.MethodPost, "/schedules", map[string]any{"title": "invalid", "all_day": true, "local_start_at": local}},
			{http.MethodPost, "/schedules", map[string]any{"title": "invalid", "all_day": true, "local_start_at": local, "recurrence": recurrence}},
			{http.MethodPost, "/schedules/recurrence/preview", map[string]any{"title": "invalid", "all_day": true, "local_start_at": local, "recurrence": recurrence}},
			{http.MethodPatch, "/schedules/" + day, map[string]any{"local_start_at": local}},
			{http.MethodPatch, "/schedules/" + day, map[string]any{"local_end_at": local, "all_day": true, "scope": "following"}},
			{http.MethodPost, "/schedules/" + day + "/clone", map[string]any{"start_date": "2026-10-01", "end_date": "2026-10-02", "local_start_at": local}},
		} {
			tc.body["timezone"] = "Asia/Seoul"
			status, body := doRequest(t, srv.Client(), tc.method, srv.URL+tc.path, user, tc.body)
			require.Equal(t, http.StatusBadRequest, status, "%s %s: %s", tc.method, tc.path, body)
		}
		var invalid int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules WHERE user_id=? AND all_day=1 AND (start_date IS NULL OR end_date IS NULL OR revision<>1)", id[:]).Scan(&invalid))
		require.Zero(t, invalid)
	})
	require.Contains(t, get(user, query, 200), `"slots":[]`)
	status, body := doRequest(t, srv.Client(), http.MethodDelete, srv.URL+"/schedules/"+day, user, nil)
	require.Equal(t, http.StatusNoContent, status, string(body))
	require.JSONEq(t, expected, get(user, query, 200))

	const ny = "timezone=America%2FNew_York&duration_minutes=60&"
	require.Contains(t, get(user, ny+"date=2026-03-08&start_time=02:30&end_time=04:00", 422), "nonexistent_local_time")
	require.Contains(t, get(user, ny+"date=2026-11-01&start_time=00:00&end_time=01:30", 422), "ambiguous_local_time")
	create(user, map[string]any{"start_at": "2026-11-01T04:00:00Z", "end_at": "2026-11-01T05:30:00Z"})
	require.JSONEq(t, `{"date":"2026-11-01","timezone":"America/New_York","start_time":"00:00","end_time":"03:00","duration_minutes":60,"slots":[
		{"start_at":"2026-11-01T05:30:00Z","end_at":"2026-11-01T06:30:00Z","available_until":"2026-11-01T08:00:00Z","start_fold":"earlier","end_fold":"later"}]}`,
		get(user, ny+"date=2026-11-01&start_time=00:00&end_time=03:00", 200))

	// Only the last of 1000 blocks rules out the second opening.
	values := make([]string, 997)
	args := make([]any, len(values))
	for i := range values {
		values[i] = "(UUID_TO_BIN(UUID()), ?, 'Busy', '2026-09-30 15:45:00','2026-09-30 16:00:00')"
		args[i] = id[:]
	}
	_, err := db.Exec("INSERT INTO schedules (id,user_id,title,start_at,end_at) VALUES "+strings.Join(values, ","), args...)
	require.NoError(t, err)
	create(user, map[string]any{"start_at": "2026-09-30T16:15:00Z"})
	require.Equal(t, 1, strings.Count(get(user, query, 200), `"start_at"`))
	create(user, map[string]any{"start_at": "2026-09-30T16:16:00Z"})
	require.Contains(t, get(user, query, 422), "availability_limit_exceeded")
}
