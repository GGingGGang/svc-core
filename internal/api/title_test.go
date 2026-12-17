package api

import (
	"github.com/google/uuid"
	"strings"
	"testing"
	"time"
)

func TestNormalizeTitle(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
		valid bool
	}{
		{"  회의  ", "회의", true},
		{" \t\n ", "", false},
		{strings.Repeat("한", 255), strings.Repeat("한", 255), true},
		{strings.Repeat("한", 256), strings.Repeat("한", 256), false},
	} {
		got, valid := normalizeTitle(tc.input)
		if got != tc.want || valid != tc.valid {
			t.Errorf("normalizeTitle(%q) = (%q, %v), want (%q, %v)", tc.input, got, valid, tc.want, tc.valid)
		}
	}
}

func TestScheduleCursorIsBoundToFilters(t *testing.T) {
	start := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	id := uuid.New()
	filter := listFilterHash("user", start.Add(-time.Hour), start.Add(time.Hour), nil, "review", "UTC", "")
	if filter != "454e2fe3f26f274e8a04d7f2c8a93609b9bfbd9a5324d274a7b4dd0fadf8e630" {
		t.Fatal("legacy unfiltered cursor hash changed")
	}
	token := encodeScheduleCursor(start, id, filter)
	cursor, err := decodeScheduleCursor(token, filter)
	if err != nil || cursor.ID != id || !cursor.StartAt.Equal(start) {
		t.Fatalf("cursor round trip = (%v, %v), want (%v, %v)", cursor, err, id, start)
	}
	if _, err := decodeScheduleCursor(token, filter+"changed"); err == nil {
		t.Fatal("cursor with different filters must be rejected")
	}
	if _, err := decodeScheduleCursor("invalid", filter); err == nil {
		t.Fatal("malformed cursor must be rejected")
	}
}

func TestScheduleSourceQuery(t *testing.T) {
	for _, source := range []string{"", "manual", "ai", "ics"} {
		raw := "q=100%25_"
		if source != "" {
			raw += "&source=" + source
		}
		q, got, err := scheduleListQuery(raw)
		if err != nil || got != source || q.Get("q") != "100%_" {
			t.Errorf("%s: got query %v, source %q, err %v", raw, q, got, err)
		}
	}
	for _, raw := range []string{"source", "source=", "source=AI", "source=other", "source=+ai", "source=ai&source=ai", "source=ics&source=manual", "source=%zz"} {
		if _, _, err := scheduleListQuery(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestScheduleSourceCursor(t *testing.T) {
	start := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	hash := func(source string) string {
		return listFilterHash("user", start, start.Add(time.Hour), nil, "review", "UTC", source)
	}
	sources := []string{"", "manual", "ai", "ics"}
	for _, source := range sources {
		token := encodeScheduleCursor(start, uuid.New(), hash(source))
		for _, next := range sources {
			if _, err := decodeScheduleCursor(token, hash(next)); (err == nil) != (source == next) {
				t.Errorf("cursor from %q for %q: %v", source, next, err)
			}
		}
	}
}

func TestScheduleInputError(t *testing.T) {
	start := time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)
	before, after := start.Add(-time.Second), start.Add(time.Second)
	for _, tc := range []struct {
		name, description, location string
		end                         *time.Time
		want                        string
	}{
		{name: "nullable end"},
		{name: "valid unicode limits", description: strings.Repeat("😀", 10000), location: strings.Repeat("가", 255), end: &after},
		{name: "description over limit", description: strings.Repeat("😀", 10001), want: "description must contain at most 10000 characters"},
		{name: "location over limit", location: strings.Repeat("가", 256), want: "location must contain at most 255 characters"},
		{name: "equal end", end: &start, want: "end_at must be at least 1ms after start_at"},
		{name: "earlier end", end: &before, want: "end_at must be at least 1ms after start_at"},
		{name: "submillisecond gap", end: timePtr(start.Add(time.Microsecond)), want: "end_at must be at least 1ms after start_at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scheduleInputError(&tc.description, &tc.location, start, tc.end)
			if got != tc.want {
				t.Fatalf("scheduleInputError() = %q, want %q", got, tc.want)
			}
		})
	}
}

func timePtr(v time.Time) *time.Time { return &v }
