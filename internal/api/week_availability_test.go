package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GGingGGang/svc-core/internal/service"
	"github.com/stretchr/testify/require"
)

func TestWeekAvailabilityNormalizesAndKeepsValidDays(t *testing.T) {
	const q = "date=2026-03-07&timezone=America%2FNew_York&start_time=02:30&end_time=04:00&duration_minutes=30&buffer_minutes=0&weekdays=7%2C1%2C6"
	week, err := parseWeekAvailability(q)
	require.NoError(t, err)
	require.Equal(t, []int{1, 6, 7}, week.Weekdays)
	require.Len(t, week.queries, 2)
	require.Equal(t, "2026-03-07T07:30:00Z", week.queries[0].Start.Format(time.RFC3339))
	require.Equal(t, "2026-03-09T06:30:00Z", week.queries[1].Start.Format(time.RFC3339))
	encoded, err := json.Marshal(week)
	require.NoError(t, err)
	require.JSONEq(t, `{"date":"2026-03-07","timezone":"America/New_York","start_time":"02:30","end_time":"04:00","duration_minutes":30,"buffer_minutes":0,
	"weekdays":[1,6,7],"days":[{"date":"2026-03-07","slots":[]},{"date":"2026-03-08","slots":[],"error":"nonexistent_local_time"},{"date":"2026-03-09","slots":[]}]}`, string(encoded))
	fall, err := parseWeekAvailability("date=2026-11-01&timezone=America/New_York&start_time=00:00&end_time=01:30&duration_minutes=30&weekdays=7")
	require.NoError(t, err)
	require.Empty(t, fall.queries)
	require.Equal(t, "ambiguous_local_time", fall.Days[0].Error)
	require.Nil(t, fall.BufferMinutes)
	fold, err := parseWeekAvailability("date=2026-11-01&timezone=America/New_York&start_time=00:00&end_time=04:00&duration_minutes=60&weekdays=7")
	require.NoError(t, err)
	start := fold.queries[0].Start.Add(90 * time.Minute)
	slots := fold.formatSlots([]service.FreeSlot{{StartAt: start, EndAt: start.Add(time.Hour), AvailableUntil: fold.queries[0].End}})
	require.Equal(t, "earlier", slots[0].StartFold)
	require.Equal(t, "later", slots[0].EndFold)
}

func TestWeekAvailabilityInputs(t *testing.T) {
	const q = "date=2026-12-29&timezone=UTC&start_time=09:00&end_time=10:00&duration_minutes=60"
	for _, suffix := range []string{"", "&weekdays=", "&weekdays=0", "&weekdays=8", "&weekdays=1,1", "&weekdays=01", "&weekdays=1,", "&weekdays=1,+2", "&weekdays=7&weekdays=6", "&weekdays=2&timezone=UTC", "&weekdays=2&buffer_minutes=121", "&weekdays=2&moving_id=019b44ac-dd00-7000-8000-000000000001&moving_revision=1", "&weekdays=2&q=", "&weekdays=1&%zz"} {
		_, err := parseWeekAvailability(q + suffix)
		require.Error(t, err, suffix)
	}
	week, err := parseWeekAvailability(q + "&weekdays=1,2,3,4,5,6,7")
	require.NoError(t, err)
	require.Len(t, week.queries, 7)
	require.Equal(t, "2027-01-04", week.Days[6].Date)
	for _, raw := range []string{
		strings.Replace(q, "2026-12-29", "9999-12-26", 1) + "&weekdays=1",
		"date=1000-01-01&timezone=UTC&start_time=00:30&end_time=02:00&duration_minutes=1&buffer_minutes=1&weekdays=1,2,3,4,5,6,7",
		"date=9999-12-25&timezone=UTC&start_time=22:30&end_time=23:59&duration_minutes=1&buffer_minutes=2&weekdays=1,2,3,4,5,6,7",
	} {
		_, err := parseWeekAvailability(raw)
		require.Error(t, err, raw)
	}
}
