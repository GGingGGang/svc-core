package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWeekReviewWindow(t *testing.T) {
	for _, tc := range []struct {
		date, zone, start string
		hours             int
	}{
		{"2026-01-01", "Asia/Seoul", "2025-12-31T15:00:00Z", 168},
		{"2026-03-08", "America/New_York", "2026-03-08T05:00:00Z", 167},
		{"2026-11-01", "America/New_York", "2026-11-01T04:00:00Z", 169},
		// Midnight itself was skipped in Brazil and repeated in Cuba.
		{"2018-11-04", "America/Sao_Paulo", "2018-11-04T03:00:00Z", 167},
		{"2024-11-03", "America/Havana", "2024-11-03T04:00:00Z", 169},
		{"2011-12-30", "Pacific/Apia", "2011-12-30T10:00:00Z", 144},
	} {
		t.Run(tc.zone+tc.date, func(t *testing.T) {
			w, err := parseWeekReview("from_date=" + tc.date + "&timezone=" + tc.zone)
			require.NoError(t, err)
			require.Equal(t, tc.start, w.boundaries[0].Format(time.RFC3339))
			require.Equal(t, time.Duration(tc.hours)*time.Hour, w.boundaries[7].Sub(w.boundaries[0]))
		})
	}
}

func TestWeekReviewInvalidInput(t *testing.T) {
	const valid = "from_date=2026-01-01&timezone=UTC"
	for _, raw := range []string{
		"", "from_date=2026-01-01", "timezone=UTC", valid + "&timezone=UTC", valid + "&from_date=2026-01-01",
		"from_date=2026-01-01&timezone=", "from_date=2026-01-01&timezone=Local", "from_date=2026-01-01&timezone=invalid",
		"from_date=2026-02-29&timezone=UTC", "from_date=9999-12-28&timezone=UTC", "from_date=2026-1-1&timezone=UTC",
	} {
		_, err := parseWeekReview(raw)
		require.Error(t, err, raw)
	}
}
