package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseICSImportParsesTimedAndAllDayEvents(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:one\r\nDTSTART;TZID=America/Los_Angeles:20261031T090000\r\nDTEND;TZID=America/Los_Angeles:20261031T100000\r\nSUMMARY:Review\\, planning\r\nDESCRIPTION:Line one\\nLine two\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:two\r\nDTSTART;VALUE=DATE:20261101\r\nDTEND;VALUE=DATE:20261103\r\nSUMMARY:Conference\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	items, err := parseICSImport(data)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Empty(t, items[0].Issues)
	require.Equal(t, "Review, planning", items[0].Title)
	require.Equal(t, "Line one\nLine two", *items[0].Description)
	require.Equal(t, "America/Los_Angeles", items[0].Timezone)
	require.False(t, items[0].AllDay)
	require.Equal(t, "2026-11-01", *items[1].StartDate)
	require.Equal(t, "2026-11-03", *items[1].EndDate)
	require.True(t, items[1].AllDay)
}

func TestParseICSImportReportsUnsupportedAndInvalidItems(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:repeat\nDTSTART:20260101T090000Z\nDTEND:20260101T100000Z\nSUMMARY:Repeat\nRRULE:FREQ=DAILY\nEND:VEVENT\nBEGIN:VEVENT\nDTSTART;TZID=America/New_York:20260308T023000\nSUMMARY:Missing wall time\nEND:VEVENT\nEND:VCALENDAR\n")
	items, err := parseICSImport(data)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Contains(t, items[0].Issues, "unsupported_property:rrule")
	require.Contains(t, items[1].Issues, "invalid_dtstart:local_time")
}

func TestParseICSImportRejectsMalformedCalendarAndTooManyEvents(t *testing.T) {
	_, err := parseICSImport([]byte("not a calendar"))
	require.Error(t, err)
	data := "BEGIN:VCALENDAR\n"
	for index := 0; index < 101; index++ {
		data += "BEGIN:VEVENT\nDTSTART:20260101T090000Z\nSUMMARY:Event\nEND:VEVENT\n"
	}
	data += "END:VCALENDAR\n"
	_, err = parseICSImport([]byte(data))
	require.ErrorContains(t, err, "100 events")
}

func TestParseICSImportReportsDuplicateAndMalformedFields(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\nVERSION:2.0\nBEGIN:VEVENT\nDTSTART;VALUE=DATE:20261001\nDTSTART;VALUE=DATE:20261002\nSUMMARY:Duplicate start\nDTEND;VALUE=DATE;BROKEN:20261003\nEND:VEVENT\nBEGIN:VEVENT\nDTSTART;VALUE=DATE:20261004\nSUMMARY:No end\nEND:VEVENT\nEND:VCALENDAR\n")
	items, err := parseICSImport(data)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Contains(t, items[0].Issues, "duplicate_property:dtstart")
	require.Contains(t, items[0].Issues, "malformed_parameter:dtend")
	require.Empty(t, items[1].Issues)
	require.Equal(t, "2026-10-05", *items[1].EndDate, "all-day events without DTEND default to one day")
}
