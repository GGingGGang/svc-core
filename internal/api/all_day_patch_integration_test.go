//go:build integration

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAllDaySeriesPatchRejectsTimeOnlyWithoutMutation(t *testing.T) {
	srv, jwks, db := setupServerWithPublisherWorker(t, nil, nil, false)
	owner := uuid.New()
	token := jwks.mint(t, owner.String(), time.Hour)
	start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 7)
	date := func(days int) string { return start.AddDate(0, 0, days).Format("2006-01-02") }
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{
		"title": "All-day series", "all_day": true, "timezone": "UTC", "start_date": date(0), "end_date": date(1),
		"recurrence": map[string]any{"frequency": "DAILY", "interval": 1, "count": 2},
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	var first scheduleJSON
	require.NoError(t, json.Unmarshal(body, &first))
	path := srv.URL + "/schedules/" + first.ID

	checkState := func(revision, events int) {
		t.Helper()
		var rows, count int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules WHERE user_id=? AND revision=?", owner[:], revision).Scan(&rows))
		require.Equal(t, 2, rows)
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM event_outbox e JOIN schedules s ON s.id=e.schedule_id WHERE s.user_id=?", owner[:]).Scan(&count))
		require.Equal(t, events, count)
	}
	checkState(1, 2)
	for _, scope := range []string{"this", "following"} {
		for _, patch := range []map[string]any{
			{"start_at": start.Add(time.Hour)},
			{"end_at": start.Add(2 * time.Hour)},
			{"end_at": nil},
			{"start_at": start.Add(time.Hour), "end_at": start.Add(2 * time.Hour), "all_day": true, "title": "Must not persist"},
		} {
			patch["scope"] = scope
			status, body = doRequest(t, srv.Client(), http.MethodPatch, path, token, patch)
			require.Equal(t, http.StatusBadRequest, status, string(body))
			require.Contains(t, string(body), "start_date")
			checkState(1, 2)
		}
	}

	status, body = doRequest(t, srv.Client(), http.MethodPatch, path, token, map[string]any{
		"scope": "following", "timezone": "UTC", "start_date": date(2), "end_date": date(3),
	})
	require.Equal(t, http.StatusOK, status, string(body))
	checkState(2, 4)
	for _, day := range []int{2, 3} {
		var matched int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules WHERE user_id=? AND all_day=1 AND start_date=? AND end_date=?", owner[:], date(day), date(day+1)).Scan(&matched))
		require.Equal(t, 1, matched)
	}
}
