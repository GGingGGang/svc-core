package service

import (
	"database/sql"
	"testing"
	"time"

	"github.com/GGingGGang/svc-core/internal/repo"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWeekReviewIntervals(t *testing.T) {
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var boundaries [8]time.Time
	for i := range boundaries {
		boundaries[i] = first.AddDate(0, 0, i)
	}
	at := func(minutes int) time.Time { return first.Add(time.Duration(minutes) * time.Minute) }
	known := func(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }
	event := func(title string, a, b int) *repo.ListWeekReviewRow {
		row := &repo.ListWeekReviewRow{ID: idBytes(uuid.New()), Title: title, StartAt: at(a), Status: repo.SchedulesStatusConfirmed}
		if b > a {
			row.EndAt = known(at(b))
		}
		return row
	}
	tentative := event("tentative", 20, 70)
	tentative.Status = repo.SchedulesStatusTentative
	cancelled := event("cancelled", 21, 89)
	cancelled.Status = repo.SchedulesStatusCancelled
	day := &repo.ListWeekReviewRow{AllDay: true, StartDate: known(first), EndDate: known(at(1440)), Status: repo.SchedulesStatusConfirmed}
	pending := *day
	pending.Status = repo.SchedulesStatusTentative
	rows := []*repo.ListWeekReviewRow{
		event("left boundary", -40, 0), event("carry", -15, -15), day, &pending,
		event("long", 10, 60), tentative, cancelled, event("nested", 30, 45), event("third", 35, 50),
		event("touching", 60, 90), event("night", 1430, 1460), event("late", 1450, 1470),
	}
	days, err := summarizeWeek(first, boundaries, rows)
	require.NoError(t, err)
	require.Len(t, days, 7)
	require.Equal(t, 7, days[0].ConfirmedCount)
	require.Equal(t, 2, days[0].TentativeCount)
	require.Equal(t, 1, days[0].AllDayCount)
	require.Equal(t, 100, days[0].BusyMinutes)
	require.Equal(t, 25, days[0].OverlapMinutes)
	require.Len(t, days[0].Conflicts, 3)
	require.True(t, days[0].HasMoreConflicts)
	require.Equal(t, "carry", days[0].Conflicts[0].Title)
	require.Equal(t, at(-15), days[0].Conflicts[0].StartAt)
	require.Nil(t, days[0].Conflicts[0].EndAt)
	require.Equal(t, "long", days[0].Conflicts[1].Title)
	require.Equal(t, "nested", days[0].Conflicts[2].Title)
	require.Equal(t, 2, days[1].ConfirmedCount)
	require.Equal(t, 30, days[1].BusyMinutes)
	require.Equal(t, 10, days[1].OverlapMinutes)
	require.Len(t, days[1].Conflicts, 2)
	require.Equal(t, at(1430), days[1].Conflicts[0].StartAt)
	require.Equal(t, at(1460), *days[1].Conflicts[0].EndAt)
	require.False(t, days[1].HasMoreConflicts)
	require.Equal(t, ReviewDay{Date: "2026-01-07", Conflicts: []ReviewConflict{}}, days[6])
}

func TestWeekReviewRoundsOnlyAfterUnion(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	interval := func(a, b int) reviewInterval {
		return reviewInterval{base.Add(time.Duration(a) * time.Second), base.Add(time.Duration(b) * time.Second), &repo.ListWeekReviewRow{ID: idBytes(uuid.New())}}
	}
	var day ReviewDay
	err := day.summarizeIntervals([]reviewInterval{interval(0, 10), interval(1, 9), interval(10, 20), interval(30, 40), interval(35, 41)})
	require.NoError(t, err)
	require.Equal(t, 1, day.BusyMinutes)
	require.Equal(t, 1, day.OverlapMinutes)
	require.True(t, day.HasMoreConflicts)
}

func TestWeekReviewEqualStartsAndTouchingEnds(t *testing.T) {
	start := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)
	end := start.Add(25 * time.Hour)
	var intervals []reviewInterval
	for i := 1; i <= 3; i++ {
		id := uuid.UUID{15: byte(i)}
		intervals = append(intervals, reviewInterval{start, end, &repo.ListWeekReviewRow{ID: idBytes(id), StartAt: start}})
	}
	var day ReviewDay
	require.NoError(t, day.summarizeIntervals(intervals))
	require.Equal(t, 1500, day.BusyMinutes)
	require.Equal(t, 1500, day.OverlapMinutes)
	require.Len(t, day.Conflicts, 3)
	require.False(t, day.HasMoreConflicts)
	for i, conflict := range day.Conflicts {
		require.Equal(t, byte(i+1), conflict.ID[15])
	}
	var adjacent ReviewDay
	require.NoError(t, adjacent.summarizeIntervals([]reviewInterval{
		{start: start, end: start.Add(time.Hour)},
		{start: start.Add(time.Hour), end: end},
	}))
	require.Equal(t, 1500, adjacent.BusyMinutes)
	require.Zero(t, adjacent.OverlapMinutes)
	require.Empty(t, adjacent.Conflicts)
}

func TestWeekReviewLimit(t *testing.T) {
	days, err := summarizeWeek(time.Time{}, [8]time.Time{}, make([]*repo.ListWeekReviewRow, 5001))
	require.ErrorIs(t, err, ErrWeekReviewLimit)
	require.Nil(t, days)
}
