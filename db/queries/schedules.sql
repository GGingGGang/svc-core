-- name: CreateSchedule :exec
INSERT INTO schedules (
  id, user_id, title, description, location, start_at, end_at, all_day, timezone, start_date, end_date, status, source, extraction_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSchedule :one
SELECT * FROM schedules
WHERE id = ? AND user_id = ?;

-- name: ListSchedules :many
SELECT * FROM schedules
WHERE user_id = ?
  AND start_at >= ?
  AND start_at < ?
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY start_at ASC, id ASC;

-- name: ListAvailabilityBlocks :many
SELECT start_at, end_at, all_day
FROM schedules
WHERE user_id = ? AND status = 'confirmed'
  AND (sqlc.arg('exclude_id') IS NULL OR id <> sqlc.arg('exclude_id'))
  AND ((all_day = 1 AND start_date <= sqlc.arg('last_date') AND end_date > sqlc.arg('first_date'))
    OR (all_day = 0 AND start_at < sqlc.arg('window_end')
        AND (end_at > sqlc.arg('window_start')
          OR (end_at IS NULL AND start_at > sqlc.arg('open_after')))))
ORDER BY start_at ASC
LIMIT ?;

-- name: ListWeekReview :many
SELECT id, title, start_at, end_at, all_day, start_date, end_date, status
FROM schedules
WHERE user_id = ? AND status IN ('confirmed', 'tentative')
  AND ((all_day = 1 AND start_date < sqlc.arg('until_date') AND end_date > sqlc.arg('first_date'))
    OR (all_day = 0 AND start_at < sqlc.arg('window_end')
        AND (end_at > sqlc.arg('window_start')
          OR (end_at IS NULL AND start_at > sqlc.arg('open_after')))))
ORDER BY start_at ASC, id ASC
LIMIT ?;

-- name: ListSchedulesPage :many
SELECT *
FROM schedules
WHERE user_id = ?
  AND ((all_day = 1 AND start_date < ? AND end_date > ?)
    OR (all_day = 0 AND ((end_at IS NULL AND start_at >= ? AND start_at < ?)
      OR (end_at IS NOT NULL AND start_at < ? AND end_at > ?))))
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('source') IS NULL OR source = sqlc.narg('source'))
  AND (sqlc.arg('query') = '' OR LOCATE(sqlc.arg('query'), title) > 0 OR LOCATE(sqlc.arg('query'), COALESCE(location, '')) > 0)
  AND (sqlc.narg('cursor_start_at') IS NULL OR start_at > sqlc.narg('cursor_start_at') OR (start_at = sqlc.narg('cursor_start_at') AND id > sqlc.arg('cursor_id')))
ORDER BY start_at ASC, id ASC
LIMIT ?;

-- name: UpdateSchedule :exec
UPDATE schedules
SET title       = ?,
    description = ?,
    location    = ?,
    start_at    = ?,
    end_at      = ?,
    all_day     = ?,
    timezone    = ?,
    start_date  = ?,
    end_date    = ?,
    status      = ?,
    revision    = revision + 1
WHERE id = ? AND user_id = ?;

-- name: DeleteSchedule :execrows
DELETE FROM schedules
WHERE id = ? AND user_id = ?;

-- name: DeleteSchedulesByIDs :execrows
DELETE FROM schedules
WHERE user_id = ? AND id IN (sqlc.slice('ids'));

-- name: ListScheduleIDsByIDs :many
SELECT id FROM schedules
WHERE user_id = ? AND id IN (sqlc.slice('ids'));

-- name: AddReminder :exec
INSERT INTO schedule_reminders (id, schedule_id, minutes_before, channel)
VALUES (?, ?, ?, ?);

-- name: ListReminders :many
SELECT * FROM schedule_reminders
WHERE schedule_id = ?
ORDER BY minutes_before ASC;

-- name: GetScheduleOccurrence :one
SELECT o.series_id, o.occurrence_index, s.recurrence_json
FROM schedule_occurrences o
JOIN schedule_series s ON s.series_id = o.series_id
JOIN schedules owner_schedule ON owner_schedule.id = o.schedule_id
WHERE o.schedule_id = ? AND owner_schedule.user_id = ?;

-- name: DeleteReminder :execrows
DELETE FROM schedule_reminders
WHERE id = ? AND schedule_id = ?;

-- name: CreateExtraction :exec
INSERT INTO ai_extractions (
  id, user_id, model, input_chars, raw_text, result_json, status, latency_ms
) VALUES (?, ?, ?, ?, NULL, NULL, ?, ?);
