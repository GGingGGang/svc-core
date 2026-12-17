package service

import (
	"database/sql"
	"testing"
	"time"

	"github.com/GGingGGang/svc-core/internal/repo"
	"github.com/stretchr/testify/require"
)

func freeSlots(blocks []*repo.ListAvailabilityBlocksRow, start, end time.Time, duration time.Duration) ([]FreeSlot, error) {
	return freeSlotsWithBuffer(blocks, start, end, duration, time.Time{}, 0)
}

func TestAvailabilityBuffer(t *testing.T) {
	start := time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	buffer := 15 * time.Minute
	bounds := timedAvailabilityBounds(start, at(180), buffer)
	require.Equal(t, at(-15), bounds.WindowStart.Time)
	require.Equal(t, at(-45), bounds.OpenAfter)
	require.Equal(t, at(195), bounds.WindowEnd)
	find := func(rows ...*repo.ListAvailabilityBlocksRow) []FreeSlot {
		got, err := freeSlotsWithBuffer(rows, start, at(180), 30*time.Minute, time.Time{}, buffer)
		require.NoError(t, err)
		return got
	}
	require.Equal(t, []FreeSlot{{start, at(30), at(180)}}, find())
	require.Empty(t, find(&repo.ListAvailabilityBlocksRow{AllDay: true}))
	require.Equal(t, []FreeSlot{{at(5), at(35), at(45)}, {at(120), at(150), at(175)}}, find(
		&repo.ListAvailabilityBlocksRow{StartAt: at(-40)},
		&repo.ListAvailabilityBlocksRow{StartAt: at(60)},
		&repo.ListAvailabilityBlocksRow{StartAt: at(75)},
		&repo.ListAvailabilityBlocksRow{StartAt: at(190)},
	))
	require.Equal(t, []FreeSlot{{start, at(30), at(180)}}, find(
		&repo.ListAvailabilityBlocksRow{StartAt: at(-45)},
		&repo.ListAvailabilityBlocksRow{StartAt: at(195)},
	))
}

func TestFreeSlotsMergeAndRound(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	block := func(a, b int) *repo.ListAvailabilityBlocksRow {
		return &repo.ListAvailabilityBlocksRow{StartAt: at(a), EndAt: sql.NullTime{Time: at(b), Valid: true}}
	}
	busy := []*repo.ListAvailabilityBlocksRow{
		{StartAt: at(-15)}, // prior day, defaults to thirty minutes
		block(45, 90), block(50, 60), block(80, 100), block(100, 110),
		block(140, 150), block(180, 190), block(240, 250),
	}
	busy[4].EndAt.Time = at(110).Add(time.Millisecond)
	busy[6].StartAt = at(180).Add(time.Millisecond)
	got, err := freeSlots(busy, start, at(240), 30*time.Minute)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{
		{at(15), at(45), at(45)},
		// Rounding up from 110.001 makes the gap before 140 too short.
		{at(150), at(180), at(180).Add(time.Millisecond)},
		{at(190), at(220), at(240)},
	}, got)
}

func TestFreeSlotsWindowBoundaries(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	got, err := freeSlots(nil, start, end, time.Hour)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{{start, end, end}}, got)
	got, err = freeSlots(nil, start, end, time.Hour+time.Minute)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{}, got)
	got, err = freeSlots([]*repo.ListAvailabilityBlocksRow{{
		StartAt: start.Add(-time.Hour), EndAt: sql.NullTime{Time: end.Add(time.Hour), Valid: true},
	}}, start, end, time.Minute)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{}, got)
}

func TestFreeSlotsAllDayAndLimit(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	busy := make([]*repo.ListAvailabilityBlocksRow, 1001)
	for i := range busy {
		busy[i] = &repo.ListAvailabilityBlocksRow{StartAt: start}
	}
	got, err := freeSlots(busy[:1000], start, end, time.Hour)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{{start.Add(30 * time.Minute), start.Add(90 * time.Minute), end}}, got)
	got, err = freeSlots(busy, start, end, time.Hour)
	require.ErrorIs(t, err, ErrAvailabilityLimit)
	require.Nil(t, got)
	busy[999] = &repo.ListAvailabilityBlocksRow{AllDay: true, StartAt: end.Add(time.Hour)}
	got, err = freeSlots(busy[:1000], start, end, time.Hour)
	require.NoError(t, err)
	require.Equal(t, []FreeSlot{}, got)
}
