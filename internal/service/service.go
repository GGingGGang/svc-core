// Package service holds the schedules domain logic: it enforces user
// scoping (cross-user access is surfaced as ErrNotFound, never a 403, so
// existence is never leaked) and maps between repo (sqlc) rows and domain
// types.
package service

import (
	"context"
	"database/sql"
	"errors"
	"log"

	"github.com/GGingGGang/svc-core/internal/ai"
	"github.com/GGingGGang/svc-core/internal/events"
	"github.com/GGingGGang/svc-core/internal/outbox"
	"github.com/GGingGGang/svc-core/internal/repo"
)

// ErrNotFound is returned whenever a schedule/reminder does not exist or
// does not belong to the requesting user.
var ErrNotFound = errors.New("not found")
var ErrInvalidSchedule = errors.New("invalid schedule fields")
var ErrAllDayLocalTime = errors.New("all-day schedules use dates instead of local timestamps")
var ErrAllDayDatesRequired = errors.New("to change an all-day schedule's time, provide start_date, end_date and timezone or set all_day to false")
var ErrNotRecurring = errors.New("schedule is not part of a recurrence")
var ErrPastOccurrence = errors.New("past recurrence occurrences cannot be changed")
var ErrRevisionConflict = errors.New("schedule revision conflict")
var ErrIdempotencyConflict = errors.New("idempotency key reused with different content")
var ErrInvalidReminder = errors.New("invalid reminder")
var ErrReminderLimit = errors.New("reminder limit reached")
var ErrDuplicateReminder = errors.New("duplicate reminder")
var ErrAccountDeleted = errors.New("account has been deleted")
var ErrImportPreviewExpired = errors.New("import preview expired")
var ErrInvalidImportSelection = errors.New("invalid import selection")

type Service struct {
	q      *repo.Queries
	db     *sql.DB
	pub    *events.Publisher
	outbox *outbox.Dispatcher
	aiClnt *ai.Client
}

// New wires the service against db and, if pub is non-nil, publishes a
// schedules.*.v1 event (../../PLAN.md §7) after every commit that creates,
// updates, or deletes a schedule. pub may be nil (e.g. NATS unreachable at
// startup) — publishing is then simply skipped rather than failing the
// request, matching the best-effort contract in ./PLAN.md §7. aiClnt backs
// ExtractSchedules (../../PLAN.md §6) and may be nil in tests that never
// call it.
func New(db *sql.DB, pub *events.Publisher, aiClnt *ai.Client) *Service {
	return &Service{q: repo.New(db), db: db, pub: pub, outbox: outbox.NewDispatcher(db, pub), aiClnt: aiClnt}
}

// RunOutbox continuously retries committed events that could not be sent to
// NATS. It is owned by the process lifecycle, not an HTTP request.
func (s *Service) RunOutbox(ctx context.Context) { s.outbox.Run(ctx) }

// FollowupAvailable means the NATS handoff path has no known delay. It does
// not mean Batch has processed an event or that a reminder was sent.
func (s *Service) FollowupAvailable(ctx context.Context) (bool, error) {
	if s.pub == nil || !s.pub.Connected() {
		return false, nil
	}
	var delayed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM event_outbox
 WHERE published_at IS NULL AND created_at <= DATE_SUB(UTC_TIMESTAMP(3), INTERVAL 5 SECOND))`).Scan(&delayed)
	if err != nil {
		return false, err
	}
	return !delayed, nil
}

func (s *Service) dispatchOutbox(ctx context.Context) {
	if _, err := s.outbox.DispatchOnce(ctx); err != nil {
		// The durable row remains available for the background worker.
		log.Printf("ERROR dispatch schedule event outbox: dispatch_failed")
	}
}
