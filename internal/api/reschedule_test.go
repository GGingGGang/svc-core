package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBufferMinutes(t *testing.T) {
	const availability = "date=2032-01-01&timezone=UTC&start_time=09:00&end_time=12:00&duration_minutes=30"
	query := func(suffix string) (string, error) {
		window, err := parseAvailability(availability + suffix)
		if err != nil {
			return "", err
		}
		data, err := json.Marshal(window)
		return string(data), err
	}
	plain, err := query("")
	require.NoError(t, err)
	require.NotContains(t, plain, "buffer_minutes")
	for _, value := range []string{"0", "15", "120"} {
		encoded, err := query("&buffer_minutes=" + value)
		require.NoError(t, err)
		require.Contains(t, encoded, `"buffer_minutes":`+value)
	}
	for _, bad := range []string{"", "-1", "121", "15.5", "%2B1", "0&buffer_minutes=0", "1e1"} {
		_, err := query("&buffer_minutes=" + bad)
		require.Error(t, err, bad)
	}
	const field = `"start_at":"2032-01-01T09:00:00Z"`
	for _, bad := range []string{"null", "-1", "121", "1.0", "true", `"15"`, "1e1", `30,"buffer_minutes":0`} {
		_, _, ok := readMove(strings.NewReader("{" + field + `,"buffer_minutes":` + bad + "}"))
		require.False(t, ok, bad)
	}
	for body, want := range map[string]int{"{" + field + "}": 0, "{" + field + `,"buffer_minutes":0}`: 0, `{"buffer_minutes": 120,` + field + "}": 120} {
		_, got, ok := readMove(strings.NewReader(body))
		require.True(t, ok, body)
		require.Equal(t, want, got)
	}
}

func TestBufferedWindowStaysInDatabaseRange(t *testing.T) {
	for _, value := range []string{
		"date=9999-12-31&start_time=21:00&end_time=23:30",
		"date=1000-01-01&start_time=00:45&end_time=12:00",
	} {
		query := value + "&timezone=UTC&duration_minutes=30"
		_, err := parseAvailability(query)
		require.NoError(t, err)
		_, err = parseAvailability(query + "&buffer_minutes=30")
		require.Error(t, err)
	}
}

func TestMoveStart(t *testing.T) {
	for _, value := range []string{"2028-02-29T23:59:00Z", "2028-02-29T23:59:00.000Z"} {
		at, _, ok := readMove(strings.NewReader(`{"start_at":"` + value + `"}`))
		require.True(t, ok)
		require.Equal(t, time.Date(2028, 2, 29, 23, 59, 0, 0, time.UTC), at)
	}
	for _, raw := range []string{
		`{}`, `null`, `{"start_at":null}`, `{"START_AT":"2028-02-29T23:59:00Z"}`,
		`{"start_at":"2028-02-29T23:59:00Z","title":"new"}`, `{"start_at":"2028-02-29T23:59:00Z","start_at":"2028-02-29T23:59:00Z"}`,
		`{"start_at":"2028-02-29T23:59:00Z"}{}`, `{"start_at":"2028-02-29T23:59:00Z"`,
		`{"start_at":"2028-02-29T23:59:00+09:00"}`, `{"start_at":"2028-02-29T23:59:01Z"}`, `{"start_at":"2028-02-29T23:59:00.0000000001Z"}`,
		`{"start_at":"2027-02-29T23:59:00Z"}`, `{"start_at":"2028-02-29T24:00:00Z"}`,
	} {
		_, _, ok := readMove(strings.NewReader(raw))
		require.False(t, ok, raw)
	}
}

func TestMovingAvailabilityParams(t *testing.T) {
	const base = "date=2030-01-01&start_time=09:00&end_time=12:00&duration_minutes=60&timezone=UTC"
	const id = "&moving_id=019B44AC-DD00-7000-8000-000000000001"
	const revision = "&moving_revision=5"
	for _, bad := range []string{id, revision, id + id + revision, id + revision + revision, "&moving_id=oops" + revision, id + "&moving_revision=0", id + "&moving_revision=-2", id + "&moving_revision=1.5"} {
		_, err := parseAvailability(base + bad)
		require.Error(t, err, bad)
	}
	plain, err := parseAvailability(base)
	require.NoError(t, err)
	original, err := json.Marshal(plain)
	require.NoError(t, err)
	require.NotContains(t, string(original), "moving_")
	moving, err := parseAvailability(base + id + revision)
	require.NoError(t, err)
	body, err := json.Marshal(moving)
	require.NoError(t, err)
	require.Contains(t, string(body), `"moving_id":"019b44ac-dd00-7000-8000-000000000001"`)
	require.Contains(t, string(body), `"moving_revision":5`)
}
