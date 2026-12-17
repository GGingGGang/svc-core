//go:build integration

package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWeekAvailabilityIntegration(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	id := uuid.New()
	user := jwks.mint(t, id.String(), time.Hour)
	other := jwks.mint(t, uuid.New().String(), time.Hour)
	get := func(owner, query string, want int) string {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules/availability/week?"+query, owner, nil)
		require.Equal(t, want, status, string(body))
		return string(body)
	}
	create := func(owner string, body map[string]any) {
		t.Helper()
		body["title"] = "Review"
		status, raw := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", owner, body)
		require.Equal(t, 201, status, string(raw))
	}
	const base = "date=2026-10-01&timezone=Asia%2FSeoul&start_time=00:00&end_time=02:00&duration_minutes=30&buffer_minutes=10"
	const query = base + "&weekdays=7,4,5"
	get("", query, 401)
	get(user, query+"&moving_revision=1", 400)
	get(user, query+"&weekdays=4", 400)
	create(other, map[string]any{"all_day": true, "start_date": "2026-10-01", "end_date": "2026-10-08", "timezone": "UTC"})
	create(user, map[string]any{"start_at": "2026-09-30T14:25:00Z"})
	create(user, map[string]any{"start_at": "2026-09-30T15:45:00Z", "end_at": "2026-09-30T16:05:00Z"})
	create(user, map[string]any{"start_at": "2026-09-30T16:00:00Z", "end_at": "2026-09-30T16:20:00Z"})
	create(user, map[string]any{"start_at": "2026-09-30T15:05:00Z", "status": "tentative"})
	create(user, map[string]any{"all_day": true, "start_date": "2026-10-02", "end_date": "2026-10-03", "timezone": "America/Los_Angeles"})
	require.JSONEq(t, `{"date":"2026-10-01","timezone":"Asia/Seoul","start_time":"00:00","end_time":"02:00","duration_minutes":30,"buffer_minutes":10,"weekdays":[4,5,7],"days":[
	{"date":"2026-10-01","slots":[
	{"start_at":"2026-09-30T15:05:00Z","end_at":"2026-09-30T15:35:00Z","available_until":"2026-09-30T15:35:00Z"},
	{"start_at":"2026-09-30T16:30:00Z","end_at":"2026-09-30T17:00:00Z","available_until":"2026-09-30T17:00:00Z"}]},
	{"date":"2026-10-02","slots":[]},
	{"date":"2026-10-04","slots":[{"start_at":"2026-10-03T15:00:00Z","end_at":"2026-10-03T15:30:00Z","available_until":"2026-10-03T17:00:00Z"}]}]}`, get(user, query, 200))

	dst := get(user, "date=2026-03-08&timezone=America/New_York&start_time=02:00&end_time=03:30&duration_minutes=30&weekdays=1,7", 200)
	require.Contains(t, dst, "nonexistent_local_time")
	require.Contains(t, dst, "2026-03-09T06:00:00Z")
	require.NotContains(t, dst, "buffer_minutes")

	// A full day at the limit can coexist with earlier results. One more
	// matching event rejects the whole week, unless that day was not selected.
	stmt := "(UUID_TO_BIN(UUID()),?,'Busy','2026-10-03 15:00:00')"
	args := make([]any, 1000)
	for i := range args {
		args[i] = id[:]
	}
	_, err := db.Exec("INSERT INTO schedules (id,user_id,title,start_at) VALUES "+strings.Repeat(stmt+",", 999)+stmt, args...)
	require.NoError(t, err)
	get(user, query, 200)
	create(user, map[string]any{"start_at": "2026-10-03T15:00:00Z"})
	over := get(user, query, 422)
	require.Contains(t, over, "availability_limit_exceeded")
	require.NotContains(t, over, `"days"`)
	get(user, base+"&weekdays=4,5", 200)
}
