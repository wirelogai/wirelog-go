package wirelog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- Test helpers ---

type mockServer struct {
	server       *httptest.Server
	mu           sync.Mutex
	requests     []mockRequest
	responseCode int
	responseBody string
}

type mockRequest struct {
	Path    string
	Method  string
	Headers http.Header
	Body    map[string]any
}

func newMockServer() *mockServer {
	m := &mockServer{
		responseCode: http.StatusOK,
		responseBody: `{"accepted": 1}`,
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		m.mu.Lock()
		m.requests = append(m.requests, mockRequest{
			Path:    r.URL.Path,
			Method:  r.Method,
			Headers: r.Header.Clone(),
			Body:    parsed,
		})
		code := m.responseCode
		respBody := m.responseBody
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(respBody))
	}))
	return m
}

func (m *mockServer) close() {
	m.server.Close()
}

func (m *mockServer) url() string {
	return m.server.URL
}

func (m *mockServer) setResponse(code int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.responseCode = code
	m.responseBody = body
}

func (m *mockServer) getRequests() []mockRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]mockRequest, len(m.requests))
	copy(result, m.requests)
	return result
}

func (m *mockServer) requestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *mockServer) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = nil
}

func testClient(url string, opts ...func(*Config)) *Client {
	cfg := Config{
		APIKey:        "sk_test_key",
		Host:          url,
		BatchSize:     10,
		FlushInterval: 50 * time.Millisecond,
		QueueSize:     1000,
		HTTPTimeout:   5 * time.Second,
		// Existing tests predate the rate limiter and expect to push through
		// arbitrary event volumes without throttling. New tests that exercise
		// the limiter opt back in explicitly.
		RateLimit: RateLimitConfig{Disabled: true},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return mustNew(cfg)
}

// mustNew panics on a configuration error, which no test using it expects.
func mustNew(cfg Config) *Client {
	c, err := New(cfg)
	if err != nil {
		panic(err)
	}
	return c
}

// --- Tests ---

func TestTrackEnqueuesAndFlushes(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{EventType: "signup", UserID: "u_123"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}

	if reqs[0].Path != "/track" {
		t.Errorf("expected path /track, got %s", reqs[0].Path)
	}

	events, ok := reqs[0].Body["events"].([]any)
	if !ok || len(events) != 1 {
		t.Fatalf("expected 1 event in batch, got %v", reqs[0].Body)
	}

	event := events[0].(map[string]any)
	if event["event_type"] != "signup" {
		t.Errorf("expected event_type signup, got %v", event["event_type"])
	}
	if event["user_id"] != "u_123" {
		t.Errorf("expected user_id u_123, got %v", event["user_id"])
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestTrackAutoGeneratesInsertIDAndTime(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{EventType: "test"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	events := reqs[0].Body["events"].([]any)
	event := events[0].(map[string]any)

	if event["insert_id"] == nil || event["insert_id"] == "" {
		t.Error("expected auto-generated insert_id")
	}
	if event["time"] == nil || event["time"] == "" {
		t.Error("expected auto-generated time")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestTrackSetsLibrary(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{EventType: "test"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	events := reqs[0].Body["events"].([]any)
	event := events[0].(map[string]any)

	if event["library"] != "wirelog-go/"+Version {
		t.Errorf("expected library wirelog-go/%s, got %v", Version, event["library"])
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestTrackPreservesUserProvidedFields(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{
		EventType: "custom",
		InsertID:  "my_id",
		Time:      "2025-01-01T00:00:00Z",
		Library:   "my-lib/1.0",
	})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	events := reqs[0].Body["events"].([]any)
	event := events[0].(map[string]any)

	if event["insert_id"] != "my_id" {
		t.Errorf("expected insert_id my_id, got %v", event["insert_id"])
	}
	if event["time"] != "2025-01-01T00:00:00Z" {
		t.Errorf("expected time 2025-01-01T00:00:00Z, got %v", event["time"])
	}
	if event["library"] != "my-lib/1.0" {
		t.Errorf("expected library my-lib/1.0, got %v", event["library"])
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestBatchFlushOnSize(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 3
		cfg.FlushInterval = 10 * time.Second // don't flush on timer
	})

	for i := range 3 {
		c.Track(Event{EventType: "test", UserID: "u_" + string(rune('0'+i))})
	}

	// Wait for batch to be sent.
	time.Sleep(100 * time.Millisecond)

	if m.requestCount() != 1 {
		t.Errorf("expected 1 batch request after hitting batch size, got %d", m.requestCount())
	}

	reqs := m.getRequests()
	events := reqs[0].Body["events"].([]any)
	if len(events) != 3 {
		t.Errorf("expected 3 events in batch, got %d", len(events))
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestBatchFlushOnInterval(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 100 // won't hit batch size
		cfg.FlushInterval = 50 * time.Millisecond
	})

	c.Track(Event{EventType: "test"})

	// Wait for interval flush.
	time.Sleep(200 * time.Millisecond)

	if m.requestCount() < 1 {
		t.Error("expected at least 1 request after flush interval")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestCloseFlushesRemaining(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 100           // won't hit batch size
		cfg.FlushInterval = time.Hour // won't hit interval
	})

	for range 5 {
		c.Track(Event{EventType: "test"})
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reqs := m.getRequests()
	total := 0
	for _, r := range reqs {
		events := r.Body["events"].([]any)
		total += len(events)
	}
	if total != 5 {
		t.Errorf("expected 5 events flushed on close, got %d", total)
	}
}

func TestTrackAfterCloseIsNoOp(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Track after close should not panic or send.
	c.Track(Event{EventType: "test"})
	time.Sleep(100 * time.Millisecond)

	if m.requestCount() != 0 {
		t.Error("expected no requests after close")
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	if err := c.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestDisabledClientIsNoOp(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := mustNew(Config{
		APIKey:   "sk_test",
		Host:     m.url(),
		Disabled: true,
	})

	c.Track(Event{EventType: "test"})
	time.Sleep(100 * time.Millisecond)

	if m.requestCount() != 0 {
		t.Error("expected no requests from disabled client")
	}

	err := c.Flush(context.Background())
	if err != nil {
		t.Errorf("flush on disabled client should return nil, got %v", err)
	}

	err = c.Close()
	if err != nil {
		t.Errorf("close on disabled client should return nil, got %v", err)
	}
}

func TestQueueFullDropsEvent(t *testing.T) {
	var dropped atomic.Int32
	c := &Client{
		cfg: Config{
			OnError: func(err error) {
				if errors.Is(err, ErrQueueFull) {
					dropped.Add(1)
				}
			},
		},
		queue:   make(chan json.RawMessage, 2),
		limiter: newRateLimiter(RateLimitConfig{Disabled: true}, time.Now),
		now:     time.Now,
	}

	for range 10 {
		c.Track(Event{EventType: "test"})
	}

	if got := dropped.Load(); got != 8 {
		t.Errorf("expected 8 events to be dropped, got %d", got)
	}
}

func TestSendsAPIKeyHeader(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{EventType: "test"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	apiKey := reqs[0].Headers.Get("X-API-Key")
	if apiKey != "sk_test_key" {
		t.Errorf("expected X-API-Key sk_test_key, got %s", apiKey)
	}

	ua := reqs[0].Headers.Get("User-Agent")
	if ua != "wirelog-go/"+Version {
		t.Errorf("expected User-Agent wirelog-go/%s, got %s", Version, ua)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestQuerySendsRequest(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusOK, `{"rows": [{"count": 42}]}`)

	c := testClient(m.url())
	defer c.Close()

	result, err := c.Query(context.Background(), "* | last 7d | count")
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	reqs := m.getRequests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	if reqs[0].Path != "/query" {
		t.Errorf("expected path /query, got %s", reqs[0].Path)
	}
	if reqs[0].Body["q"] != "* | last 7d | count" {
		t.Errorf("expected q, got %v", reqs[0].Body["q"])
	}
	if reqs[0].Body["format"] != "llm" {
		t.Errorf("expected default format llm, got %v", reqs[0].Body["format"])
	}

	resultMap, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", result)
	}
	rows, ok := resultMap["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("expected 1 row, got %v", resultMap["rows"])
	}
}

func TestQueryWithOptions(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusOK, `{"rows": []}`)

	c := testClient(m.url())
	defer c.Close()

	_, err := c.Query(context.Background(), "* | count",
		WithFormat("json"),
		WithLimit(50),
		WithOffset(10),
	)
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	reqs := m.getRequests()
	if reqs[0].Body["format"] != "json" {
		t.Errorf("expected format json, got %v", reqs[0].Body["format"])
	}
	// json.Unmarshal decodes numbers as float64.
	if reqs[0].Body["limit"] != float64(50) {
		t.Errorf("expected limit 50, got %v", reqs[0].Body["limit"])
	}
	if reqs[0].Body["offset"] != float64(10) {
		t.Errorf("expected offset 10, got %v", reqs[0].Body["offset"])
	}
}

func TestIdentifySendsRequest(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusOK, `{"ok": true}`)

	c := testClient(m.url())
	defer c.Close()

	result, err := c.Identify(context.Background(), IdentifyParams{
		UserID:         "alice@example.com",
		DeviceID:       "dev_123",
		UserProperties: map[string]any{"plan": "pro"},
	})
	if err != nil {
		t.Fatalf("identify: %v", err)
	}
	if !result.OK {
		t.Error("expected ok=true")
	}

	reqs := m.getRequests()
	if reqs[0].Path != "/identify" {
		t.Errorf("expected path /identify, got %s", reqs[0].Path)
	}
	if reqs[0].Body["user_id"] != "alice@example.com" {
		t.Errorf("expected user_id alice@example.com, got %v", reqs[0].Body["user_id"])
	}
}

func TestIdentifyWithPropertyOps(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusOK, `{"ok": true}`)

	c := testClient(m.url())
	defer c.Close()

	_, err := c.Identify(context.Background(), IdentifyParams{
		UserID: "bob@example.com",
		UserPropertyOps: &UserPropertyOps{
			Set:     map[string]any{"plan": "enterprise"},
			SetOnce: map[string]any{"signup_source": "sales"},
			Add:     map[string]float64{"login_count": 1},
			Unset:   []string{"legacy_flag"},
		},
	})
	if err != nil {
		t.Fatalf("identify: %v", err)
	}

	reqs := m.getRequests()
	ops, ok := reqs[0].Body["user_property_ops"].(map[string]any)
	if !ok {
		t.Fatal("expected user_property_ops")
	}
	if set, ok := ops["$set"].(map[string]any); !ok || set["plan"] != "enterprise" {
		t.Errorf("expected $set.plan=enterprise, got %v", ops["$set"])
	}
}

func TestAPIErrorOnNon2xx(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusForbidden, `{"error": "invalid key"}`)

	c := testClient(m.url())
	defer c.Close()

	_, err := c.Query(context.Background(), "* | count")
	if err == nil {
		t.Fatal("expected error")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusForbidden {
		t.Errorf("expected status 403, got %d", apiErr.StatusCode)
	}
}

func TestRetryOnTransientError(t *testing.T) {
	m := newMockServer()
	defer m.close()

	// First two requests return 500, then 200.
	var callCount atomic.Int32
	m.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		m.mu.Lock()
		m.requests = append(m.requests, mockRequest{
			Path:    r.URL.Path,
			Method:  r.Method,
			Headers: r.Header.Clone(),
			Body:    parsed,
		})
		m.mu.Unlock()

		count := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if count <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error": "server error"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted": 1}`))
	})

	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 1
	})

	c.Track(Event{EventType: "test"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	// Wait for retries.
	time.Sleep(5 * time.Second)

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if callCount.Load() != 3 {
		t.Errorf("expected 3 requests (2 retries + 1 success), got %d", callCount.Load())
	}
}

func TestNoRetryOnPermanentError(t *testing.T) {
	m := newMockServer()
	defer m.close()

	m.setResponse(http.StatusBadRequest, `{"error": "bad request"}`)

	var errCount atomic.Int32
	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 1
		cfg.OnError = func(_ error) {
			errCount.Add(1)
		}
	})

	c.Track(Event{EventType: "test"})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Should only have 1 request (no retries for 400).
	if m.requestCount() != 1 {
		t.Errorf("expected 1 request (no retry on 400), got %d", m.requestCount())
	}

	if errCount.Load() != 1 {
		t.Errorf("expected 1 error callback, got %d", errCount.Load())
	}
}

func TestConcurrentTrack(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url(), func(cfg *Config) {
		cfg.BatchSize = 10
		cfg.QueueSize = 10000
	})

	var wg sync.WaitGroup
	for i := range 100 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for range 10 {
				c.Track(Event{EventType: "concurrent_test"})
			}
		}(i)
	}
	wg.Wait()

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reqs := m.getRequests()
	total := 0
	for _, r := range reqs {
		events, ok := r.Body["events"].([]any)
		if ok {
			total += len(events)
		}
	}
	if total != 1000 {
		t.Errorf("expected 1000 events, got %d", total)
	}
}

func TestFlushContextCancellation(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url(), func(cfg *Config) {
		cfg.FlushInterval = time.Hour
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately.

	err := c.Flush(ctx)
	if err == nil {
		t.Error("expected context cancellation error")
	}

	if closeErr := c.Close(); closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}
}

func TestQueryContextCancellation(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Query(ctx, "* | count")
	if err == nil {
		t.Error("expected context cancellation error")
	}
}

func TestDefaultConfig(t *testing.T) {
	c := mustNew(Config{APIKey: "sk_test", Disabled: true})
	defer c.Close()

	if c.cfg.BatchSize != defaultBatchSize {
		t.Errorf("expected default batch size %d, got %d", defaultBatchSize, c.cfg.BatchSize)
	}
	if c.cfg.FlushInterval != defaultFlushInterval {
		t.Errorf("expected default flush interval %v, got %v", defaultFlushInterval, c.cfg.FlushInterval)
	}
	if c.cfg.QueueSize != defaultQueueSize {
		t.Errorf("expected default queue size %d, got %d", defaultQueueSize, c.cfg.QueueSize)
	}
	if c.cfg.HTTPTimeout != defaultHTTPTimeout {
		t.Errorf("expected default HTTP timeout %v, got %v", defaultHTTPTimeout, c.cfg.HTTPTimeout)
	}
}

func TestBatchSizeCappedAtAPIMax(t *testing.T) {
	c := mustNew(Config{APIKey: "sk_test", BatchSize: 5000, Disabled: true})
	defer c.Close()

	if c.cfg.BatchSize != maxBatchAPISize {
		t.Errorf("expected batch size capped at %d, got %d", maxBatchAPISize, c.cfg.BatchSize)
	}
}

func TestHostIsRequired(t *testing.T) {
	t.Setenv("WIRELOG_HOST", "")
	c, err := New(Config{APIKey: "sk_test"})
	if !errors.Is(err, ErrNoHost) || c != nil {
		t.Fatalf("New without a host = %v, %v; want ErrNoHost", c, err)
	}

	disabled := mustNew(Config{APIKey: "sk_test", Disabled: true})
	_, err = disabled.Query(context.Background(), "* | count")
	if !errors.Is(err, ErrNoHost) {
		t.Fatalf("Query without a host = %v; want ErrNoHost", err)
	}

	t.Setenv("WIRELOG_HOST", "https://wirelog.example.com/")
	fromEnv := mustNew(Config{APIKey: "sk_test"})
	defer fromEnv.Close()
	if fromEnv.cfg.Host != "https://wirelog.example.com" {
		t.Fatalf("host from the environment = %q", fromEnv.cfg.Host)
	}
}

func TestHostTrailingSlashStripped(t *testing.T) {
	c := mustNew(Config{APIKey: "sk_test", Host: "https://wirelog.example.com/", Disabled: true})
	defer c.Close()

	if c.cfg.Host != "https://wirelog.example.com" {
		t.Errorf("expected trailing slash stripped, got %s", c.cfg.Host)
	}
}

func TestEventPropertiesAndUserProperties(t *testing.T) {
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())
	c.Track(Event{
		EventType: "purchase",
		UserID:    "u_1",
		EventProperties: map[string]any{
			"amount":  99.99,
			"product": "widget",
			"tags":    []string{"sale", "featured"},
		},
		UserProperties: map[string]any{
			"plan":  "pro",
			"email": "user@example.com",
		},
	})

	err := c.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}

	reqs := m.getRequests()
	events := reqs[0].Body["events"].([]any)
	event := events[0].(map[string]any)

	ep, ok := event["event_properties"].(map[string]any)
	if !ok {
		t.Fatal("expected event_properties")
	}
	if ep["product"] != "widget" {
		t.Errorf("expected product=widget, got %v", ep["product"])
	}

	up, ok := event["user_properties"].(map[string]any)
	if !ok {
		t.Fatal("expected user_properties")
	}
	if up["plan"] != "pro" {
		t.Errorf("expected plan=pro, got %v", up["plan"])
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestTrackNeverPanics(t *testing.T) {
	// Track should never panic even with weird inputs.
	m := newMockServer()
	defer m.close()

	c := testClient(m.url())

	// Empty event.
	c.Track(Event{})

	// Event with all fields.
	co := true
	c.Track(Event{
		EventType:        "test",
		UserID:           "u",
		DeviceID:         "d",
		SessionID:        "s",
		EventProperties:  map[string]any{"k": "v"},
		UserProperties:   map[string]any{"k": "v"},
		InsertID:         "id",
		Origin:           "server",
		ClientOriginated: &co,
		Time:             "2025-01-01T00:00:00Z",
		Library:          "test",
	})

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestGenerateInsertID(t *testing.T) {
	id1 := generateInsertID()
	id2 := generateInsertID()

	if id1 == "" || id2 == "" {
		t.Error("expected non-empty insert IDs")
	}
	if id1 == id2 {
		t.Error("expected unique insert IDs")
	}
	if len(id1) != 32 {
		t.Errorf("expected 32-char hex ID, got %d chars: %s", len(id1), id1)
	}
}

// newWithClock is a test helper that constructs a client with an injectable
// clock used for both event timestamps and rate-limiter timing.
func newWithClock(cfg Config, now func() time.Time) *Client {
	c := mustNew(cfg)
	if now != nil {
		c.now = now
		c.limiter = newRateLimiter(cfg.RateLimit, now)
	}
	return c
}

func TestNeverFollowsARedirectWithTheKey(t *testing.T) {
	var followed atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Add(1)
	}))
	defer elsewhere.Close()
	server := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer server.Close()

	reported := make(chan error, 1)
	c := testClient(server.URL, func(cfg *Config) { cfg.OnError = func(err error) { reported <- err } })
	defer c.Close()
	c.Track(Event{EventType: "signup"})
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, queryErr := c.Query(context.Background(), "* | count")

	close(reported)
	for _, err := range []error{<-reported, queryErr} {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTemporaryRedirect ||
			!strings.Contains(apiErr.Body, "final address") {
			t.Errorf("got %v, want an explained redirect error", err)
		}
	}
	if n := followed.Load(); n != 0 {
		t.Errorf("the key went to the other address %d times", n)
	}
}

func TestQueryResultIsWholeOrAnError(t *testing.T) {
	size := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
	}))
	defer server.Close()
	c := testClient(server.URL)
	defer c.Close()

	size = 3 << 20
	got, err := c.Query(context.Background(), "* | list")
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := got.(string); !ok || len(text) != size {
		t.Errorf("got %d of %d bytes", len(text), size)
	}

	size = maxQueryResult + 1
	_, err = c.Query(context.Background(), "* | list")
	if !errors.Is(err, ErrResultTooLarge) {
		t.Errorf("got %v, want ErrResultTooLarge", err)
	}
}

func TestOneUnsendableEventDoesNotCostTheOthers(t *testing.T) {
	ms := newMockServer()
	defer ms.server.Close()
	c := testClient(ms.server.URL, func(cfg *Config) { cfg.RateLimit.Disabled = true })
	defer c.Close()

	c.Track(Event{EventType: "bad", EventProperties: map[string]any{"n": math.NaN()}})
	props := map[string]any{"n": 1}
	c.Track(Event{EventType: "good", EventProperties: props})
	props["n"] = math.NaN()
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if n := ms.requestCount(); n != 1 {
		t.Errorf("sent %d requests, want 1", n)
	}
	if n := c.RateLimitStats().DroppedPayloadSize; n != 1 {
		t.Errorf("counted %d drops, want 1", n)
	}
}

func TestTrackDuringCloseDoesNotPanic(t *testing.T) {
	ms := newMockServer()
	defer ms.server.Close()
	for range 50 {
		c := testClient(ms.server.URL, func(cfg *Config) { cfg.QueueSize = 10 })
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !c.closed.Load() {
					c.Track(Event{EventType: "x"})
				}
				c.Track(Event{EventType: "x"})
			}()
		}
		time.Sleep(time.Millisecond)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
	}
}

func TestCloseEndsWhenTheServerDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	c := testClient(server.URL)
	c.closeTimeout = 20 * time.Millisecond
	c.Track(Event{EventType: "x"})
	if err := c.Close(); !errors.Is(err, ErrCloseTimeout) {
		t.Errorf("got %v, want ErrCloseTimeout", err)
	}
}

func TestOnErrorPanicKeepsTheSender(t *testing.T) {
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if sent.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"accepted":1}`))
	}))
	defer server.Close()
	c := testClient(server.URL, func(cfg *Config) {
		cfg.BatchSize = 1
		cfg.OnError = func(error) { panic("the application's mistake") }
	})
	c.Track(Event{EventType: "refused"})
	c.Track(Event{EventType: "accepted"})
	_ = c.Close()
	if got := sent.Load(); got != 2 {
		t.Fatalf("%d requests, want 2", got)
	}
}

func TestTrackAfterCloseIsReported(t *testing.T) {
	var reported error
	c := testClient("http://127.0.0.1:1", func(cfg *Config) { cfg.OnError = func(err error) { reported = err } })
	_ = c.Close()
	c.Track(Event{EventType: "late"})
	if !errors.Is(reported, ErrClosed) {
		t.Fatalf("reported %v, want ErrClosed", reported)
	}
}

func TestBatchesShareAConnection(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The body arrives after the headers, as through a proxy.
		_ = http.NewResponseController(w).Flush()
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte(`{"accepted":1}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	c := testClient(server.URL)
	defer c.Close()
	for range 5 {
		c.Track(Event{EventType: "x"})
		if err := c.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := connections.Load(); got != 1 {
		t.Errorf("5 batches used %d connections, want 1", got)
	}
}
