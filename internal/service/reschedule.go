package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/GGingGGang/svc-core/internal/repo"
	"github.com/google/uuid"
)

const moveOperation = "reschedule"

var (
	ErrMoveNotSupported = errors.New("schedule cannot be moved with these settings")
	ErrMoveUnchanged    = errors.New("choose a different start time")
	ErrSlotUnavailable  = errors.New("the selected time is no longer available")
)

type MoveTarget struct {
	ID       uuid.UUID
	Revision int64
}

func moveDetails(schedule *Schedule) (time.Duration, *time.Location, error) {
	if schedule.AllDay || schedule.Status != "confirmed" {
		return 0, nil, ErrMoveNotSupported
	}
	duration := defaultBusyDuration
	if schedule.EndAt != nil {
		duration = schedule.EndAt.Sub(schedule.StartAt)
	}
	zoneName := schedule.Timezone
	if zoneName == "" {
		zoneName = "UTC"
	}
	zone, err := time.LoadLocation(zoneName)
	if err != nil || zoneName == "Local" || duration < time.Minute || duration > 12*time.Hour || duration%time.Minute != 0 {
		return 0, nil, ErrMoveNotSupported
	}
	return duration, zone, nil
}

// A transaction-private key in the mutation table serializes moves for one
// owner across replicas. Its identity is independent of schedule start times.
// Acquire before the first snapshot read. On rollback the insert disappears,
// and on success we delete it in the same transaction before committing.
func lockMoveOwner(ctx context.Context, tx *sql.Tx, userID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO schedule_mutation_requests
 (user_id, operation, idempotency_key, schedule_id, request_hash, expires_at)
 VALUES (?, 'move-lock', 'owner', ?, ?, UTC_TIMESTAMP(3))
 ON DUPLICATE KEY UPDATE expires_at=UTC_TIMESTAMP(3)`, idBytes(userID), idBytes(uuid.Nil), make([]byte, 32))
	return err
}

func clearMoveLock(ctx context.Context, tx *sql.Tx, userID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM schedule_mutation_requests
 WHERE user_id=? AND operation='move-lock' AND idempotency_key='owner'`, idBytes(userID))
	return err
}

func (s *Service) Reschedule(ctx context.Context, userID uuid.UUID, target MoveTarget, start time.Time, key string) (*Schedule, error) {
	if key == "" || target.Revision < 1 || start.Second() != 0 || start.Nanosecond() != 0 {
		return nil, ErrInvalidSchedule
	}
	start = start.UTC()
	hash := sha256.Sum256([]byte(strconv.FormatInt(target.Revision, 10) + "|" + start.Format(time.RFC3339)))
	patch := SchedulePatch{Scope: "this", ExpectedRevision: &target.Revision, StartAt: &start}
	return s.updateOne(ctx, userID, target.ID, patch, moveOperation, key, hash)
}

// checkMove runs inside updateOne, after ownership and revision checks.
// The end is exclusive, including for all-day blocks in the event's zone.
func checkMove(ctx context.Context, q *repo.Queries, before *Schedule, start time.Time) (*time.Time, error) {
	duration, zone, err := moveDetails(before)
	if err != nil {
		return nil, err
	}
	if start.Equal(before.StartAt) {
		return nil, ErrMoveUnchanged
	}
	end := start.Add(duration)
	first := start.In(zone)
	last := end.Add(-time.Nanosecond).In(zone)
	if start.Year() < 1000 || end.Year() > 9999 || first.Year() < 1000 || last.Year() > 9999 {
		return nil, ErrMoveNotSupported
	}
	blocks, err := q.ListAvailabilityBlocks(ctx, repo.ListAvailabilityBlocksParams{
		UserID:      idBytes(before.UserID),
		ExcludeID:   idBytes(before.ID),
		FirstDate:   dateBound(first.Format(time.DateOnly)),
		LastDate:    dateBound(last.Format(time.DateOnly)),
		WindowStart: sql.NullTime{Time: start, Valid: true},
		WindowEnd:   end,
		OpenAfter:   start.Add(-defaultBusyDuration),
		Limit:       1,
	})
	if err != nil {
		return nil, err
	}
	if len(blocks) > 0 {
		return nil, ErrSlotUnavailable
	}
	if before.EndAt == nil {
		return nil, nil
	}
	return &end, nil
}
