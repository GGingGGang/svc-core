package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/GGingGGang/svc-core/internal/events"
	"github.com/GGingGGang/svc-core/internal/repo"
	"github.com/google/uuid"
)

type ICSImportItem struct {
	ID                 string     `json:"item_id"`
	Title              string     `json:"title"`
	Description        *string    `json:"description,omitempty"`
	Location           *string    `json:"location,omitempty"`
	StartAt            time.Time  `json:"start_at"`
	EndAt              *time.Time `json:"end_at,omitempty"`
	AllDay             bool       `json:"all_day"`
	StartDate          *string    `json:"start_date,omitempty"`
	EndDate            *string    `json:"end_date,omitempty"`
	Timezone           string     `json:"timezone"`
	Status             string     `json:"status"`
	Issues             []string   `json:"issues"`
	PossibleDuplicates bool       `json:"possible_duplicates"`
}

type ICSImportPreview struct {
	ID            uuid.UUID       `json:"preview_id"`
	ExpiresAt     time.Time       `json:"expires_at"`
	DuplicateFile bool            `json:"duplicate_file"`
	Events        []ICSImportItem `json:"events"`
}

func (s *Service) StoreICSImportPreview(ctx context.Context, userID uuid.UUID, fileHash [32]byte, items []ICSImportItem) (*ICSImportPreview, error) {
	if len(items) == 0 || len(items) > 100 {
		return nil, ErrInvalidImportSelection
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ensureAccountNotDeleted(ctx, tx, userID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM schedule_import_previews WHERE user_id=? AND expires_at<=UTC_TIMESTAMP(3)", idBytes(userID)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM schedule_import_file_hashes WHERE user_id=? AND expires_at<=UTC_TIMESTAMP(3)", idBytes(userID)); err != nil {
		return nil, err
	}
	duplicate := false
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM schedule_import_file_hashes WHERE user_id=? AND file_hash=? AND expires_at>UTC_TIMESTAMP(3))", idBytes(userID), fileHash[:]).Scan(&duplicate); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schedule_import_file_hashes(user_id,file_hash,expires_at)
 VALUES(?,?,DATE_ADD(UTC_TIMESTAMP(3),INTERVAL 90 DAY)) ON DUPLICATE KEY UPDATE expires_at=VALUES(expires_at)`, idBytes(userID), fileHash[:]); err != nil {
		return nil, err
	}
	for index := range items {
		if len(items[index].Issues) != 0 {
			continue
		}
		var found bool
		end := items[index].EndAt
		var query string
		var args []any
		if end == nil {
			query = `SELECT EXISTS(SELECT 1 FROM schedules WHERE user_id=? AND status<>'cancelled'
 AND LOWER(TRIM(title))=LOWER(TRIM(?)) AND ((end_at IS NULL AND start_at=?) OR (end_at IS NOT NULL AND start_at<=? AND end_at>?)))`
			args = []any{idBytes(userID), items[index].Title, items[index].StartAt, items[index].StartAt, items[index].StartAt}
		} else {
			query = `SELECT EXISTS(SELECT 1 FROM schedules WHERE user_id=? AND status<>'cancelled'
 AND LOWER(TRIM(title))=LOWER(TRIM(?)) AND ((end_at IS NULL AND start_at>=? AND start_at<?) OR (end_at IS NOT NULL AND start_at<? AND end_at>?)))`
			args = []any{idBytes(userID), items[index].Title, items[index].StartAt, *end, *end, items[index].StartAt}
		}
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&found); err != nil {
			return nil, err
		}
		items[index].PossibleDuplicates = found || duplicate
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	var expiresAt time.Time
	if err := tx.QueryRowContext(ctx, `SELECT DATE_ADD(UTC_TIMESTAMP(3), INTERVAL 30 MINUTE)`).Scan(&expiresAt); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schedule_import_previews (preview_id,user_id,file_hash,items_json,expires_at) VALUES (?,?,?,?,?)", idBytes(id), idBytes(userID), fileHash[:], itemsJSON, expiresAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ICSImportPreview{ID: id, ExpiresAt: expiresAt, DuplicateFile: duplicate, Events: items}, nil
}

func (s *Service) ConfirmICSImport(ctx context.Context, userID, previewID uuid.UUID, itemIDs []uuid.UUID, key string, requestHash [32]byte) ([]*Schedule, error) {
	if len(itemIDs) == 0 || len(itemIDs) > 100 || key == "" {
		return nil, ErrInvalidImportSelection
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ensureAccountNotDeleted(ctx, tx, userID); err != nil {
		return nil, err
	}
	response, replay, err := claimScheduleMutation(ctx, tx, userID, previewID, "ics-import", key, requestHash)
	if err != nil {
		return nil, err
	}
	if replay {
		var saved []*Schedule
		if err := json.Unmarshal(response, &saved); err != nil {
			return nil, err
		}
		return saved, nil
	}
	var itemsJSON []byte
	err = tx.QueryRowContext(ctx, `SELECT items_json FROM schedule_import_previews
	 WHERE preview_id=? AND user_id=? AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, idBytes(previewID), idBytes(userID)).Scan(&itemsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var items []ICSImportItem
	if err := json.Unmarshal(itemsJSON, &items); err != nil {
		return nil, err
	}
	selected := make(map[string]ICSImportItem, len(items))
	for _, item := range items {
		selected[item.ID] = item
	}
	selectedItems := make([]ICSImportItem, 0, len(itemIDs))
	seen := make(map[uuid.UUID]bool, len(itemIDs))
	for _, id := range itemIDs {
		if seen[id] {
			return nil, ErrInvalidImportSelection
		}
		seen[id] = true
		item, ok := selected[id.String()]
		if !ok || len(item.Issues) != 0 {
			return nil, ErrInvalidImportSelection
		}
		selectedItems = append(selectedItems, item)
	}
	q := s.q.WithTx(tx)
	created := make([]*Schedule, 0, len(selectedItems))
	for _, item := range selectedItems {
		id, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		if err := q.CreateSchedule(ctx, repo.CreateScheduleParams{
			ID: idBytes(id), UserID: idBytes(userID), Title: item.Title,
			Description: nullString(item.Description), Location: nullString(item.Location),
			StartAt: item.StartAt, EndAt: nullTime(item.EndAt), AllDay: item.AllDay,
			Timezone: item.Timezone, StartDate: nullDate(item.StartDate), EndDate: nullDate(item.EndDate),
			Status: repo.SchedulesStatus(item.Status), Source: repo.SchedulesSourceIcs,
		}); err != nil {
			return nil, err
		}
		schedule, err := getSchedule(ctx, q, userID, id)
		if err != nil {
			return nil, err
		}
		if err := enqueueScheduleEvent(ctx, tx, events.SubjectScheduleCreated, schedule); err != nil {
			return nil, err
		}
		created = append(created, schedule)
	}
	encoded, err := json.Marshal(created)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schedule_mutation_requests SET response_json=? WHERE user_id=? AND operation='ics-import' AND idempotency_key=?", encoded, idBytes(userID), key); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM schedule_import_previews WHERE preview_id=? AND user_id=?", idBytes(previewID), idBytes(userID)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.dispatchOutbox(ctx)
	return created, nil
}
