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
func (s *Service) Availability(ctx context.Context, userID uuid.UUID, date string, start, end time.Time, duration time.Duration) ([]FreeSlot, error) {
	blocks, err := s.q.ListAvailabilityBlocks(ctx, repo.ListAvailabilityBlocksParams{
		UserID:      idBytes(userID),
		DisplayDate: dateBound(date),
		WindowStart: sql.NullTime{Time: start, Valid: true},
		WindowEnd:   end,
		OpenAfter:   start.Add(-defaultBusyDuration),
		Limit:       maxAvailabilityBlocks + 1,
	})
	if err != nil {
		return nil, err
	}
	return freeSlots(blocks, start, end, duration)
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
