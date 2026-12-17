//go:build integration

// Integration tests spin up a real MySQL container (testcontainers-go) and
// exercise the HTTP API end to end: schedule CRUD, reminders sub-resource,
// bulk-delete, user_id scoping (cross-user access must 404, never 403 or
// leak another user's data), and JWT authentication (../PLAN.md §4.3). The
// auth service does not need to be running: a self-generated ES256 key pair
// is served as a JWKS from a local httptest server, and tokens are minted
// and signed against that same key in-process. Requires a running Docker
// daemon; run with `go test -tags=integration ./...`.
package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"

	"github.com/GGingGGang/svc-core/internal/ai"
	"github.com/GGingGGang/svc-core/internal/api"
	coredb "github.com/GGingGGang/svc-core/internal/db"
	"github.com/GGingGGang/svc-core/internal/events"
	authmw "github.com/GGingGGang/svc-core/internal/middleware"
	"github.com/GGingGGang/svc-core/internal/observability"
	"github.com/GGingGGang/svc-core/internal/service"
)

const (
	testIssuer   = "https://auth.test.example/"
	testAudience = "core"
	testKeyID    = "test-kid-1"
)

type reminderJSON struct {
	ID            string `json:"id"`
	ScheduleID    string `json:"schedule_id"`
	MinutesBefore int32  `json:"minutes_before"`
	Channel       string `json:"channel"`
}

type scheduleJSON struct {
	ID          string         `json:"id"`
	Revision    int64          `json:"revision"`
	UserID      string         `json:"user_id"`
	Title       string         `json:"title"`
	Description *string        `json:"description"`
	Location    *string        `json:"location"`
	StartAt     time.Time      `json:"start_at"`
	EndAt       *time.Time     `json:"end_at"`
	AllDay      bool           `json:"all_day"`
	StartDate   *string        `json:"start_date"`
	EndDate     *string        `json:"end_date"`
	Status      string         `json:"status"`
	Source      string         `json:"source"`
	Reminders   []reminderJSON `json:"reminders"`
}

// jwksFixture is a self-signed ES256 key pair served as a JWKS from a local
// httptest server, standing in for the auth service's real
// /.well-known/jwks.json for the duration of a test.
type jwksFixture struct {
	server              *httptest.Server
	url                 string
	private             jwk.Key
	introspectionStatus *atomic.Int32
}

func newJWKSFixture(t *testing.T) *jwksFixture {
	t.Helper()

	raw, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	priv, err := jwk.FromRaw(raw)
	require.NoError(t, err)
	require.NoError(t, priv.Set(jwk.KeyIDKey, testKeyID))
	require.NoError(t, priv.Set(jwk.AlgorithmKey, jwa.ES256))

	pub, err := jwk.PublicKeyOf(priv)
	require.NoError(t, err)
	require.NoError(t, pub.Set(jwk.KeyIDKey, testKeyID))
	require.NoError(t, pub.Set(jwk.AlgorithmKey, jwa.ES256))

	set := jwk.NewSet()
	require.NoError(t, set.AddKey(pub))

	mux := http.NewServeMux()
	introspectionStatus := new(atomic.Int32)
	introspectionStatus.Store(http.StatusOK)
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(set))
	})
	mux.HandleFunc("/introspect", func(w http.ResponseWriter, r *http.Request) {
		if status := int(introspectionStatus.Load()); status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":true}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &jwksFixture{server: srv, url: srv.URL + "/.well-known/jwks.json", private: priv, introspectionStatus: introspectionStatus}
}

// mint signs an access token for subject (the user id) using the fixture's
// private key, matching the claim shape ../PLAN.md §4.1 requires from auth.
func (f *jwksFixture) mint(t *testing.T, subject string, ttl time.Duration) string {
	t.Helper()
	return f.mintWithClaims(t, subject, testIssuer, []string{testAudience}, ttl)
}

func (f *jwksFixture) mintWithClaims(t *testing.T, subject, issuer string, audience []string, ttl time.Duration) string {
	t.Helper()
	now := time.Now()
	tok, err := jwt.NewBuilder().
		Issuer(issuer).
		Subject(subject).
		Audience(audience).
		IssuedAt(now).
		Expiration(now.Add(ttl)).
		JwtID(uuid.New().String()).
		Claim("scope", "read:schedules write:schedules").
		Build()
	require.NoError(t, err)

	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.ES256, f.private))
	require.NoError(t, err)
	return string(signed)
}

// setupServer starts a MySQL container, applies the golang-migrate up
// migration via the image's docker-entrypoint-initdb.d mechanism, and
// returns an httptest server wired to the real DB and a JWKS-backed JWT auth
// middleware through the same api.Router/service.Service stack
// cmd/server/main.go uses. Schedule events are not published (pub=nil) —
// see internal/events for NATS-backed publisher coverage and
// events_integration_test.go in this package for the full HTTP+NATS path.
func setupServer(t *testing.T) (*httptest.Server, *jwksFixture) {
	t.Helper()
	srv, jwks, _ := setupServerWithPublisher(t, nil, nil)
	return srv, jwks
}

// setupServerWithPublisher wires the same api.Router/service.Service stack
// cmd/server/main.go uses, and also returns the underlying *sql.DB so tests
// can assert on rows a handler wrote as a side effect (e.g. ai_extractions —
// see extract_integration_test.go). aiClnt may be nil — schedule CRUD tests
// never call /schedules/extract, so a nil *ai.Client (never dereferenced) is
// fine; extract_integration_test.go passes a real one pointed at a local
// Gemini stub.
func setupServerWithPublisher(t *testing.T, pub *events.Publisher, aiClnt *ai.Client) (*httptest.Server, *jwksFixture, *sql.DB) {
	return setupServerWithPublisherWorker(t, pub, aiClnt, true)
}

func setupServerWithPublisherWorker(t *testing.T, pub *events.Publisher, aiClnt *ai.Client, runWorker bool) (*httptest.Server, *jwksFixture, *sql.DB) {
	t.Helper()
	ctx := context.Background()

	container, err := tcmysql.Run(ctx, "mysql:8.0.36",
		tcmysql.WithDatabase("core"),
		tcmysql.WithUsername("core_test"),
		tcmysql.WithPassword("core_test"),
		tcmysql.WithScripts("../../db/migrations/000001_init.up.sql", "../../db/migrations/000002_event_outbox.up.sql", "../../db/migrations/000003_schedule_create_requests.up.sql", "../../db/migrations/000004_ai_request_limits.up.sql", "../../db/migrations/000005_schedule_revision.up.sql", "../../db/migrations/000006_schedule_mutation_requests.up.sql", "../../db/migrations/000008_schedule_timezone_dates.up.sql", "../../db/migrations/000009_telegram_reminder_channel.up.sql", "../../db/migrations/000010_account_deletion_tombstones.up.sql", "../../db/migrations/000011_schedule_series.up.sql", "../../db/migrations/000012_schedule_import_previews.up.sql"),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, container.Terminate(context.Background()))
	})

	dsn, err := container.ConnectionString(ctx, "parseTime=true", "loc=UTC")
	require.NoError(t, err)

	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	require.Eventually(t, func() bool {
		return db.PingContext(ctx) == nil
	}, 30*time.Second, 500*time.Millisecond, "db should become reachable")

	jwks := newJWKSFixture(t)
	jwtAuth, err := authmw.NewJWTAuth(jwks.url, jwks.server.URL+"/introspect", testIssuer, testAudience)
	require.NoError(t, err)

	coreService := service.New(db, pub, aiClnt)
	if pub != nil && runWorker {
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			coreService.RunOutbox(workerCtx)
			close(done)
		}()
		t.Cleanup(func() { cancel(); <-done })
	}
	channels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		userID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/users/"), "/channels")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"user_id":%q,"channels":[{"channel":"telegram","verified":true,"consent":true}]}`, userID)
	}))
	t.Cleanup(channels.Close)
	authStatus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"active":true}`)
	}))
	t.Cleanup(authStatus.Close)
	handler := api.NewHandlerWithInternal(coreService, func(ctx context.Context) error { return coredb.CheckReady(ctx, db) }, api.InternalServiceConfig{Token: "test-internal-token", AuthAccountStatusURL: authStatus.URL + "/internal/accounts", NotifyInternalBaseURL: channels.URL})
	srv := httptest.NewServer(api.Router(handler, jwtAuth.Middleware))
	t.Cleanup(srv.Close)
	return srv, jwks, db
}

func TestReminderValidityIgnoresMetadataOnlyRevision(t *testing.T) {
	srv, jwks := setupServer(t)
	client := srv.Client()
	userID := uuid.New().String()
	token := jwks.mint(t, userID, time.Hour)
	status, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", token, map[string]any{
		"title": "before", "start_at": "2026-10-01T10:00:00Z",
		"reminders": []map[string]any{{"minutes_before": 30, "channel": "telegram"}},
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))
	remindAt := created.StartAt.Add(-30 * time.Minute).Format(time.RFC3339)
	validityURL := func() string {
		return srv.URL + "/internal/reminders/" + created.ID + "/validity?user_id=" + userID + "&revision=1&minutes_before=30&channel=telegram&remind_at=" + url.QueryEscape(remindAt)
	}
	request := func() (int, map[string]any) {
		req, err := http.NewRequest(http.MethodGet, validityURL(), nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-internal-token")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var result map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		return resp.StatusCode, result
	}
	status, result := request()
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, true, result["valid"])

	status, body = doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"title": "after"})
	require.Equal(t, http.StatusOK, status, string(body))
	status, result = request()
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, true, result["valid"], "a title-only update preserves the pending reminder instant")
	require.EqualValues(t, 2, result["revision"], "the latest snapshot carries the incremented revision")
	require.Equal(t, "after", result["title"])

	status, body = doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"start_at": "2026-10-01T11:00:00Z"})
	require.Equal(t, http.StatusOK, status, string(body))
	status, result = request()
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, false, result["valid"], "a changed reminder instant invalidates the old dispatch")
}

func TestAccountDeletionCleanupLeavesTombstoneAndBlocksWrites(t *testing.T) {
	srv, jwks, sqlDB := setupServerWithPublisher(t, nil, nil)
	userID := uuid.New()
	token := jwks.mint(t, userID.String(), time.Hour)
	payload, err := json.Marshal(map[string]any{
		"title": "to erase", "start_at": "2026-10-01T10:00:00Z",
		"reminders": []map[string]any{{"minutes_before": 10, "channel": "telegram"}},
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "account-delete-create")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	status := resp.StatusCode
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))
	scheduleID := uuid.MustParse(created.ID)
	var createRequests int
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM schedule_create_requests WHERE user_id = ?", userID[:]).Scan(&createRequests))
	require.Equal(t, 1, createRequests)

	coreService := service.New(sqlDB, nil, nil)
	require.NoError(t, coreService.CleanupDeletedAccount(context.Background(), userID))
	for _, table := range []string{"schedules", "schedule_create_requests", "schedule_mutation_requests", "schedule_import_previews", "schedule_import_file_hashes", "ai_extractions", "ai_request_users", "ai_request_admissions"} {
		var count int
		require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE user_id = ?", userID[:]).Scan(&count), table)
		require.Zero(t, count, table+" retains deleted account data")
	}
	var reminders, outbox int
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM schedule_reminders WHERE schedule_id = ?", scheduleID[:]).Scan(&reminders))
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM event_outbox WHERE schedule_id = ?", scheduleID[:]).Scan(&outbox))
	require.Zero(t, reminders)
	require.Zero(t, outbox)
	var tombstones int
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM account_deletion_tombstones WHERE user_id = ?", userID[:]).Scan(&tombstones))
	require.Equal(t, 1, tombstones)

	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "late write", "start_at": "2026-10-02T10:00:00Z"})
	require.Equal(t, http.StatusGone, status, string(body))
}

func TestCloneScheduleCreatesFreshIdempotentSchedule(t *testing.T) {
	srv, jwks := setupServer(t)
	user := jwks.mint(t, uuid.New().String(), time.Hour)
	otherUser := jwks.mint(t, uuid.New().String(), time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", user, map[string]any{
		"title": "original", "start_at": "2026-10-01T10:00:00Z", "end_at": "2026-10-01T11:00:00Z",
		"source": "ai", "reminders": []map[string]any{{"minutes_before": 15, "channel": "telegram"}},
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	var source scheduleJSON
	require.NoError(t, json.Unmarshal(body, &source))
	cloneURL := srv.URL + "/schedules/" + source.ID + "/clone"
	call := func(token string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, cloneURL, strings.NewReader(`{"title":"copy","start_at":"2026-10-02T10:00:00Z","end_at":"2026-10-02T11:00:00Z"}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "clone-operation-1")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		result, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, result
	}
	status, body = call(user)
	require.Equal(t, http.StatusCreated, status, string(body))
	var clone scheduleJSON
	require.NoError(t, json.Unmarshal(body, &clone))
	require.NotEqual(t, source.ID, clone.ID)
	require.Equal(t, int64(1), clone.Revision)
	require.Equal(t, "copy", clone.Title)
	require.Equal(t, "confirmed", clone.Status)
	require.Equal(t, "manual", clone.Source)
	require.Len(t, clone.Reminders, 1)
	require.NotEqual(t, source.Reminders[0].ID, clone.Reminders[0].ID)

	editSource, err := http.NewRequest(http.MethodPatch, srv.URL+"/schedules/"+source.ID, strings.NewReader(`{"title":"source edited after clone"}`))
	require.NoError(t, err)
	editSource.Header.Set("Authorization", "Bearer "+user)
	editSource.Header.Set("Content-Type", "application/json")
	editSource.Header.Set("If-Match", `"1"`)
	editResponse, err := srv.Client().Do(editSource)
	require.NoError(t, err)
	editResponse.Body.Close()
	require.Equal(t, http.StatusOK, editResponse.StatusCode)

	status, body = call(user)
	require.Equal(t, http.StatusCreated, status)
	var replay scheduleJSON
	require.NoError(t, json.Unmarshal(body, &replay))
	require.Equal(t, clone.ID, replay.ID, "exact idempotent retry returns the same clone")
	require.Equal(t, clone.Title, replay.Title, "retry is independent of source edits")
	status, _ = call(otherUser)
	require.Equal(t, http.StatusNotFound, status, "source schedules are user-scoped")
}

func TestCreateRecurringScheduleMaterializesOrdinaryBoundedOccurrences(t *testing.T) {
	srv, jwks := setupServer(t)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	count := 3
	request := map[string]any{
		"title": "monthly series", "start_at": "2030-01-31T09:00:00Z", "timezone": "UTC",
		"recurrence": map[string]any{"frequency": "MONTHLY", "interval": 1, "count": count},
	}
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, request)
	require.Equal(t, http.StatusCreated, status, string(body))
	var first scheduleJSON
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotEmpty(t, first.ID)
	var series struct {
		SeriesID string `json:"series_id"`
		Index    int    `json:"occurrence_index"`
	}
	require.NoError(t, json.Unmarshal(body, &series))
	require.NotEmpty(t, series.SeriesID)
	require.Zero(t, series.Index)

	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from=2030-01-01T00:00:00Z&to=2030-07-01T00:00:00Z&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var list struct {
		Schedules []struct {
			ID              string    `json:"id"`
			SeriesID        string    `json:"series_id"`
			OccurrenceIndex int       `json:"occurrence_index"`
			StartAt         time.Time `json:"start_at"`
			Title           string    `json:"title"`
		} `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Schedules, 3)
	require.Equal(t, []string{"2030-01-31", "2030-03-31", "2030-05-31"}, []string{list.Schedules[0].StartAt.Format("2006-01-02"), list.Schedules[1].StartAt.Format("2006-01-02"), list.Schedules[2].StartAt.Format("2006-01-02")})
	for index, occurrence := range list.Schedules {
		require.Equal(t, series.SeriesID, occurrence.SeriesID)
		require.Equal(t, index, occurrence.OccurrenceIndex)
	}
	secondURL := srv.URL + "/schedules/" + list.Schedules[1].ID
	status, body = doRequest(t, srv.Client(), http.MethodPatch, secondURL, token, map[string]any{"title": "changed from second", "scope": "following"})
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from=2030-01-01T00:00:00Z&to=2030-07-01T00:00:00Z&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.NoError(t, json.Unmarshal(body, &list))
	require.Equal(t, []string{"monthly series", "changed from second", "changed from second"}, []string{list.Schedules[0].Title, list.Schedules[1].Title, list.Schedules[2].Title})
	thirdURL := srv.URL + "/schedules/" + list.Schedules[2].ID
	getReq, err := http.NewRequest(http.MethodGet, thirdURL, nil)
	require.NoError(t, err)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getResp, err := srv.Client().Do(getReq)
	require.NoError(t, err)
	etag := getResp.Header.Get("ETag")
	require.NoError(t, getResp.Body.Close())
	deleteReq, err := http.NewRequest(http.MethodDelete, thirdURL+"?scope=following", nil)
	require.NoError(t, err)
	deleteReq.Header.Set("Authorization", "Bearer "+token)
	deleteReq.Header.Set("If-Match", etag)
	deleteResp, err := srv.Client().Do(deleteReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, deleteResp.StatusCode)
	require.NoError(t, deleteResp.Body.Close())
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?from=2030-01-01T00:00:00Z&to=2030-07-01T00:00:00Z&limit=10", token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Schedules, 2, "deleting this and following occurrences does not recreate them")
}

func doRequest(t *testing.T, client *http.Client, method, url, token string, body any) (int, []byte) {
	t.Helper()
	var etag string
	if method == http.MethodPatch {
		getReq, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		getReq.Header.Set("Authorization", "Bearer "+token)
		getResp, err := client.Do(getReq)
		require.NoError(t, err)
		etag = getResp.Header.Get("ETag")
		if getResp.StatusCode == http.StatusNotFound {
			etag = `"1"` // Exercise ownership independently of the required precondition.
		}
		require.NoError(t, getResp.Body.Close())
	}

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, respBody
}

func TestSchedulesIntegration(t *testing.T) {
	srv, jwks := setupServer(t)
	client := srv.Client()

	userAID := uuid.New().String()
	userBID := uuid.New().String()
	userA := jwks.mint(t, userAID, time.Hour)
	userB := jwks.mint(t, userBID, time.Hour)

	t.Run("create, get, list happy path", func(t *testing.T) {
		status, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title":    "회의",
			"start_at": "2026-08-01T06:00:00Z",
			"all_day":  false,
			"reminders": []map[string]any{
				{"minutes_before": 30, "channel": "telegram"},
			},
		})
		require.Equal(t, http.StatusCreated, status, string(body))

		var created scheduleJSON
		require.NoError(t, json.Unmarshal(body, &created))
		require.NotEmpty(t, created.ID)
		require.Equal(t, "confirmed", created.Status)
		require.Equal(t, "manual", created.Source)
		require.Len(t, created.Reminders, 1)
		require.Equal(t, int32(30), created.Reminders[0].MinutesBefore)

		// owner can fetch it back.
		status, body = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID, userA, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var fetched scheduleJSON
		require.NoError(t, json.Unmarshal(body, &fetched))
		require.Equal(t, created.ID, fetched.ID)

		// a different user gets 404, not 403 and not the record.
		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID, userB, nil)
		require.Equal(t, http.StatusNotFound, status)

		// range list covers the created schedule for the owner.
		status, body = doRequest(t, client, http.MethodGet,
			srv.URL+"/schedules?from=2026-07-01T00:00:00Z&to=2026-09-01T00:00:00Z", userA, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var listResp struct {
			Schedules []scheduleJSON `json:"schedules"`
		}
		require.NoError(t, json.Unmarshal(body, &listResp))
		require.Len(t, listResp.Schedules, 1)
		require.Equal(t, created.ID, listResp.Schedules[0].ID)

		// same range is empty for another user.
		status, body = doRequest(t, client, http.MethodGet,
			srv.URL+"/schedules?from=2026-07-01T00:00:00Z&to=2026-09-01T00:00:00Z", userB, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.NoError(t, json.Unmarshal(body, &listResp))
		require.Len(t, listResp.Schedules, 0)
	})

	t.Run("patch updates fields and is scoped to the owner", func(t *testing.T) {
		_, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title": "초안 제목", "start_at": "2026-08-02T06:00:00Z", "end_at": "2026-08-02T07:00:00Z",
			"description": "남길 설명", "location": "비울 장소", "all_day": false,
		})
		var created scheduleJSON
		require.NoError(t, json.Unmarshal(body, &created))

		// another user cannot patch it.
		status, _ := doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, userB, map[string]any{
			"title": "탈취 시도",
		})
		require.Equal(t, http.StatusNotFound, status)

		// owner can patch a subset of fields.
		status, body = doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, userA, map[string]any{
			"title":  "수정된 제목",
			"status": "tentative",
		})
		require.Equal(t, http.StatusOK, status, string(body))
		var updated scheduleJSON
		require.NoError(t, json.Unmarshal(body, &updated))
		require.Equal(t, "수정된 제목", updated.Title)
		require.Equal(t, "tentative", updated.Status)
		require.Equal(t, "남길 설명", *updated.Description)
		require.Equal(t, "비울 장소", *updated.Location)
		require.NotNil(t, updated.EndAt)
		require.Equal(t, "2026-08-02T07:00:00Z", updated.EndAt.Format(time.RFC3339))

		status, body = doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, userA, map[string]any{
			"location": nil, "end_at": nil,
		})
		require.Equal(t, http.StatusOK, status, string(body))
		require.NoError(t, json.Unmarshal(body, &updated))
		require.Nil(t, updated.Location, "explicit null must clear location")
		require.Nil(t, updated.EndAt, "explicit null must clear end time")
		require.Equal(t, "남길 설명", *updated.Description, "omitted description must remain")
		require.False(t, updated.AllDay)

		// Converting a timed schedule to all-day derives an exclusive end date,
		// even if the client clears the old clock time in the same request.
		status, body = doRequest(t, client, http.MethodPatch, srv.URL+"/schedules/"+created.ID, userA, map[string]any{
			"all_day": true, "end_at": nil,
		})
		require.Equal(t, http.StatusOK, status, string(body))
		var converted scheduleJSON
		require.NoError(t, json.Unmarshal(body, &converted))
		require.True(t, converted.AllDay)
		require.NotNil(t, converted.StartDate)
		require.NotNil(t, converted.EndDate)
		require.Equal(t, "2026-08-02", *converted.StartDate)
		require.Equal(t, "2026-08-03", *converted.EndDate)
		require.Equal(t, "2026-08-02T00:00:00Z", converted.StartAt.UTC().Format(time.RFC3339))
		require.NotNil(t, converted.EndAt)
		require.Equal(t, "2026-08-03T00:00:00Z", converted.EndAt.UTC().Format(time.RFC3339))
	})

	t.Run("AI-confirmed schedule keeps its source and owner", func(t *testing.T) {
		status, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title": "AI 확정 일정", "start_at": "2026-08-09T06:00:00Z", "source": "ai",
		})
		require.Equal(t, http.StatusCreated, status, string(body))
		var created scheduleJSON
		require.NoError(t, json.Unmarshal(body, &created))
		require.Equal(t, "ai", created.Source)
		require.Equal(t, userAID, created.UserID)
		status, body = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID, userA, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.NoError(t, json.Unmarshal(body, &created))
		require.Equal(t, "ai", created.Source)
		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID, userB, nil)
		require.Equal(t, http.StatusNotFound, status)
		status, _ = doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title": "잘못된 AI 후보", "start_at": "2026-08-09T07:00:00Z", "source": "ai", "end_at": "2026-08-09T06:00:00Z",
		})
		require.Equal(t, http.StatusBadRequest, status, "AI-confirmed schedules must use the same field validation")
	})

	t.Run("reminders sub-resource add/list/delete", func(t *testing.T) {
		_, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title":    "리마인더 테스트",
			"start_at": "2026-08-03T06:00:00Z",
		})
		var created scheduleJSON
		require.NoError(t, json.Unmarshal(body, &created))

		status, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules/"+created.ID+"/reminders", userA, map[string]any{
			"minutes_before": 10,
			"channel":        "telegram",
		})
		require.Equal(t, http.StatusCreated, status, string(body))
		var added reminderJSON
		require.NoError(t, json.Unmarshal(body, &added))
		require.NotEmpty(t, added.ID)

		status, body = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID+"/reminders", userA, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var listResp struct {
			Reminders []reminderJSON `json:"reminders"`
		}
		require.NoError(t, json.Unmarshal(body, &listResp))
		require.Len(t, listResp.Reminders, 1)

		// another user cannot list or delete reminders on someone else's schedule.
		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID+"/reminders", userB, nil)
		require.Equal(t, http.StatusNotFound, status)
		status, _ = doRequest(t, client, http.MethodDelete, srv.URL+"/schedules/"+created.ID+"/reminders/"+added.ID, userB, nil)
		require.Equal(t, http.StatusNotFound, status)

		status, _ = doRequest(t, client, http.MethodDelete, srv.URL+"/schedules/"+created.ID+"/reminders/"+added.ID, userA, nil)
		require.Equal(t, http.StatusNoContent, status)
	})

	t.Run("delete is hard delete and scoped", func(t *testing.T) {
		_, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
			"title":    "삭제 대상",
			"start_at": "2026-08-04T06:00:00Z",
		})
		var created scheduleJSON
		require.NoError(t, json.Unmarshal(body, &created))

		status, _ := doRequest(t, client, http.MethodDelete, srv.URL+"/schedules/"+created.ID, userB, nil)
		require.Equal(t, http.StatusNotFound, status)

		status, _ = doRequest(t, client, http.MethodDelete, srv.URL+"/schedules/"+created.ID, userA, nil)
		require.Equal(t, http.StatusNoContent, status)

		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+created.ID, userA, nil)
		require.Equal(t, http.StatusNotFound, status)
	})

	t.Run("bulk-delete rejects mixed ownership atomically", func(t *testing.T) {
		var ownedIDs []string
		for i := 0; i < 3; i++ {
			_, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userA, map[string]any{
				"title":    "일괄 삭제",
				"start_at": "2026-08-05T06:00:00Z",
			})
			var created scheduleJSON
			require.NoError(t, json.Unmarshal(body, &created))
			ownedIDs = append(ownedIDs, created.ID)
		}

		_, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules", userB, map[string]any{
			"title":    "다른 유저 일정",
			"start_at": "2026-08-05T06:00:00Z",
		})
		var foreign scheduleJSON
		require.NoError(t, json.Unmarshal(body, &foreign))

		status, body := doRequest(t, client, http.MethodPost, srv.URL+"/schedules/bulk-delete", userA, map[string]any{
			"ids": append(append([]string{}, ownedIDs...), foreign.ID),
		})
		require.Equal(t, http.StatusNotFound, status, string(body))
		for _, id := range ownedIDs {
			status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+id, userA, nil)
			require.Equal(t, http.StatusOK, status, "rejected batch must leave every owned schedule intact")
		}
		status, body = doRequest(t, client, http.MethodPost, srv.URL+"/schedules/bulk-delete", userA, map[string]any{"ids": ownedIDs})
		require.Equal(t, http.StatusOK, status, string(body))
		var result struct {
			Deleted int64 `json:"deleted"`
		}
		require.NoError(t, json.Unmarshal(body, &result))
		require.Equal(t, int64(3), result.Deleted, "only the caller's own 3 schedules should be deleted")

		// the foreign schedule must still exist.
		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules/"+foreign.ID, userB, nil)
		require.Equal(t, http.StatusOK, status)
	})

	t.Run("missing bearer token is unauthorized", func(t *testing.T) {
		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", "", nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("malformed bearer token is unauthorized", func(t *testing.T) {
		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", "not-a-jwt", nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("token signed by a different key is unauthorized", func(t *testing.T) {
		otherKey := newJWKSFixture(t) // its public key is never registered with the server's JWKS
		forged := otherKey.mint(t, uuid.New().String(), time.Hour)

		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", forged, nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("expired token is unauthorized", func(t *testing.T) {
		expired := jwks.mint(t, uuid.New().String(), -time.Minute)

		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", expired, nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("wrong audience is unauthorized", func(t *testing.T) {
		wrongAud := jwks.mintWithClaims(t, uuid.New().String(), testIssuer, []string{"some-other-service"}, time.Hour)

		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", wrongAud, nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("wrong issuer is unauthorized", func(t *testing.T) {
		wrongIss := jwks.mintWithClaims(t, uuid.New().String(), "https://not-auth.example/", []string{testAudience}, time.Hour)

		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", wrongIss, nil)
		require.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("current account status is checked after JWT verification", func(t *testing.T) {
		jwks.introspectionStatus.Store(http.StatusUnauthorized)
		status, _ := doRequest(t, client, http.MethodGet, srv.URL+"/schedules", userA, nil)
		require.Equal(t, http.StatusUnauthorized, status)
		jwks.introspectionStatus.Store(http.StatusServiceUnavailable)
		status, _ = doRequest(t, client, http.MethodGet, srv.URL+"/schedules", userA, nil)
		require.Equal(t, http.StatusServiceUnavailable, status)
		jwks.introspectionStatus.Store(http.StatusOK)
	})
}

func TestScheduleEventRevisions(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{
		"title": "meeting", "start_at": "2026-08-01T06:00:00Z",
	})
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))
	status, body = doRequest(t, srv.Client(), http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"status": "cancelled"})
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules/"+created.ID+"/reminders", token, map[string]any{"minutes_before": 10, "channel": "telegram"})
	require.Equal(t, http.StatusCreated, status, string(body))
	var reminder reminderJSON
	require.NoError(t, json.Unmarshal(body, &reminder))
	status, body = doRequest(t, srv.Client(), http.MethodDelete, srv.URL+"/schedules/"+created.ID+"/reminders/"+reminder.ID, token, nil)
	require.Equal(t, http.StatusNoContent, status, string(body))
	status, body = doRequest(t, srv.Client(), http.MethodDelete, srv.URL+"/schedules/"+created.ID, token, nil)
	require.Equal(t, http.StatusNoContent, status, string(body))
	id := uuid.MustParse(created.ID)
	rows, err := db.Query("SELECT payload FROM event_outbox WHERE schedule_id = ?", id[:])
	require.NoError(t, err)
	defer rows.Close()
	revisions := map[int64]string{}
	for rows.Next() {
		var payload []byte
		require.NoError(t, rows.Scan(&payload))
		var event struct {
			Revision int64  `json:"revision"`
			Status   string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(payload, &event))
		revisions[event.Revision] = event.Status
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[int64]string{1: "confirmed", 2: "cancelled", 3: "cancelled", 4: "cancelled", 5: ""}, revisions)
}

func TestCreateScheduleIdempotency(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	createdBefore := testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("create"))
	user := jwks.mint(t, uuid.New().String(), time.Hour)
	otherUser := jwks.mint(t, uuid.New().String(), time.Hour)
	key := uuid.New().String()
	body := `{"title":"retry me","start_at":"2026-10-01T09:00:00Z","reminders":[{"minutes_before":15,"channel":"telegram"}]}`
	post := func(token, payload string) (int, scheduleJSON) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules", bytes.NewBufferString(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var schedule scheduleJSON
		if resp.StatusCode == http.StatusCreated {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&schedule))
		}
		return resp.StatusCode, schedule
	}

	status, first := post(user, body)
	require.Equal(t, http.StatusCreated, status)
	status, replay := post(user, body)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, first, replay, "retry must return the original schedule and reminder IDs")
	require.Equal(t, createdBefore+1, testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("create")))

	status, _ = post(user, `{"title":"different","start_at":"2026-10-01T09:00:00Z"}`)
	require.Equal(t, http.StatusConflict, status)
	status, separate := post(otherUser, body)
	require.Equal(t, http.StatusCreated, status)
	require.NotEqual(t, first.ID, separate.ID, "the key is scoped to one user")

	var schedules, events int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM schedules").Scan(&schedules))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM event_outbox").Scan(&events))
	require.Equal(t, 2, schedules)
	require.Equal(t, 2, events)

	status, _ = doRequest(t, srv.Client(), http.MethodDelete, srv.URL+"/schedules/"+first.ID, user, nil)
	require.Equal(t, http.StatusNoContent, status)
	status, replay = post(user, body)
	require.Equal(t, http.StatusConflict, status)
	require.Empty(t, replay.ID, "a deleted schedule must not be returned as a live result")

	_, err := db.Exec("UPDATE schedule_create_requests SET expires_at = UTC_TIMESTAMP(3) - INTERVAL 1 SECOND WHERE idempotency_key = ?", key)
	require.NoError(t, err)
	status, afterExpiry := post(user, body)
	require.Equal(t, http.StatusCreated, status)
	require.NotEqual(t, first.ID, afterExpiry.ID, "an expired key may start a new save")
}

func TestUpdateDeleteIdempotency(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	cancelledBefore := testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("cancel"))
	deletedBefore := testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("delete"))
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "meeting", "start_at": "2026-10-01T09:00:00Z"})
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))
	send := func(method, id, key, payload, revision string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/schedules/"+id, strings.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
		if revision != "" {
			req.Header.Set("If-Match", revision)
		}
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, body
	}
	status, first := send(http.MethodPatch, created.ID, "update-key", `{"title":"changed"}`, `"1"`)
	require.Equal(t, http.StatusOK, status, string(first))
	status, _ = send(http.MethodPatch, created.ID, "", `{"status":"tentative"}`, `"2"`)
	require.Equal(t, http.StatusOK, status)
	status, replay := send(http.MethodPatch, created.ID, "update-key", `{"title":"changed"}`, `"1"`)
	require.Equal(t, http.StatusOK, status, string(replay))
	require.JSONEq(t, string(first), string(replay))
	status, _ = send(http.MethodPatch, created.ID, "update-key", `{"title":"different"}`, `"1"`)
	require.Equal(t, http.StatusConflict, status)
	status, _ = send(http.MethodPatch, created.ID, "cancel-key", `{"status":"cancelled"}`, `"3"`)
	require.Equal(t, http.StatusOK, status)
	status, _ = send(http.MethodPatch, created.ID, "cancel-key", `{"status":"cancelled"}`, `"3"`)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, cancelledBefore+1, testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("cancel")))
	status, _ = send(http.MethodDelete, created.ID, "delete-key", "", "")
	require.Equal(t, http.StatusNoContent, status)
	status, _ = send(http.MethodDelete, created.ID, "delete-key", "", "")
	require.Equal(t, http.StatusNoContent, status)
	status, _ = send(http.MethodDelete, uuid.NewString(), "delete-key", "", "")
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, deletedBefore+1, testutil.ToFloat64(observability.ScheduleMutationsTotal.WithLabelValues("delete")))
	var events int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM event_outbox").Scan(&events))
	require.Equal(t, 5, events, "the keyed retry must not emit another event")
	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "bulk target", "start_at": "2026-10-02T09:00:00Z"})
	require.Equal(t, http.StatusCreated, status, string(body))
	var bulkTarget scheduleJSON
	require.NoError(t, json.Unmarshal(body, &bulkTarget))
	bulk := func(ids []string) (int, []byte) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"ids": ids})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/schedules/bulk-delete", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "bulk-key")
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, body
	}
	status, first = bulk([]string{bulkTarget.ID})
	require.Equal(t, http.StatusOK, status, string(first))
	status, replay = bulk([]string{bulkTarget.ID})
	require.Equal(t, http.StatusOK, status, string(replay))
	require.JSONEq(t, string(first), string(replay))
	status, _ = bulk([]string{created.ID})
	require.Equal(t, http.StatusConflict, status)
}

func TestConcurrentSchedulePatchesPreserveDifferentFields(t *testing.T) {
	srv, jwks, _ := setupServerWithPublisher(t, nil, nil)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "initial", "start_at": "2026-10-01T09:00:00Z"})
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))
	status, _ = doRequest(t, srv.Client(), http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"description": strings.Repeat("😀", 10001)})
	require.Equal(t, http.StatusBadRequest, status, "PATCH must retain the Unicode description limit")
	status, _ = doRequest(t, srv.Client(), http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"location": strings.Repeat("한", 256)})
	require.Equal(t, http.StatusBadRequest, status, "PATCH must retain the Unicode location limit")
	status, _ = doRequest(t, srv.Client(), http.MethodPatch, srv.URL+"/schedules/"+created.ID, token, map[string]any{"end_at": "2026-10-01T09:00:00Z"})
	require.Equal(t, http.StatusBadRequest, status, "merged end time must remain after start time")

	type patchResult struct {
		field  string
		status int
		body   []byte
		err    error
	}
	patch := func(field, revision string) patchResult {
		payload, err := json.Marshal(map[string]string{field: "changed-" + field})
		if err != nil {
			return patchResult{err: err}
		}
		req, err := http.NewRequest(http.MethodPatch, srv.URL+"/schedules/"+created.ID, bytes.NewReader(payload))
		if err != nil {
			return patchResult{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if revision != "" {
			req.Header.Set("If-Match", revision)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return patchResult{err: err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return patchResult{field, resp.StatusCode, body, err}
	}
	missing := patch("title", "")
	require.NoError(t, missing.err)
	require.Equal(t, http.StatusPreconditionRequired, missing.status, string(missing.body))
	start := make(chan struct{})
	results := make(chan patchResult, 2)
	for _, field := range []string{"title", "location"} {
		go func(field string) { <-start; results <- patch(field, `"1"`) }(field)
	}
	close(start)
	var winner, loser patchResult
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		switch result.status {
		case http.StatusOK:
			require.Empty(t, winner.field)
			winner = result
		case http.StatusPreconditionFailed:
			require.Empty(t, loser.field)
			loser = result
		default:
			t.Fatalf("unexpected PATCH status %d: %s", result.status, result.body)
		}
	}
	require.NotEmpty(t, winner.field)
	require.NotEmpty(t, loser.field)
	status, body = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules/"+created.ID, token, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var current scheduleJSON
	require.NoError(t, json.Unmarshal(body, &current))
	require.Equal(t, int64(2), current.Revision)
	if winner.field == "title" {
		require.Equal(t, "changed-title", current.Title)
		require.Nil(t, current.Location)
	} else {
		require.Equal(t, "initial", current.Title)
		require.NotNil(t, current.Location)
		require.Equal(t, "changed-location", *current.Location)
	}
	retry := patch(loser.field, fmt.Sprintf(`"%d"`, current.Revision))
	require.NoError(t, retry.err)
	require.Equal(t, http.StatusOK, retry.status, string(retry.body))
	var final scheduleJSON
	require.NoError(t, json.Unmarshal(retry.body, &final))
	require.Equal(t, int64(3), final.Revision)
	require.Equal(t, "changed-title", final.Title)
	require.NotNil(t, final.Location)
	require.Equal(t, "changed-location", *final.Location)
}

func TestScheduleSourceFilter(t *testing.T) {
	srv, jwks := setupServer(t)
	user := jwks.mint(t, uuid.New().String(), time.Hour)
	other := jwks.mint(t, uuid.New().String(), time.Hour)
	create := func(token string, payload map[string]any) {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, payload)
		require.Equal(t, http.StatusCreated, status, string(body))
	}
	create(user, map[string]any{"title": "manual 100%_", "start_at": "2026-10-01T15:01:00Z"})
	create(other, map[string]any{"title": "private 100%_", "start_at": "2026-10-01T15:02:00Z", "source": "ai"})
	create(user, map[string]any{"title": "overlap", "location": "100%_", "source": "ai",
		"start_at": "2026-10-01T14:00:00Z", "end_at": "2026-10-01T15:05:00Z"})
	create(user, map[string]any{"title": "cancelled 100%_", "status": "cancelled", "source": "ai", "start_at": "2026-10-01T15:03:00Z"})
	create(user, map[string]any{"title": "100xx", "source": "ai", "start_at": "2026-10-01T15:04:00Z"})
	// Both UTC midnights fall after the time window but within its Seoul date.
	for _, title := range []string{"A 100%_", "B 100%_"} {
		create(user, map[string]any{"title": title, "source": "ai", "all_day": true,
			"start_date": "2026-10-02", "end_date": "2026-10-03", "timezone": "UTC"})
	}
	window := "?from=2026-10-01T15:00:00Z&to=2026-10-01T15:30:00Z&timezone=Asia%2FSeoul"
	get := func(path string, want int) []byte {
		t.Helper()
		status, body := doRequest(t, srv.Client(), http.MethodGet, srv.URL+path, user, nil)
		require.Equal(t, want, status, string(body))
		return body
	}
	list := "/schedules" + window
	export := "/schedules.ics" + window
	for _, path := range []string{list, export} {
		for _, invalid := range []string{"&source=", "&source=unknown", "&source=ai&source=ai"} {
			get(path+invalid, http.StatusBadRequest)
		}
	}
	query := list + "&status=confirmed&q=100%25_&limit=1"
	cursor := ""
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		var page struct {
			Schedules  []scheduleJSON `json:"schedules"`
			NextCursor *string        `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal(get(query+"&source=ai"+cursor, http.StatusOK), &page))
		require.Len(t, page.Schedules, 1)
		require.Equal(t, "ai", page.Schedules[0].Source)
		seen[page.Schedules[0].Title] = true
		if i == 2 {
			require.Nil(t, page.NextCursor)
		} else {
			require.NotNil(t, page.NextCursor)
			cursor = "&cursor=" + url.QueryEscape(*page.NextCursor)
			get(query+cursor, http.StatusBadRequest)
			get(query+"&source=manual"+cursor, http.StatusBadRequest)
		}
	}
	require.Equal(t, map[string]bool{"overlap": true, "A 100%_": true, "B 100%_": true}, seen)
	require.JSONEq(t, `{"schedules":[],"next_cursor":null}`, string(get(list+"&source=ics", http.StatusOK)))
	all := string(get(export, http.StatusOK))
	require.NotContains(t, all, "X-PLANNED-SOURCE")
	require.Contains(t, all, "SUMMARY:manual 100%_")
	require.Contains(t, all, "SUMMARY:overlap")
	filtered := string(get(export+"&source=ai", http.StatusOK))
	require.Contains(t, filtered, "X-PLANNED-SOURCE:ai\r\nBEGIN:VEVENT")
	require.Contains(t, filtered, "SUMMARY:overlap")
	require.NotContains(t, filtered, "SUMMARY:manual")
	require.NotContains(t, filtered, "SUMMARY:private")
}

func TestSchedulePaginationAndSearch(t *testing.T) {
	srv, jwks, _ := setupServerWithPublisher(t, nil, nil)
	user := jwks.mint(t, uuid.New().String(), time.Hour)
	otherUser := jwks.mint(t, uuid.New().String(), time.Hour)
	for _, item := range []struct{ user, title string }{
		{user, "review 100%_alpha"}, {user, "review second"}, {user, "other meeting"}, {otherUser, "review private"},
	} {
		status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", item.user, map[string]any{"title": item.title, "start_at": "2026-10-01T09:00:00Z"})
		require.Equal(t, http.StatusCreated, status, string(body))
	}
	pageURL := func(q, cursor string) string {
		values := url.Values{"from": {"2026-10-01T00:00:00Z"}, "to": {"2026-10-02T00:00:00Z"}, "limit": {"1"}, "q": {q}}
		if cursor != "" {
			values.Set("cursor", cursor)
		}
		return srv.URL + "/schedules?" + values.Encode()
	}
	type page struct {
		Schedules  []scheduleJSON `json:"schedules"`
		NextCursor *string        `json:"next_cursor"`
	}

	status, body := doRequest(t, srv.Client(), http.MethodGet, pageURL("review", ""), user, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var first page
	require.NoError(t, json.Unmarshal(body, &first))
	require.Len(t, first.Schedules, 1)
	require.NotNil(t, first.NextCursor)
	require.NotContains(t, first.Schedules[0].Title, "private")

	status, body = doRequest(t, srv.Client(), http.MethodGet, pageURL("review", *first.NextCursor), user, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var second page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Schedules, 1)
	require.Nil(t, second.NextCursor)
	require.NotEqual(t, first.Schedules[0].ID, second.Schedules[0].ID)

	status, body = doRequest(t, srv.Client(), http.MethodGet, pageURL("100%_", ""), user, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	var literal page
	require.NoError(t, json.Unmarshal(body, &literal))
	require.Len(t, literal.Schedules, 1, "percent and underscore are literal search characters")
	require.Equal(t, "review 100%_alpha", literal.Schedules[0].Title)

	status, _ = doRequest(t, srv.Client(), http.MethodGet, pageURL("changed", *first.NextCursor), user, nil)
	require.Equal(t, http.StatusBadRequest, status, "a cursor is bound to its filters")
	status, _ = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?cursor=bad", user, nil)
	require.Equal(t, http.StatusBadRequest, status)
	status, _ = doRequest(t, srv.Client(), http.MethodGet, srv.URL+"/schedules?limit=20", user, nil)
	require.Equal(t, http.StatusBadRequest, status)
}

func TestReminderIdempotency(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "meeting", "start_at": "2026-10-01T09:00:00Z"})
	require.Equal(t, http.StatusCreated, status, string(body))
	var schedule scheduleJSON
	require.NoError(t, json.Unmarshal(body, &schedule))
	call := func(method, suffix, key, payload string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/schedules/"+schedule.ID+"/reminders"+suffix, strings.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, body
	}
	status, first := call(http.MethodPost, "", "reminder-add-key", `{"minutes_before":10,"channel":"telegram"}`)
	require.Equal(t, http.StatusCreated, status, string(first))
	status, replay := call(http.MethodPost, "", "reminder-add-key", `{"minutes_before":10,"channel":"telegram"}`)
	require.Equal(t, http.StatusCreated, status, string(replay))
	require.JSONEq(t, string(first), string(replay))
	status, _ = call(http.MethodPost, "", "reminder-add-key", `{"minutes_before":20,"channel":"telegram"}`)
	require.Equal(t, http.StatusConflict, status)
	var added reminderJSON
	require.NoError(t, json.Unmarshal(first, &added))
	status, _ = call(http.MethodDelete, "/"+added.ID, "reminder-delete-key", "")
	require.Equal(t, http.StatusNoContent, status)
	status, _ = call(http.MethodDelete, "/"+added.ID, "reminder-delete-key", "")
	require.Equal(t, http.StatusNoContent, status)
	status, _ = call(http.MethodPost, "", "reminder-add-key", `{"minutes_before":10,"channel":"telegram"}`)
	require.Equal(t, http.StatusConflict, status, "deleted reminder must not appear as live")
	var events int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM event_outbox").Scan(&events))
	require.Equal(t, 3, events, "create, one reminder add and one reminder delete")
}

func TestReminderLimitsAndDuplicates(t *testing.T) {
	srv, jwks, _ := setupServerWithPublisher(t, nil, nil)
	token := jwks.mint(t, uuid.New().String(), time.Hour)
	reminders := make([]map[string]any, 5)
	for i := range reminders {
		reminders[i] = map[string]any{"minutes_before": i, "channel": "telegram"}
	}
	payload := map[string]any{"title": "limited", "start_at": "2026-10-01T09:00:00Z", "reminders": reminders}
	status, body := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, payload)
	require.Equal(t, http.StatusCreated, status, string(body))
	var created scheduleJSON
	require.NoError(t, json.Unmarshal(body, &created))

	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules/"+created.ID+"/reminders", token, map[string]any{"minutes_before": 10080, "channel": "telegram"})
	require.Equal(t, http.StatusConflict, status, string(body), "the sixth reminder is rejected")
	status, body = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules/"+created.ID+"/reminders", token, map[string]any{"minutes_before": 0, "channel": "telegram"})
	require.Equal(t, http.StatusConflict, status, string(body), "same offset and channel are rejected")
	status, _ = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules/"+created.ID+"/reminders", token, map[string]any{"minutes_before": 10081, "channel": "telegram"})
	require.Equal(t, http.StatusBadRequest, status)

	tooMany := append(append([]map[string]any{}, reminders...), map[string]any{"minutes_before": 10080, "channel": "telegram"})
	status, _ = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "too many", "start_at": "2026-10-02T09:00:00Z", "reminders": tooMany})
	require.Equal(t, http.StatusConflict, status)
	duplicate := []map[string]any{{"minutes_before": 10, "channel": "telegram"}, {"minutes_before": 10, "channel": "telegram"}}
	status, _ = doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", token, map[string]any{"title": "duplicate", "start_at": "2026-10-03T09:00:00Z", "reminders": duplicate})
	require.Equal(t, http.StatusConflict, status)
}

func TestCreateScheduleRollsBackFailedReminder(t *testing.T) {
	srv, jwks, db := setupServerWithPublisher(t, nil, nil)
	user := jwks.mint(t, uuid.New().String(), time.Hour)
	_, err := db.Exec(`ALTER TABLE schedule_reminders ADD CONSTRAINT fail_second_reminder CHECK (minutes_before <> 20)`)
	require.NoError(t, err)

	payload := map[string]any{
		"title": "atomic save", "start_at": "2026-10-01T09:00:00Z",
		"reminders": []map[string]any{
			{"minutes_before": 10, "channel": "telegram"},
			{"minutes_before": 20, "channel": "telegram"},
		},
	}
	status, _ := doRequest(t, srv.Client(), http.MethodPost, srv.URL+"/schedules", user, payload)
	require.Equal(t, http.StatusInternalServerError, status)
	for _, table := range []string{"schedules", "schedule_reminders", "event_outbox", "schedule_create_requests"} {
		var count int
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&count))
		require.Zero(t, count, table+" must roll back with the failed reminder")
	}
}
