package service

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMoveBufferHash(t *testing.T) {
	start := time.Date(2032, 1, 1, 9, 0, 0, 0, time.UTC)
	legacy := sha256.Sum256([]byte("7|2032-01-01T09:00:00Z"))
	require.Equal(t, legacy, moveHash(7, start, 0))
	require.NotEqual(t, legacy, moveHash(7, start, 5))
	require.NotEqual(t, moveHash(7, start, 5), moveHash(7, start, 10))
}

func TestMoveDetails(t *testing.T) {
	start := time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC)
	item := Schedule{StartAt: start, Status: "confirmed"}
	duration, zone, err := moveDetails(&item)
	require.NoError(t, err)
	require.Equal(t, 30*time.Minute, duration)
	require.Equal(t, time.UTC, zone)
	item.Timezone = "America/New_York"
	end := start.Add(time.Hour)
	item.EndAt = &end
	duration, zone, err = moveDetails(&item)
	require.NoError(t, err)
	require.Equal(t, time.Hour, duration)
	require.Equal(t, 1, start.In(zone).Hour())
	require.Equal(t, 3, end.In(zone).Hour())
	for _, invalid := range []Schedule{{Status: "tentative"}, {Status: "cancelled"}, {Status: "confirmed", AllDay: true}, {Status: "confirmed", Timezone: "Bad/zone"}} {
		_, _, err := moveDetails(&invalid)
		require.ErrorIs(t, err, ErrMoveNotSupported)
	}
	for _, length := range []time.Duration{0, time.Second, 90 * time.Second, 721 * time.Minute} {
		end = start.Add(length)
		_, _, err := moveDetails(&item)
		require.ErrorIs(t, err, ErrMoveNotSupported)
	}
}

func TestMovePreservesGapButSkipsOriginalStart(t *testing.T) {
	start := time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC)
	until := start.Add(3 * time.Hour)
	got, err := freeSlotsWithBuffer(nil, start, until, time.Hour, start, 0)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{{start.Add(time.Minute), start.Add(61 * time.Minute), until}}, got)
	got, err = freeSlotsWithBuffer(nil, start, start.Add(time.Hour), time.Hour, start, 0)
	require.NoError(t, err)
	require.Empty(t, got)
}
