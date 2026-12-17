package api

import (
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAvailabilityInput(t *testing.T) {
	params := url.Values{"date": {"2026-10-01"}, "timezone": {"Asia/Seoul"}, "start_time": {"00:00"}, "end_time": {"23:59"}, "duration_minutes": {"720"}}
	window, err := parseAvailability(params.Encode())
	require.NoError(t, err)
	require.Equal(t, "2026-09-30T15:00:00Z", window.start.Format(time.RFC3339))
	require.Equal(t, "2026-10-01T14:59:00Z", window.end.Format(time.RFC3339))
	for key, invalid := range map[string][]string{
		"date":             {"2026-02-29", "2026-1-01"},
		"timezone":         {"Local", "Bad/Zone"},
		"start_time":       {"-1:00", "0:00", "00:00:00", "23:59"},
		"end_time":         {"00:00", "24:00", "22:60"},
		"duration_minutes": {"0", "721", "-1", "1.0", "+1", " 60"},
	} {
		value := params.Get(key)
		params.Add(key, value)
		_, err = parseAvailability(params.Encode())
		require.Error(t, err)
		params.Del(key)
		_, err = parseAvailability(params.Encode())
		require.Error(t, err)
		for _, bad := range append(invalid, "") {
			params.Set(key, bad)
			_, err = parseAvailability(params.Encode())
			require.Error(t, err, "%s=%q", key, bad)
		}
		params.Set(key, value)
	}
}

func TestAvailabilityDST(t *testing.T) {
	parse := func(date, start, end string) (availabilityWindow, error) {
		return parseAvailability("timezone=America/New_York&duration_minutes=1&date=" + date + "&start_time=" + start + "&end_time=" + end)
	}
	_, err := parse("2026-03-08", "02:30", "04:00")
	require.ErrorIs(t, err, errNonexistentLocalTime)
	_, err = parse("2026-11-01", "00:00", "01:30")
	require.ErrorIs(t, err, errAmbiguousLocalTime)
	spring, err := parse("2026-03-08", "01:30", "03:30")
	require.NoError(t, err)
	require.Equal(t, time.Hour, spring.end.Sub(spring.start))
	fall, err := parse("2026-11-01", "00:30", "02:30")
	require.NoError(t, err)
	require.Equal(t, 3*time.Hour, fall.end.Sub(fall.start))
	for i, fold := range []string{"", "earlier", "later", ""} {
		at := fall.start.Add(time.Duration(i) * time.Hour)
		require.Equal(t, fold, availabilityFold(at, fall.zone))
		recovered, err := resolveLocalDateTime(at.In(fall.zone).Format("2006-01-02T15:04:05"), fall.Timezone, fold)
		require.NoError(t, err)
		require.Equal(t, at, recovered)
	}
}
