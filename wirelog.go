// Package wirelog provides a Go client for the WireLog analytics API.
//
// Zero external dependencies — stdlib only. Track() is non-blocking and
// never returns an error; events are buffered in memory and flushed to
// the API in batches by a background goroutine. The client is safe for
// concurrent use and designed to never crash the host application.
//
// Quick start:
//
//	client, err := wirelog.New(wirelog.Config{
//	    APIKey: "sk_your_key",
//	    Host:   "https://wirelog.example.com",
//	})
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer client.Close()
//
//	client.Track(wirelog.Event{
//	    EventType:       "signup",
//	    UserID:          "u_123",
//	    EventProperties: map[string]any{"plan": "free"},
//	})
package wirelog

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Version is the client library version.
const Version = "0.4.0"

const (
	defaultBatchSize     = 10
	defaultFlushInterval = 2 * time.Second
	defaultQueueSize     = 10000
	defaultHTTPTimeout   = 30 * time.Second
	defaultCloseTimeout  = 10 * time.Second

	maxRetries      = 3
	retryBaseDelay  = 1 * time.Second
	maxRetryDelay   = 30 * time.Second
	maxBatchAPISize = 2000
	maxResponseBody = 64 << 10 // for everything but query results
	maxQueryResult  = 32 << 20 // the server's largest result
)

// Sentinel errors.
var (
	// ErrNoHost is returned by New when neither Config.Host nor WIRELOG_HOST is set.
	ErrNoHost = errors.New("wirelog: host is required: set Config.Host or WIRELOG_HOST to your WireLog server's URL")

	// ErrClosed is passed to OnError when an event is dropped because Track was
	// called after Close.
	ErrClosed = errors.New("wirelog: client is closed")

	// ErrQueueFull is passed to OnError when an event is dropped because the
	// internal buffer is at capacity.
	ErrQueueFull = errors.New("wirelog: event dropped (queue full)")

	// ErrRateLimited is passed to OnError when an event is dropped by the
	// per-client-instance rate limiter (burst or sustained windows).
	ErrRateLimited = errors.New("wirelog: event dropped (rate limited)")

	// ErrPayloadTooLarge is passed to OnError when an event's serialized JSON
	// exceeds the configured per-event size cap (default 64 KiB).
	ErrPayloadTooLarge = errors.New("wirelog: event dropped (payload too large)")

	// ErrCloseTimeout is returned by Close when buffered events are still
	// unsent after 10 seconds.
	ErrCloseTimeout = errors.New("wirelog: close timed out with unsent events")

	// ErrResultTooLarge is returned by Query for a result over 32 MiB.
	ErrResultTooLarge = errors.New("wirelog: query result is larger than 32 MiB")
)

// APIError is returned when the WireLog API responds with a non-2xx status.
// The client doesn't follow redirects, because that would send the API key to
// another address, so a 3xx status is an error too.
// RetryAfter is set to the parsed Retry-After header duration on 429 responses
// (zero if absent or unparseable).
type APIError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("wirelog: API %d: %s", e.StatusCode, e.Body)
}

// Config holds client configuration.
type Config struct {
	// APIKey is the WireLog API key (pk_, sk_, or aat_).
	// Falls back to WIRELOG_API_KEY env var if empty.
	APIKey string

	// Host is your WireLog server's URL. Required unless Disabled is set.
	// Falls back to WIRELOG_HOST env var if empty.
	Host string

	// BatchSize is the maximum number of events per batch request.
	// Default 10. Capped at 2000 (server limit).
	BatchSize int

	// FlushInterval is the maximum time between automatic flushes.
	// Default 2s.
	FlushInterval time.Duration

	// QueueSize is the maximum number of events buffered in memory.
	// When full, new events are dropped (oldest-first is not practical
	// with channels, so newest events are dropped). Default 10000.
	QueueSize int

	// HTTPTimeout is the timeout for individual HTTP requests.
	// Default 30s.
	HTTPTimeout time.Duration

	// OnError is called when a background error occurs (failed flush,
	// dropped event, etc). Called from a background goroutine — must be
	// safe for concurrent use. If nil, errors are silently discarded.
	OnError func(error)

	// Disabled disables all tracking. Track() becomes a no-op.
	// Query and Identify still work when Host is set. Useful for test environments.
	Disabled bool

	// RateLimit configures per-client-instance burst and sustained limits,
	// plus the per-event payload size cap. Zero-valued fields use sensible
	// server defaults (200/sec burst with capacity 2000, 10000/min,
	// 500000/hr, 10000000/day, 64 KiB max event size). Set
	// RateLimit.Disabled = true to bypass.
	RateLimit RateLimitConfig
}

// Event represents a single analytics event.
type Event struct {
	EventType        string         `json:"event_type"`
	UserID           string         `json:"user_id,omitempty"`
	DeviceID         string         `json:"device_id,omitempty"`
	SessionID        string         `json:"session_id,omitempty"`
	EventProperties  map[string]any `json:"event_properties,omitempty"`
	UserProperties   map[string]any `json:"user_properties,omitempty"`
	InsertID         string         `json:"insert_id,omitempty"`
	Origin           string         `json:"origin,omitempty"`
	ClientOriginated *bool          `json:"clientOriginated,omitempty"` //nolint:tagliatelle // matches API field name
	Time             string         `json:"time,omitempty"`
	Library          string         `json:"library,omitempty"`
}

// TrackResult is the API response from a track request.
type TrackResult struct {
	Accepted int `json:"accepted"`
}

// IdentifyParams holds parameters for the Identify call.
type IdentifyParams struct {
	UserID          string           `json:"user_id"`
	DeviceID        string           `json:"device_id,omitempty"`
	UserProperties  map[string]any   `json:"user_properties,omitempty"`
	UserPropertyOps *UserPropertyOps `json:"user_property_ops,omitempty"`
}

// UserPropertyOps supports atomic profile property operations.
type UserPropertyOps struct {
	Set     map[string]any     `json:"$set,omitempty"`      //nolint:tagliatelle // matches API field name
	SetOnce map[string]any     `json:"$set_once,omitempty"` //nolint:tagliatelle // matches API field name
	Add     map[string]float64 `json:"$add,omitempty"`      //nolint:tagliatelle // matches API field name
	Unset   []string           `json:"$unset,omitempty"`    //nolint:tagliatelle // matches API field name
}

// IdentifyResult is the API response from an identify call.
type IdentifyResult struct {
	OK bool `json:"ok"`
}

// QueryOption configures a Query request.
type QueryOption func(*queryConfig)

type queryConfig struct {
	Format string
	Limit  int
	Offset int
}

// WithFormat sets the query output format ("llm", "json", or "csv").
func WithFormat(format string) QueryOption {
	return func(c *queryConfig) { c.Format = format }
}

// WithLimit sets the maximum number of result rows.
func WithLimit(limit int) QueryOption {
	return func(c *queryConfig) { c.Limit = limit }
}

// WithOffset sets the result row offset for pagination.
func WithOffset(offset int) QueryOption {
	return func(c *queryConfig) { c.Offset = offset }
}

// Client is a WireLog analytics client. It is safe for concurrent use.
type Client struct {
	cfg        Config
	httpClient *http.Client
	queue      chan json.RawMessage // serialized in Track, so callers may reuse their maps
	flushCh    chan chan error
	closing    chan struct{}
	stopped    chan struct{}
	closed     atomic.Bool
	limiter    *rateLimiter
	now        func() time.Time // override for tests; defaults to time.Now

	closeTimeout time.Duration
}

// New creates a new WireLog client and starts a background flush worker.
// Call Close() when done to flush remaining events and release resources.
// It returns ErrNoHost when no host is configured and the client is not disabled.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("WIRELOG_API_KEY")
	}
	if cfg.Host == "" {
		cfg.Host = os.Getenv("WIRELOG_HOST")
	}
	cfg.Host = strings.TrimRight(cfg.Host, "/")
	if cfg.Host == "" && !cfg.Disabled {
		return nil, ErrNoHost
	}

	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	if cfg.BatchSize > maxBatchAPISize {
		cfg.BatchSize = maxBatchAPISize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.HTTPTimeout <= 0 {
		cfg.HTTPTimeout = defaultHTTPTimeout
	}
	c := &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: cfg.HTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		queue:   make(chan json.RawMessage, cfg.QueueSize),
		flushCh: make(chan chan error, 1),
		closing: make(chan struct{}),
		stopped: make(chan struct{}),
		now:     time.Now,

		closeTimeout: defaultCloseTimeout,
	}
	c.limiter = newRateLimiter(cfg.RateLimit, c.now)

	if !cfg.Disabled {
		go c.worker()
	}

	return c, nil
}

// RateLimitStats returns a snapshot of rate-limiter drop counters.
// Safe to call concurrently.
func (c *Client) RateLimitStats() RateLimitStats {
	return c.limiter.Stats()
}

// Track enqueues an event for asynchronous delivery. It never blocks and
// never returns an error. The event is dropped (and OnError is called if
// configured) when any of the following apply:
//   - the per-client-instance rate limiter rejects it (burst or sustained);
//   - its serialized JSON exceeds the configured per-event size cap;
//   - the internal buffer is at capacity;
//   - the client is closed.
//
// Track auto-generates insert_id and time if not set on the event.
func (c *Client) Track(event Event) {
	if c.cfg.Disabled {
		return
	}
	if c.closed.Load() {
		c.reportError(ErrClosed)
		return
	}

	// L1+L2: rate limit BEFORE any allocation so a hot loop is cheap.
	if reason := c.limiter.Allow(); reason != DropNone {
		c.reportError(fmt.Errorf("%w: %s", ErrRateLimited, reason))
		return
	}

	if event.InsertID == "" {
		event.InsertID = generateInsertID()
	}
	if event.Time == "" {
		event.Time = c.now().UTC().Format(time.RFC3339)
	}
	if event.Library == "" {
		event.Library = "wirelog-go/" + Version
	}

	// L5: per-event payload size cap. Check after enrichment so we measure
	// the true wire size, but reject before queueing. An event that can't be
	// serialized is dropped here too, or it would cost its whole batch.
	body, err := json.Marshal(event)
	maxBytes := c.limiter.MaxEventBytes()
	if err != nil || (maxBytes > 0 && len(body) > maxBytes) {
		c.limiter.recordPayloadDrop()
		c.reportError(ErrPayloadTooLarge)
		return
	}

	select {
	case c.queue <- body:
	default:
		c.reportError(ErrQueueFull)
	}
}

// Flush blocks until all currently buffered events have been sent to the
// API (or the context is cancelled). Safe to call concurrently.
func (c *Client) Flush(ctx context.Context) error {
	if c.cfg.Disabled {
		return nil
	}

	done := make(chan error, 1)
	select {
	case c.flushCh <- done:
	case <-c.stopped:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wirelog: flush cancelled: %w", ctx.Err())
	}

	select {
	case err := <-done:
		return err
	case <-c.stopped:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wirelog: flush cancelled: %w", ctx.Err())
	}
}

// Close flushes remaining events and stops the background worker.
// It blocks until all events are sent, or returns ErrCloseTimeout after 10
// seconds, while sending goes on in the background. After Close returns,
// Track() calls are silently dropped.
// Close is idempotent — subsequent calls return nil immediately.
func (c *Client) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}

	if c.cfg.Disabled {
		return nil
	}

	// Signal the worker to drain and exit. The queue stays open, because a
	// Track call that is under way would panic on a closed one.
	close(c.closing)
	select {
	case <-c.stopped:
		return nil
	case <-time.After(c.closeTimeout):
		return ErrCloseTimeout
	}
}

// Query runs a pipe DSL query synchronously and returns the result.
// For format "json", the result is a decoded JSON value (map/slice).
// For "llm" or "csv", the result is a string.
func (c *Client) Query(ctx context.Context, q string, opts ...QueryOption) (any, error) {
	cfg := queryConfig{Format: "llm", Limit: 100, Offset: 0}
	for _, opt := range opts {
		opt(&cfg)
	}

	body := map[string]any{
		"q":      q,
		"format": cfg.Format,
		"limit":  cfg.Limit,
		"offset": cfg.Offset,
	}

	return c.post(ctx, "/query", body, maxQueryResult)
}

// Identify binds a device to a user and/or sets profile properties.
//
// Identify counts against the same per-instance rate limiter as Track so a
// component remount loop or startup loop can't open unbounded identify
// requests. When the limiter rejects the call, ErrRateLimited is returned.
func (c *Client) Identify(ctx context.Context, params IdentifyParams) (*IdentifyResult, error) {
	if reason := c.limiter.Allow(); reason != DropNone {
		return nil, fmt.Errorf("%w: %s", ErrRateLimited, reason)
	}

	result, err := c.post(ctx, "/identify", params, maxResponseBody)
	if err != nil {
		return nil, err
	}

	data, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("wirelog: re-marshal identify response: %w", err)
	}

	var ir IdentifyResult
	if err := json.Unmarshal(data, &ir); err != nil {
		return nil, fmt.Errorf("wirelog: decode identify response: %w", err)
	}
	return &ir, nil
}

// --- Background worker ---

func (c *Client) worker() {
	defer close(c.stopped)
	defer func() {
		if r := recover(); r != nil {
			c.reportError(fmt.Errorf("wirelog: worker panic recovered: %v", r))
		}
	}()

	batch := make([]json.RawMessage, 0, c.cfg.BatchSize)
	ticker := time.NewTicker(c.cfg.FlushInterval)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		toSend := batch
		batch = make([]json.RawMessage, 0, c.cfg.BatchSize)
		c.sendBatchWithRetry(toSend)
	}

	for {
		select {
		case <-c.closing:
			c.drainQueue(&batch)
			flush()
			return

		case event := <-c.queue:
			batch = append(batch, event)
			if len(batch) >= c.cfg.BatchSize {
				flush()
			}

		case <-ticker.C:
			flush()

		case done := <-c.flushCh:
			// Drain everything currently in the queue into batches.
			c.drainQueue(&batch)
			flush()
			done <- nil
		}
	}
}

func (c *Client) drainQueue(batch *[]json.RawMessage) {
	for {
		select {
		case event := <-c.queue:
			*batch = append(*batch, event)
			if len(*batch) >= c.cfg.BatchSize {
				toSend := *batch
				*batch = make([]json.RawMessage, 0, c.cfg.BatchSize)
				c.sendBatchWithRetry(toSend)
			}
		default:
			return
		}
	}
}

// --- HTTP transport ---

type trackPayload struct {
	Events []json.RawMessage `json:"events"`
}

func (c *Client) sendBatchWithRetry(events []json.RawMessage) {
	for attempt := range maxRetries + 1 {
		err := c.sendBatch(events)
		if err == nil {
			return
		}

		var apiErr *APIError
		if errors.As(err, &apiErr) && !isRetryable(apiErr.StatusCode) {
			c.reportError(err)
			return
		}

		if attempt >= maxRetries {
			c.reportError(fmt.Errorf("wirelog: max retries exceeded: %w", err))
			return
		}

		// L6: prefer the server-provided Retry-After when present.
		var delay time.Duration
		if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
			delay = apiErr.RetryAfter
		} else {
			delay = retryBaseDelay << uint(attempt) //nolint:gosec // intentional shift for backoff
		}
		if delay > maxRetryDelay {
			delay = maxRetryDelay
		}
		time.Sleep(delay)
	}
}

func (c *Client) sendBatch(events []json.RawMessage) error {
	payload := trackPayload{Events: events}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("wirelog: marshal batch: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.HTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Host+"/track", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("wirelog: create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wirelog-go/"+Version)
	req.Header.Set("X-API-Key", c.cfg.APIKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("wirelog: HTTP request: %w", err)
	}
	defer resp.Body.Close()

	err = c.checkStatus(resp)
	if err == nil {
		// Read to the end, or the next batch needs a new connection. The events are
		// stored, so it doesn't matter when this fails.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
	}
	return err
}

// checkStatus returns an APIError unless the server accepted the request.
func (c *Client) checkStatus(resp *http.Response) error {
	if resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}

	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.now()),
	}
	if resp.StatusCode < http.StatusBadRequest {
		apiErr.Body = "the server redirects to another address; set Host to the final address"
		return apiErr
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	apiErr.Body = string(body)
	return apiErr
}

func (c *Client) post(ctx context.Context, path string, body any, maxBytes int64) (any, error) {
	if c.cfg.Host == "" {
		return nil, ErrNoHost
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("wirelog: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Host+path, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("wirelog: create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wirelog-go/"+Version)
	req.Header.Set("X-API-Key", c.cfg.APIKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wirelog: HTTP request: %w", err)
	}
	defer resp.Body.Close()

	if statusErr := c.checkStatus(resp); statusErr != nil {
		return nil, statusErr
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("wirelog: read response: %w", err)
	}
	if int64(len(respBody)) > maxBytes {
		return nil, ErrResultTooLarge
	}

	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		var result any
		if unmarshalErr := json.Unmarshal(respBody, &result); unmarshalErr != nil {
			return nil, fmt.Errorf("wirelog: decode JSON response: %w", unmarshalErr)
		}
		return result, nil
	}

	return string(respBody), nil
}

// --- Helpers ---

func isRetryable(status int) bool {
	return status == http.StatusTooManyRequests || (status >= http.StatusInternalServerError && status < 600)
}

// parseRetryAfter parses a Retry-After header value, supporting both the
// delta-seconds form and the HTTP-date form. Returns 0 if the value is
// missing or unparseable. Negative or zero deltas return 0.
func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(min(seconds, math.MaxInt32)) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		delta := when.Sub(now)
		if delta <= 0 {
			return 0
		}
		return delta
	}
	return 0
}

func (c *Client) reportError(err error) {
	if c.cfg.OnError == nil {
		return
	}
	defer func() { _ = recover() }() // a panic there must not end the sender
	c.cfg.OnError(err)
}

func generateInsertID() string {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	if err != nil {
		// Extremely unlikely — fallback to timestamp.
		return fmt.Sprintf("evt_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
