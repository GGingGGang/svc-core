package api

import (
	"testing"
	"time"
)

func TestAllDayTimeInput(t *testing.T) {
	local, localEnd := "2030-01-01T09:00:00", "2030-01-01T10:00:00"
	date, endDate := "2030-01-01", "2030-01-02"
	absolute := time.Date(2029, 12, 31, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		input createScheduleRequest
		valid bool
	}{
		{"local start", createScheduleRequest{AllDay: true, LocalStartAt: &local}, false},
		{"local range", createScheduleRequest{AllDay: true, LocalStartAt: &local, LocalEndAt: &localEnd}, false},
		{"local end", createScheduleRequest{AllDay: true, StartAt: &absolute, LocalEndAt: &localEnd}, false},
		{"dates with local start", createScheduleRequest{AllDay: true, StartDate: &date, EndDate: &endDate, LocalStartAt: &local}, false},
		{"date range", createScheduleRequest{AllDay: true, StartDate: &date, EndDate: &endDate}, true},
		{"legacy absolute", createScheduleRequest{AllDay: true, StartAt: &absolute}, true},
		{"timed local range", createScheduleRequest{LocalStartAt: &local, LocalEndAt: &localEnd}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Preview and recurring creation use this same resolver as a single event.
			_, _, start, end, err := resolveRecurrenceAnchorTimes(tc.input, "Asia/Seoul")
			if !tc.valid {
				if err != errInvalidTimeFields {
					t.Fatalf("want invalid fields, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.input.AllDay && (start == nil || end == nil || *start != date || *end != endDate) {
				t.Fatal("missing or incorrect all-day date range")
			}
			if !tc.input.AllDay && (start != nil || end != nil) {
				t.Fatal("timed input gained date fields")
			}
		})
	}
}

func TestResolveLocalDateTimeDSTBoundaries(t *testing.T) {
	t.Run("nonexistent spring-forward time is rejected", func(t *testing.T) {
		if _, err := resolveLocalDateTime("2026-03-08T02:30:00", "America/New_York", ""); err != errNonexistentLocalTime {
			t.Fatalf("got %v, want nonexistent local time", err)
		}
	})
	t.Run("fall-back time requires an explicit fold", func(t *testing.T) {
		value := "2026-11-01T01:30:00"
		if _, err := resolveLocalDateTime(value, "America/New_York", ""); err != errAmbiguousLocalTime {
			t.Fatalf("got %v, want ambiguous local time", err)
		}
		earlier, err := resolveLocalDateTime(value, "America/New_York", "earlier")
		if err != nil {
			t.Fatal(err)
		}
		later, err := resolveLocalDateTime(value, "America/New_York", "later")
		if err != nil {
			t.Fatal(err)
		}
		if later.Sub(earlier) != time.Hour {
			t.Fatalf("fold instants differ by %s, want 1h", later.Sub(earlier))
		}
	})
	t.Run("unique local time resolves to its UTC instant", func(t *testing.T) {
		got, err := resolveLocalDateTime("2026-02-01T09:00:00", "Asia/Seoul", "")
		if err != nil {
			t.Fatal(err)
		}
		want := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})
}
