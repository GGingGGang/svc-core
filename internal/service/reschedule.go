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

func moveHash(revision int64, start time.Time, bufferMinutes int) [32]byte {
	input := strconv.FormatInt(revision, 10) + "|" + start.UTC().Format(time.RFC3339)
	// Zero keeps the original key valid for retries across a rollout.
	if bufferMinutes != 0 {
		input += "|" + strconv.Itoa(bufferMinutes)
	}
	return sha256.Sum256([]byte(input))
}

func (s *Service) Reschedule(ctx context.Context, userID uuid.UUID, target MoveTarget, start time.Time, key string, bufferMinutes int) (*Schedule, error) {
	if bufferMinutes < 0 || bufferMinutes > MaxBufferMinutes || key == "" || target.Revision < 1 || start.Second() != 0 || start.Nanosecond() != 0 {
		return nil, ErrInvalidSchedule
	}
	start = start.UTC()
	hash := moveHash(target.Revision, start, bufferMinutes)
	patch := SchedulePatch{Scope: "this", ExpectedRevision: &target.Revision, StartAt: &start, moveBuffer: time.Duration(bufferMinutes) * time.Minute}
	return s.updateOne(ctx, userID, target.ID, patch, moveOperation, key, hash)
}

// checkMove runs inside updateOne, after ownership and revision checks.
// The end is exclusive, including for all-day blocks in the event's zone.
func checkMove(ctx context.Context, q *repo.Queries, before *Schedule, start time.Time, buffer time.Duration) (*time.Time, error) {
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
	if !AvailabilityInRange(start, end, buffer) || first.Year() < 1000 || last.Year() > 9999 {
		return nil, ErrMoveNotSupported
	}
	params := timedAvailabilityBounds(start, end, buffer)
	params.UserID = idBytes(before.UserID)
	params.ExcludeID = idBytes(before.ID)
	params.FirstDate = dateBound(first.Format(time.DateOnly))
	params.LastDate = dateBound(last.Format(time.DateOnly))
	params.Limit = 1
	blocks, err := q.ListAvailabilityBlocks(ctx, params)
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
