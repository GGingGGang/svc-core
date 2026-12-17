//go:build integration

package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestICSImportRequiresSelectionAndConfirmsIdempotently(t *testing.T) {
	srv, jwks, db := setupServerWithPublisherWorker(t, nil, nil, false)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	calendar := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:one\r\nDTSTART:20261001T090000Z\r\nDTEND:20261001T100000Z\r\nSUMMARY:Imported one\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:two\r\nDTSTART;VALUE=DATE:20261002\r\nDTEND;VALUE=DATE:20261003\r\nSUMMARY:Imported two\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	preview := func() (int, []byte) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", `form-data; name="file"; filename="events.ics"`)
		header.Set("Content-Type", "text/calendar")
		part, err := writer.CreatePart(header)
		require.NoError(t, err)
		_, err = io.WriteString(part, calendar)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/import/preview", &body)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		response, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, data
	}
	status, body := preview()
	require.Equal(t, http.StatusCreated, status, string(body))
	var previewResult struct {
		PreviewID string `json:"preview_id"`
		Events    []struct {
			ItemID string   `json:"item_id"`
			Issues []string `json:"issues"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &previewResult))
	require.Len(t, previewResult.Events, 2)
	require.Empty(t, previewResult.Events[0].Issues)
	require.Empty(t, previewResult.Events[1].Issues)

	var scheduleCount int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules").Scan(&scheduleCount))
	require.Zero(t, scheduleCount, "preview must not create schedules")
	confirmBody, err := json.Marshal(map[string]any{"preview_id": previewResult.PreviewID, "item_ids": []string{previewResult.Events[1].ItemID}})
	require.NoError(t, err)
	confirm := func() (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/import/confirm", bytes.NewReader(confirmBody))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "ics-confirm-1")
		response, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, data
	}
	status, body = confirm()
	require.Equal(t, http.StatusCreated, status, string(body))
	var created struct {
		Schedules []scheduleJSON `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	require.Len(t, created.Schedules, 1)
	require.Equal(t, "Imported two", created.Schedules[0].Title)
	require.Equal(t, "ics", created.Schedules[0].Source)
	require.True(t, created.Schedules[0].AllDay)
	require.NotNil(t, created.Schedules[0].StartDate)
	require.Equal(t, "2026-10-02", *created.Schedules[0].StartDate)
	// Go accepts ID as id on decode. Browsers need the exact public field names.
	var wire struct {
		Schedules []map[string]any `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(body, &wire))
	require.Equal(t, created.Schedules[0].ID, wire.Schedules[0]["id"])
	require.NotContains(t, wire.Schedules[0], "ID")
	initial := body
	status, body = confirm()
	require.Equal(t, http.StatusCreated, status, string(body))
	require.JSONEq(t, string(initial), string(body))
	var replay struct {
		Schedules []scheduleJSON `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(body, &replay))
	require.Equal(t, created.Schedules[0].ID, replay.Schedules[0].ID)

	status, body = preview()
	require.Equal(t, http.StatusCreated, status, string(body))
	var duplicate struct {
		DuplicateFile bool `json:"duplicate_file"`
	}
	require.NoError(t, json.Unmarshal(body, &duplicate))
	require.True(t, duplicate.DuplicateFile)
}

func TestICSImportSelectionIsScopedAtomicAndIdempotencyBound(t *testing.T) {
	srv, jwks, db := setupServerWithPublisherWorker(t, nil, nil, false)
	owner := jwks.mint(t, uuid.New().String(), time.Hour)
	other := jwks.mint(t, uuid.New().String(), time.Hour)
	calendar := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:one\r\nDTSTART:20301001T090000Z\r\nSUMMARY:Import one\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:two\r\nDTSTART:20301002T090000Z\r\nSUMMARY:Import two\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	upload := func(token string) (int, []byte) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "events.ics")
		require.NoError(t, err)
		_, err = io.WriteString(part, calendar)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/import/preview", &body)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	type previewJSON struct {
		ID     string `json:"preview_id"`
		Events []struct {
			ID string `json:"item_id"`
		} `json:"events"`
	}
	confirm := func(token, key, previewID string, itemIDs ...string) (int, []byte) {
		payload, err := json.Marshal(map[string]any{"preview_id": previewID, "item_ids": itemIDs})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/import/confirm", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	status, body := upload(owner)
	require.Equal(t, http.StatusCreated, status, string(body))
	var preview previewJSON
	require.NoError(t, json.Unmarshal(body, &preview))
	status, body = confirm(other, "foreign-preview", preview.ID, preview.Events[0].ID)
	require.Equal(t, http.StatusGone, status, string(body))
	status, body = confirm(owner, "unknown-item", preview.ID, preview.Events[0].ID, uuid.NewString())
	require.Equal(t, http.StatusConflict, status, string(body))
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules").Scan(&count))
	require.Zero(t, count, "invalid selections must not partially create schedules")

	status, body = confirm(owner, "selection-bound-key", preview.ID, preview.Events[0].ID)
	require.Equal(t, http.StatusCreated, status, string(body))
	status, body = confirm(owner, "selection-bound-key", preview.ID, preview.Events[1].ID)
	require.Equal(t, http.StatusConflict, status, string(body))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules").Scan(&count))
	require.Equal(t, 1, count, "reusing a key with another selection must not create more rows")

	status, body = upload(owner)
	require.Equal(t, http.StatusCreated, status, string(body))
	require.NoError(t, json.Unmarshal(body, &preview))
	previewID := uuid.MustParse(preview.ID)
	_, err := db.Exec("UPDATE schedule_import_previews SET expires_at=DATE_SUB(UTC_TIMESTAMP(3),INTERVAL 1 SECOND) WHERE preview_id=?", previewID[:])
	require.NoError(t, err)
	status, body = confirm(owner, "expired-preview", preview.ID, preview.Events[0].ID)
	require.Equal(t, http.StatusGone, status, string(body))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules").Scan(&count))
	require.Equal(t, 1, count, "expired preview must not create schedules")
}
