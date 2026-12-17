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
	maxAvailabilityBlocks = 1000
	defaultBusyDuration   = 30 * time.Minute
	MaxBufferMinutes      = 120
)

var ErrAvailabilityLimit = errors.New("availability exceeds 1000 confirmed schedules")

type FreeSlot struct {
	StartAt, EndAt, AvailableUntil time.Time
}

// Availability uses one bounded snapshot. A partial busy list could produce
// false openings, so the extra row is an error rather than a pagination hint.
func (s *Service) Availability(ctx context.Context, userID uuid.UUID, date, timezone string, start, end time.Time, duration, buffer time.Duration, moving *MoveTarget) ([]FreeSlot, error) {
	q := s.q
	var excludeID []byte
	var original time.Time
	if moving != nil {
		// Keep the revision check and the list excluding that version in one snapshot.
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		q = q.WithTx(tx)
		schedule, err := getSchedule(ctx, q, userID, moving.ID)
		if err != nil {
			return nil, err
		}
		if schedule.Revision != moving.Revision {
			return nil, ErrRevisionConflict
		}
		if schedule.SeriesID != nil {
			if err := ensureRecurringOccurrenceIsFuture(ctx, tx, userID, moving.ID); err != nil {
				return nil, err
			}
		}
		length, zone, err := moveDetails(schedule)
		if err != nil || length != duration || zone.String() != timezone {
			return nil, ErrMoveNotSupported
		}
		excludeID = idBytes(moving.ID)
		original = schedule.StartAt
	}
	return availabilityForDate(ctx, q, userID, AvailabilityDay{Date: date, Start: start, End: end}, duration, buffer, excludeID, original)
}

type AvailabilityDay struct {
	Date       string
	Start, End time.Time
}

// WeekAvailability reads only selected dates, with a per-date cap, from
// the same snapshot. Never return a partial week after a failed query.
func (s *Service) WeekAvailability(ctx context.Context, userID uuid.UUID, days []AvailabilityDay, duration, buffer time.Duration) (map[string][]FreeSlot, error) {
	results := make(map[string][]FreeSlot, len(days))
	if len(days) == 0 {
		return results, nil
	}
	if len(days) > 7 {
		return nil, ErrAvailabilityLimit
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	for _, day := range days {
		slots, err := availabilityForDate(ctx, q, userID, day, duration, buffer, nil, time.Time{})
		if err != nil {
			return nil, err
		}
		results[day.Date] = slots
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return results, nil
}

func availabilityForDate(ctx context.Context, q *repo.Queries, userID uuid.UUID, day AvailabilityDay, duration, buffer time.Duration, excludeID []byte, original time.Time) ([]FreeSlot, error) {
	params := timedAvailabilityBounds(day.Start, day.End, buffer)
	params.UserID = idBytes(userID)
	params.ExcludeID = excludeID
	params.FirstDate, params.LastDate = dateBound(day.Date), dateBound(day.Date)
	params.Limit = maxAvailabilityBlocks + 1
	blocks, err := q.ListAvailabilityBlocks(ctx, params)
	if err != nil {
		return nil, err
	}
	return freeSlotsWithBuffer(blocks, day.Start, day.End, duration, original, buffer)
}

// AvailabilityInRange includes the lookback for schedules with no explicit
// end. The expanded bounds must still be representable as MySQL DATETIME.
func AvailabilityInRange(start, end time.Time, buffer time.Duration) bool {
	return start.UTC().Add(-buffer-defaultBusyDuration).Year() >= 1000 &&
		end.UTC().Add(buffer).Year() <= 9999
}

// Both suggestions and writes must find timed neighbors outside the requested
// interval. Calendar dates for all-day events are supplied separately.
func timedAvailabilityBounds(start, end time.Time, buffer time.Duration) repo.ListAvailabilityBlocksParams {
	return repo.ListAvailabilityBlocksParams{
		WindowStart: sql.NullTime{Time: start.Add(-buffer), Valid: true},
		WindowEnd:   end.Add(buffer),
		OpenAfter:   start.Add(-buffer - defaultBusyDuration),
	}
}

func effectiveBusyEnd(start time.Time, end sql.NullTime) time.Time {
	if end.Valid {
		return end.Time
	}
	return start.Add(defaultBusyDuration)
}

// SQL orders blocks by start_at. Keep the latest busy end seen so far to
// merge nested, overlapping and touching intervals in a single pass.
func freeSlotsWithBuffer(blocks []*repo.ListAvailabilityBlocksRow, start, end time.Time, duration time.Duration, original time.Time, buffer time.Duration) ([]FreeSlot, error) {
	if len(blocks) > maxAvailabilityBlocks {
		return nil, ErrAvailabilityLimit
	}
	slots := []FreeSlot{}
	freeFrom := start
	offer := func(until time.Time) {
		at := freeFrom.Truncate(time.Minute)
		if at.Before(freeFrom) {
			at = at.Add(time.Minute)
		}
		if at.Equal(original) {
			at = at.Add(time.Minute)
		}
		if finish := at.Add(duration); !finish.After(until) {
			slots = append(slots, FreeSlot{at.UTC(), finish.UTC(), until.UTC()})
		}
	}
	for _, block := range blocks {
		if block.AllDay {
			// The query already matched the requested calendar date.
			return []FreeSlot{}, nil
		}
		busyStart := block.StartAt.Add(-buffer)
		if !busyStart.Before(end) {
			continue
		}
		offer(busyStart)
		until := effectiveBusyEnd(block.StartAt, block.EndAt).Add(buffer)
		if until.After(freeFrom) {
			freeFrom = until
		}
	}
	offer(end)
	return slots, nil
}
