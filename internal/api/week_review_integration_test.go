//go:build integration

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GGingGGang/svc-core/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWeekReviewIntegration(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	id, other := uuid.New(), uuid.New()
	token := jwks.mint(t, id.String(), time.Hour)
	get := func(user, query string, want int) []byte {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules/week-review?"+query, user, nil)
		require.Equal(t, want, status, string(body))
		return body
	}
	const query = "from_date=2026-03-08&timezone=America%2FNew_York"
	get("", query, 401)
	get(token, query+"&timezone=UTC", 400)
	get(token, "from_date=2026-02-30&timezone=UTC", 400)
	get(token, "from_date=2026-01-01&timezone=Unknown", 400)
	insert := func(owner uuid.UUID, title, start string, end any, status string) uuid.UUID {
		t.Helper()
		event := uuid.New()
		_, err := db.Exec("INSERT INTO schedules (id,user_id,title,start_at,end_at,status) VALUES (?,?,?,?,?,?)", event[:], owner[:], title, start, end, status)
		require.NoError(t, err)
		return event
	}
	const begin = "2026-03-08 05:00:00"
	const finish = "2026-03-09 04:00:00"
	insert(other, "private", begin, finish, "confirmed")
	insert(id, "cancelled", begin, finish, "cancelled")
	insert(id, "tentative", begin, finish, "tentative")
	insert(id, "past", "2026-03-08 04:30:00", nil, "confirmed")
	insert(id, "next week", "2026-03-15 04:00:00", nil, "confirmed")
	carry := insert(id, "carry", "2026-03-08 04:45:00", nil, "confirmed")
	full := insert(id, "full", begin, finish, "confirmed")
	insert(id, "third", "2026-03-08 05:10:00", "2026-03-08 05:25:00", "confirmed")
	insert(id, "fourth", "2026-03-08 05:20:00", "2026-03-08 05:30:00", "confirmed")
	_, err := db.Exec("INSERT INTO schedules (id,user_id,title,start_at,all_day,start_date,end_date,status) VALUES (UUID_TO_BIN(UUID()),?,'all day',?,1,'2026-03-08','2026-03-10','confirmed'),(UUID_TO_BIN(UUID()),?,'pending',?,1,'2026-03-09','2026-03-10','tentative')", id[:], begin, id[:], begin)
	require.NoError(t, err)
	body := get(token, query, 200)
	require.NotContains(t, string(body), "private")
	var response struct {
		From     string              `json:"from_date"`
		Timezone string              `json:"timezone"`
		Days     []service.ReviewDay `json:"days"`
	}
	require.NoError(t, json.Unmarshal(body, &response))
	require.Equal(t, "2026-03-08", response.From)
	require.Equal(t, "America/New_York", response.Timezone)
	require.Len(t, response.Days, 7)
	first := response.Days[0]
	require.Equal(t, 5, first.ConfirmedCount)
	require.Equal(t, 1, first.TentativeCount)
	require.Equal(t, 1, first.AllDayCount)
	require.Equal(t, 23*60, first.BusyMinutes)
	require.Equal(t, 30, first.OverlapMinutes)
	require.True(t, first.HasMoreConflicts)
	require.Len(t, first.Conflicts, 3)
	require.Equal(t, carry, first.Conflicts[0].ID)
	require.Nil(t, first.Conflicts[0].EndAt)
	require.Equal(t, full, first.Conflicts[1].ID)
	require.Equal(t, "third", first.Conflicts[2].Title)
	require.Equal(t, service.ReviewDay{Date: "2026-03-09", ConfirmedCount: 1, TentativeCount: 1, AllDayCount: 1, Conflicts: []service.ReviewConflict{}}, response.Days[1])
	require.Equal(t, service.ReviewDay{Date: "2026-03-14", Conflicts: []service.ReviewConflict{}}, response.Days[6])

	// Seven in-range rows above. A rejected week must never return a partial summary.
	insertSQL := "INSERT INTO schedules (id,user_id,title,start_at,status) VALUES "
	stmt := "(UUID_TO_BIN(UUID()),?,'pending','2026-03-10 12:00:00','tentative')"
	args := make([]any, 4993)
	for i := range args {
		args[i] = id[:]
	}
	_, err = db.Exec(insertSQL+strings.Repeat(stmt+",", len(args)-1)+stmt, args...)
	require.NoError(t, err)
	get(token, query, 200)
	insert(id, "excess", begin, finish, "tentative")
	rejected := string(get(token, query, 422))
	require.Contains(t, rejected, "week_review_limit_exceeded")
	require.NotContains(t, rejected, `"days"`)
}
