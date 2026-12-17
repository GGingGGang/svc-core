//go:build integration

package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRecurrenceMutationPreservesPastOccurrences(t *testing.T) {
	srv, jwks := setupServer(t)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	start := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	end := start.Add(time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{
		"title": "series", "start_at": start.Format(time.RFC3339), "end_at": end.Format(time.RFC3339), "timezone": "UTC",
		"recurrence": map[string]any{"frequency": "DAILY", "interval": 1, "count": 4},
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	from := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	to := start.Add(5 * 24 * time.Hour).Format(time.RFC3339)
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to)+"&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var result struct {
		Schedules []scheduleJSON `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	require.Len(t, result.Schedules, 4)

	patch := func(schedule scheduleJSON, scope, title string, revision int64) (int, []byte) {
		payload, err := json.Marshal(map[string]any{"scope": scope, "title": title})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPatch, srv.URL+"/schedules/"+schedule.ID, bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", `"`+strconv.FormatInt(revision, 10)+`"`)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	status, body = patch(result.Schedules[0], "this", "past edit", 1)
	require.Equal(t, http.StatusConflict, status, string(body))
	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules/bulk-delete", token, map[string]any{"ids": []string{result.Schedules[0].ID}})
	require.Equal(t, http.StatusConflict, status, string(body))
	status, body = patch(result.Schedules[2], "following", "future edit", 1)
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to)+"&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.NoError(t, json.Unmarshal(body, &result))
	require.Len(t, result.Schedules, 4)
	require.Equal(t, "series", result.Schedules[0].Title)
	require.Equal(t, "series", result.Schedules[1].Title)
	require.Equal(t, "future edit", result.Schedules[2].Title)
	require.Equal(t, "future edit", result.Schedules[3].Title)

	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/schedules/"+result.Schedules[2].ID+"?scope=following", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-Match", `"2"`)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to)+"&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.NoError(t, json.Unmarshal(body, &result))
	require.Len(t, result.Schedules, 2, "past occurrences remain after deleting this and following")
}

func TestFollowingSkipsPreviouslyMovedPastOccurrence(t *testing.T) {
	srv, jwks := setupServer(t)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	start := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	end := start.Add(time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{
		"title": "series", "start_at": start.Format(time.RFC3339), "end_at": end.Format(time.RFC3339), "timezone": "UTC",
		"recurrence": map[string]any{"frequency": "DAILY", "interval": 1, "count": 4},
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	from := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	to := start.Add(5 * 24 * time.Hour).Format(time.RFC3339)
	list := func() []scheduleJSON {
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to)+"&limit=10", token, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var result struct {
			Schedules []scheduleJSON `json:"schedules"`
		}
		require.NoError(t, json.Unmarshal(body, &result))
		return result.Schedules
	}
	patch := func(schedule scheduleJSON, payload map[string]any) (int, []byte) {
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPatch, srv.URL+"/schedules/"+schedule.ID, bytes.NewReader(data))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", `"1"`)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	items := list()
	require.Len(t, items, 4)
	pastStart := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	status, body = patch(items[3], map[string]any{"start_at": pastStart.Format(time.RFC3339), "end_at": pastStart.Add(time.Hour).Format(time.RFC3339)})
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = patch(items[1], map[string]any{"scope": "following", "title": "future only"})
	require.Equal(t, http.StatusOK, status, string(body))
	// Moving the last occurrence into the past puts it first in the chronological
	// list. The following scope still uses the original occurrence order.
	after := list()
	require.Len(t, after, 4)
	require.Equal(t, items[3].ID, after[0].ID)
	byID := make(map[string]scheduleJSON, len(after))
	for _, occurrence := range after {
		byID[occurrence.ID] = occurrence
	}
	for i, want := range []string{"series", "future only", "future only", "series"} {
		require.Contains(t, byID, items[i].ID)
		require.Equal(t, want, byID[items[i].ID].Title, "original occurrence %d", i)
	}
	require.True(t, byID[items[3].ID].StartAt.Equal(pastStart), "preserve the rescheduled instant")
}
