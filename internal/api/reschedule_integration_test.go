//go:build integration

package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GGingGGang/svc-core/internal/events"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRescheduleIntegration(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	token := func() string { return jwks.mint(t, uuid.New().String(), time.Hour) }
	user, other := token(), token()
	create := func(owner string, input map[string]any) scheduleJSON {
		t.Helper()
		input["title"] = "Review"
		status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", owner, input)
		require.Equal(t, 201, status, string(body))
		var item scheduleJSON
		require.NoError(t, json.Unmarshal(body, &item))
		return item
	}
	type result struct {
		status     int
		etag, body string
		err        error
	}
	post := func(owner, id, etag, key, start string, buffer ...int) result {
		payload := `{"start_at":"` + start + `"`
		if len(buffer) > 0 {
			payload += `,"buffer_minutes":` + strconv.Itoa(buffer[0])
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/"+id+"/reschedule", strings.NewReader(payload+"}"))
		if err != nil {
			return result{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+owner)
		req.Header.Set("Content-Type", "application/json")
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return result{err: err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return result{resp.StatusCode, resp.Header.Get("ETag"), string(body), err}
	}
	check := func(response result, want int) string {
		t.Helper()
		require.NoError(t, response.err)
		require.Equal(t, want, response.status, response.body)
		return response.body
	}
	const rev = `"1"`
	const initial = "2032-01-01T09:00:00Z"
	const target = "2032-01-01T10:00:00Z"
	item := create(user, map[string]any{"start_at": initial, "location": "Room", "source": "ai", "reminders": []map[string]any{{"minutes_before": 15, "channel": "telegram"}}})
	availability := func(owner, query string, want int) string {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules/availability?"+query, owner, nil)
		require.Equal(t, want, status, string(body))
		return string(body)
	}
	const base = "date=2032-01-01&timezone=UTC&start_time=09:00&end_time=12:00&duration_minutes=30"
	query := base + "&moving_id=" + strings.ToUpper(item.ID) + "&moving_revision=1"
	require.Contains(t, availability(user, base, 200), "09:30:00Z")
	availability(user, base+"&moving_id="+item.ID, 400)
	availability(other, query, 404)
	availability(user, query+"2", 412)
	availability(user, strings.Replace(query, "=30", "=60", 1), 422)
	availability(user, strings.Replace(query, "UTC", "Asia/Seoul", 1), 422)
	slots := availability(user, query, 200)
	require.Contains(t, slots, `"moving_id":"`+item.ID+`"`)
	require.Contains(t, slots, `"moving_revision":1`)
	require.Contains(t, slots, "09:01:00Z")
	check(post(user, item.ID, "", "missing", target), 428)
	check(post(user, item.ID, rev, "", target), 400)
	check(post(user, item.ID, `"+1"`, "weak", target), 428)
	check(post(other, item.ID, rev, "foreign", target), 404)
	check(post(user, item.ID, `"2"`, "stale", target), 412)
	require.Contains(t, check(post(user, item.ID, rev, "same", initial), 422), "move_unchanged")
	// Another confirmed event arrived after the suggestion.
	blocker := create(user, map[string]any{"start_at": "2032-01-01T10:29:00Z"})
	require.Contains(t, check(post(user, item.ID, rev, "move", target), 409), "slot_unavailable")
	status, _ := doRequest(t, srv.Client(), http.MethodDelete, srv.URL+"/schedules/"+blocker.ID, user, nil)
	require.Equal(t, 204, status)
	create(other, map[string]any{"start_at": target})
	for _, state := range []string{"cancelled", "tentative"} {
		ineligible := create(user, map[string]any{"start_at": target, "status": state})
		require.Contains(t, check(post(user, ineligible.ID, rev, state, initial), 422), "move_not_supported")
	}
	moved := post(user, item.ID, rev, "move", target)
	var saved scheduleJSON
	require.NoError(t, json.Unmarshal([]byte(check(moved, 200)), &saved))
	require.Equal(t, `"2"`, moved.etag)
	require.EqualValues(t, 2, saved.Revision)
	require.Equal(t, target, saved.StartAt.Format(time.RFC3339))
	require.Nil(t, saved.EndAt)
	require.Equal(t, item.Reminders, saved.Reminders)
	require.Equal(t, item.Location, saved.Location)
	require.Equal(t, "ai", saved.Source)
	require.JSONEq(t, moved.body, check(post(user, item.ID, rev, "move", target), 200))
	require.Contains(t, check(post(user, item.ID, rev, "move", initial), 409), "idempotency_conflict")
	require.JSONEq(t, moved.body, check(post(user, item.ID, rev, "move", target, 0), 200))
	require.Contains(t, check(post(user, item.ID, rev, "move", target, 15), 409), "idempotency_conflict")
	availability(user, query, 412)
	var count int
	var payload []byte
	require.NoError(t, db.QueryRow("SELECT COUNT(*),ANY_VALUE(payload) FROM event_outbox WHERE schedule_id=UUID_TO_BIN(?) AND subject=?", item.ID, events.SubjectScheduleUpdated).Scan(&count, &payload))
	require.Equal(t, 1, count)
	var event events.ScheduleEvent
	require.NoError(t, json.Unmarshal(payload, &event))
	require.Equal(t, saved.StartAt, event.StartAt)
	require.Len(t, event.Reminders, 1)
	require.Equal(t, saved.Revision, event.Revision)

	allDay := create(user, map[string]any{"all_day": true, "start_date": "2032-01-03", "end_date": "2032-01-04", "timezone": "Asia/Seoul"})
	check(post(user, allDay.ID, rev, "day", target), 422)
	require.Contains(t, check(post(user, item.ID, moved.etag, "midnight", "2032-01-02T23:31:00Z"), 409), "slot_unavailable")
	check(post(user, item.ID, moved.etag, "edge", "2032-01-02T23:30:00Z", 120), 200)
	require.JSONEq(t, moved.body, check(post(user, item.ID, rev, "move", target), 200))

	// The same key in PATCH has its own operation namespace.
	patch, err := http.NewRequest(http.MethodPatch, srv.URL+"/schedules/"+item.ID, strings.NewReader(`{"title":"Edited after move"}`))
	require.NoError(t, err)
	patch.Header.Set("Content-Type", "application/json")
	patch.Header.Set("Authorization", "Bearer "+user)
	patch.Header.Set("If-Match", `"3"`)
	patch.Header.Set("Idempotency-Key", "move")
	reply, err := srv.Client().Do(patch)
	require.NoError(t, err)
	require.NoError(t, reply.Body.Close())
	require.Equal(t, 200, reply.StatusCode)
	require.JSONEq(t, moved.body, check(post(user, item.ID, rev, "move", target), 200))

	series := create(user, map[string]any{"start_at": "2032-02-01T09:00:00Z", "end_at": "2032-02-01T10:00:00Z", "timezone": "America/New_York", "recurrence": map[string]any{"frequency": "DAILY", "interval": 1, "count": 2}})
	single := check(post(user, series.ID, rev, "series", "2032-03-14T06:30:00Z"), 200)
	require.Contains(t, single, `"end_at":"2032-03-14T07:30:00Z"`)
	require.Contains(t, single, `"timezone":"America/New_York"`)
	require.Contains(t, single, `"series_id"`)
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules WHERE start_at='2032-02-02 09:00:00' AND revision=1").Scan(&count))
	require.Equal(t, 1, count)

	t.Run("minimum separation across midnight", func(t *testing.T) {
		owner := token()
		create(owner, map[string]any{"start_at": "2032-01-01T23:25:00Z"})
		create(owner, map[string]any{"start_at": "2032-01-02T00:45:00Z"})
		const window = "date=2032-01-02&timezone=UTC&start_time=00:00&end_time=00:40&duration_minutes=30&buffer_minutes=10"
		ordinary := availability(owner, window, 200)
		require.Contains(t, ordinary, `"buffer_minutes":10`)
		require.Contains(t, ordinary, `"start_at":"2032-01-02T00:05:00Z"`)
		require.Contains(t, ordinary, `"available_until":"2032-01-02T00:35:00Z"`)
		source := create(owner, map[string]any{"start_at": "2032-01-02T00:10:00Z"})
		require.Contains(t, availability(owner, window, 200), `"slots":[]`)
		excluding := availability(owner, window+"&moving_id="+source.ID+"&moving_revision=1", 200)
		require.Contains(t, excluding, `"start_at":"2032-01-02T00:05:00Z"`)
		for _, tooClose := range []string{"2032-01-02T00:04:00Z", "2032-01-02T00:06:00Z"} {
			require.Contains(t, check(post(owner, source.ID, rev, "near", tooClose, 10), 409), "slot_unavailable")
		}
		const exact = "2032-01-02T00:05:00Z"
		accepted := check(post(owner, source.ID, rev, "buffer", exact, 10), 200)
		require.JSONEq(t, accepted, check(post(owner, source.ID, rev, "buffer", exact, 10), 200))
		require.Contains(t, check(post(owner, source.ID, rev, "buffer", exact, 9), 409), "idempotency_conflict")
	})

	// Both contenders move ahead of the previous first event.
	racer := token()
	a := create(racer, map[string]any{"start_at": initial})
	b := create(racer, map[string]any{"start_at": target})
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, id := range []string{a.ID, b.ID} {
		go func() {
			<-start
			results <- post(racer, id, rev, id, "2032-01-01T08:00:00Z")
		}()
	}
	close(start)
	one, two := <-results, <-results
	if one.status != 200 {
		one, two = two, one
	}
	check(one, 200)
	require.Contains(t, check(two, 409), "slot_unavailable")
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedule_mutation_requests WHERE operation='move-lock'").Scan(&count))
	require.Zero(t, count)
}
