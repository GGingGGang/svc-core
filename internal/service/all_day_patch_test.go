package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAllDayPatchTimeInputs(t *testing.T) {
	start, end := "2035-02-01", "2035-02-02"
	midnight := time.Date(2035, 2, 1, 0, 0, 0, 0, time.UTC)
	next := midnight.Add(24 * time.Hour)
	before := &Schedule{AllDay: true, Timezone: "UTC", StartDate: &start, EndDate: &end, StartAt: midnight, EndAt: &next}
	newStart := midnight.Add(10 * time.Hour)
	newEnd := newStart.Add(time.Hour)
	endPtr := &newEnd
	var clear *time.Time
	yes, no := true, false
	for name, patch := range map[string]SchedulePatch{
		"start":     {StartAt: &newStart},
		"end":       {EndAt: &endPtr},
		"clear end": {EndAt: &clear},
		"both":      {AllDay: &yes, StartAt: &newStart, EndAt: &endPtr},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := mergeSchedulePatchFields(before, patch)
			require.ErrorIs(t, err, ErrAllDayDatesRequired)
		})
	}

	title := "Renamed"
	fields, err := mergeSchedulePatchFields(before, SchedulePatch{Title: &title})
	require.NoError(t, err)
	require.Equal(t, title, fields.Title)
	require.Equal(t, midnight, fields.StartAt)
	require.Equal(t, &next, fields.EndAt)

	zone := "Asia/Seoul"
	last := "2035-02-03"
	firstDate, lastDate := &end, &last
	localStart, localEnd := next.Add(-9*time.Hour), next.Add(15*time.Hour)
	localEndPtr := &localEnd
	fields, err = mergeSchedulePatchFields(before, SchedulePatch{
		Timezone: &zone, StartDate: &firstDate, EndDate: &lastDate,
		StartAt: &localStart, EndAt: &localEndPtr,
	})
	require.NoError(t, err)
	require.Equal(t, firstDate, fields.StartDate)
	require.Equal(t, lastDate, fields.EndDate)
	require.Equal(t, localStart, fields.StartAt)
	require.Equal(t, localEndPtr, fields.EndAt)

	fields, err = mergeSchedulePatchFields(before, SchedulePatch{AllDay: &no, StartAt: &newStart, EndAt: &endPtr})
	require.NoError(t, err)
	require.False(t, fields.AllDay)
	require.Nil(t, fields.StartDate)
	require.Nil(t, fields.EndDate)
	require.Equal(t, newStart, fields.StartAt)
	require.Equal(t, endPtr, fields.EndAt)

	fields, err = mergeSchedulePatchFields(&Schedule{StartAt: newStart, EndAt: endPtr}, SchedulePatch{AllDay: &yes, EndAt: &clear})
	require.NoError(t, err)
	require.True(t, fields.AllDay)
	require.Equal(t, &start, fields.StartDate)
	require.Equal(t, &end, fields.EndDate)
	require.Equal(t, midnight, fields.StartAt)
	require.Equal(t, &next, fields.EndAt)
}
