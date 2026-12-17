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
)

var ErrAvailabilityLimit = errors.New("availability exceeds 1000 confirmed schedules")

type FreeSlot struct {
	StartAt, EndAt, AvailableUntil time.Time
}

// Availability uses one bounded snapshot. A partial busy list could produce
// false openings, so the extra row is an error rather than a pagination hint.
func (s *Service) Availability(ctx context.Context, userID uuid.UUID, date, timezone string, start, end time.Time, duration time.Duration, moving *MoveTarget) ([]FreeSlot, error) {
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
	blocks, err := q.ListAvailabilityBlocks(ctx, repo.ListAvailabilityBlocksParams{
		UserID:      idBytes(userID),
		ExcludeID:   excludeID,
		FirstDate:   dateBound(date),
		LastDate:    dateBound(date),
		WindowStart: sql.NullTime{Time: start, Valid: true},
		WindowEnd:   end,
		OpenAfter:   start.Add(-defaultBusyDuration),
		Limit:       maxAvailabilityBlocks + 1,
	})
	if err != nil {
		return nil, err
	}
	if moving == nil {
		return freeSlots(blocks, start, end, duration)
	}
	return freeSlotsForMove(blocks, start, end, duration, original)
}

func effectiveBusyEnd(start time.Time, end sql.NullTime) time.Time {
	if end.Valid {
		return end.Time
	}
	return start.Add(defaultBusyDuration)
}

// SQL orders blocks by start_at. Keep the latest busy end seen so far to
// merge nested, overlapping and touching intervals in a single pass.
func freeSlots(blocks []*repo.ListAvailabilityBlocksRow, start, end time.Time, duration time.Duration) ([]FreeSlot, error) {
	return freeSlotsForMove(blocks, start, end, duration, time.Time{})
}

func freeSlotsForMove(blocks []*repo.ListAvailabilityBlocksRow, start, end time.Time, duration time.Duration, original time.Time) ([]FreeSlot, error) {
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
		if !block.StartAt.Before(end) {
			continue
		}
		offer(block.StartAt)
		until := effectiveBusyEnd(block.StartAt, block.EndAt)
		if until.After(freeFrom) {
			freeFrom = until
		}
	}
	offer(end)
	return slots, nil
}
