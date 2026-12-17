package service

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/GGingGGang/svc-core/internal/repo"
	"github.com/google/uuid"
)

const (
	maxWeekReviewRows   = 5000
	maxConflictExamples = 3
)

var ErrWeekReviewLimit = errors.New("week review exceeds 5000 schedules")

type ReviewConflict struct {
	ID      uuid.UUID  `json:"id"`
	Title   string     `json:"title"`
	StartAt time.Time  `json:"start_at"`
	EndAt   *time.Time `json:"end_at"`
}

type ReviewDay struct {
	Date             string           `json:"date"`
	ConfirmedCount   int              `json:"confirmed_count"`
	TentativeCount   int              `json:"tentative_count"`
	AllDayCount      int              `json:"all_day_count"`
	BusyMinutes      int              `json:"busy_minutes"`
	OverlapMinutes   int              `json:"overlap_minutes"`
	Conflicts        []ReviewConflict `json:"conflicts"`
	HasMoreConflicts bool             `json:"has_more_conflicts"`
}

// firstDate is a date label at UTC midnight. The eight boundaries are actual
// instants in the display zone, including the exclusive end of the last day.
func (s *Service) WeekReview(ctx context.Context, userID uuid.UUID, firstDate time.Time, boundaries [8]time.Time) ([]ReviewDay, error) {
	rows, err := s.q.ListWeekReview(ctx, repo.ListWeekReviewParams{
		UserID:      idBytes(userID),
		FirstDate:   sql.NullTime{Time: firstDate, Valid: true},
		UntilDate:   sql.NullTime{Time: firstDate.AddDate(0, 0, 7), Valid: true},
		WindowStart: sql.NullTime{Time: boundaries[0], Valid: true},
		WindowEnd:   boundaries[7],
		OpenAfter:   boundaries[0].Add(-defaultBusyDuration),
		Limit:       maxWeekReviewRows + 1,
	})
	if err != nil {
		return nil, err
	}
	return summarizeWeek(firstDate, boundaries, rows)
}

func summarizeWeek(firstDate time.Time, boundaries [8]time.Time, rows []*repo.ListWeekReviewRow) ([]ReviewDay, error) {
	if len(rows) > maxWeekReviewRows {
		return nil, ErrWeekReviewLimit
	}
	days := make([]ReviewDay, 7)
	timed := make([]reviewInterval, 0, len(rows))
	for i := range days {
		date := firstDate.AddDate(0, 0, i)
		day := &days[i]
		day.Date = date.Format(time.DateOnly)
		day.Conflicts = []ReviewConflict{}
		timed = timed[:0]
		for _, row := range rows {
			if row.Status != repo.SchedulesStatusConfirmed && row.Status != repo.SchedulesStatusTentative {
				continue
			}
			if row.AllDay {
				if date.Before(row.StartDate.Time) || !date.Before(row.EndDate.Time) {
					continue
				}
				if row.Status == repo.SchedulesStatusConfirmed {
					day.AllDayCount++
				}
			} else {
				start, end := row.StartAt, effectiveBusyEnd(row.StartAt, row.EndAt)
				if start.Before(boundaries[i]) {
					start = boundaries[i]
				}
				if end.After(boundaries[i+1]) {
					end = boundaries[i+1]
				}
				if !start.Before(end) {
					continue
				}
				if row.Status == repo.SchedulesStatusConfirmed {
					timed = append(timed, reviewInterval{start, end, row})
				}
			}
			if row.Status == repo.SchedulesStatusConfirmed {
				day.ConfirmedCount++
			} else {
				day.TentativeCount++
			}
		}
		if err := day.summarizeIntervals(timed); err != nil {
			return nil, err
		}
	}
	return days, nil
}

type reviewInterval struct {
	start, end time.Time
	row        *repo.ListWeekReviewRow
}

// Intervals retain SQL's (start_at,id) order after clipping. The portion of
// each interval before busyEnd overlaps a prior event. Merge those portions
// too, so three simultaneous events contribute the same minutes only once.
func (day *ReviewDay) summarizeIntervals(intervals []reviewInterval) error {
	var busy, overlap time.Duration
	var busyEnd, overlapEnd time.Time
	for i, event := range intervals {
		overlapsEarlier := event.start.Before(busyEnd)
		overlapsLater := i+1 < len(intervals) && intervals[i+1].start.Before(event.end)
		if overlapsEarlier {
			end := event.end
			if busyEnd.Before(end) {
				end = busyEnd
			}
			overlap += extendUnion(&overlapEnd, event.start, end)
		}
		busy += extendUnion(&busyEnd, event.start, event.end)
		if !overlapsEarlier && !overlapsLater {
			continue
		}
		if len(day.Conflicts) == maxConflictExamples {
			day.HasMoreConflicts = true
			continue
		}
		id, err := toUUID(event.row.ID)
		if err != nil {
			return err
		}
		conflict := ReviewConflict{ID: id, Title: event.row.Title, StartAt: event.row.StartAt.UTC()}
		if event.row.EndAt.Valid {
			end := event.row.EndAt.Time.UTC()
			conflict.EndAt = &end
		}
		day.Conflicts = append(day.Conflicts, conflict)
	}
	day.BusyMinutes = int((busy + time.Minute - 1) / time.Minute)
	day.OverlapMinutes = int((overlap + time.Minute - 1) / time.Minute)
	return nil
}

// Return only the part of a start-ordered interval not counted previously.
func extendUnion(until *time.Time, start, end time.Time) time.Duration {
	if !end.After(*until) {
		return 0
	}
	if start.Before(*until) {
		start = *until
	}
	*until = end
	return end.Sub(start)
}
