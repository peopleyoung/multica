package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

var (
	ErrQuotaExceeded        = errors.New("llm: shared model quota exceeded")
	ErrAdmissionUnavailable = errors.New("llm: model admission unavailable")
	ErrRequestTooLarge      = errors.New("llm: model request too large")
)

// MaxRequestBytes bounds model payloads, including inline images and history,
// at both the Harness gateway and the shared admission transport.
const MaxRequestBytes = 32 << 20

// CallScope is supplied by trusted application code, never upstream headers.
// Scope identifiers are audit fields, not metric labels.
type CallScope struct {
	WorkspaceID string
	TaskID      string
	SessionID   string
	Purpose     string
}

// QuotaError identifies a temporary denial before any upstream HTTP request.
// RetryAfter is zero when a single request cannot fit the configured limit.
type QuotaError struct {
	Reason     string
	RetryAfter time.Duration
}

func (e *QuotaError) Error() string { return ErrQuotaExceeded.Error() }
func (e *QuotaError) Unwrap() error { return ErrQuotaExceeded }

type admissionEventKey struct{}

type scopeContextKey struct{}

func WithCallScope(ctx context.Context, scope CallScope) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

type Call struct {
	Scope          CallScope
	Model          string
	RetryAttempt   int
	ReservedTokens int64
}

type CallResult struct {
	Outcome    string
	HTTPStatus int
	Duration   time.Duration
	Usage      *Usage
}

// Admission reserves one upstream HTTP attempt. SDK error retries and parameter
// negotiation acquire separate reservations. Finish must be idempotent.
type Admission interface {
	Acquire(context.Context, Call) (func(context.Context, CallResult) error, error)
}

type admittedClient struct {
	upstream interface {
		Do(*http.Request) (*http.Response, error)
	}
	admission     Admission
	model         string
	contextTokens int64
}

func (c *admittedClient) Do(req *http.Request) (*http.Response, error) {
	// Every admitted request has a hard upper bound below its database lease.
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Minute)
	req = req.Clone(ctx)
	if req.Body == nil {
		cancel()
		return nil, ErrAdmissionUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, MaxRequestBytes+1))
	_ = req.Body.Close()
	if len(raw) > MaxRequestBytes {
		cancel()
		// A nil response would make the SDK retry this deterministic rejection
		// as a transport failure, even though admission has not been acquired.
		return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{"X-Should-Retry": {"false"}}, Body: http.NoBody, Request: req}, ErrRequestTooLarge
	}
	if err != nil {
		cancel()
		return nil, ErrAdmissionUnavailable
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	var params struct {
		MaxCompletionTokens int64 `json:"max_completion_tokens"`
		MaxTokens           int64 `json:"max_tokens"`
		MaxOutputTokens     int64 `json:"max_output_tokens"`
		Stream              bool  `json:"stream"`
	}
	if json.Unmarshal(raw, &params) != nil {
		cancel()
		return nil, ErrAdmissionUnavailable
	}
	output := max(params.MaxCompletionTokens, params.MaxTokens, params.MaxOutputTokens)
	if output <= 0 || output > 1_000_000 {
		cancel()
		return nil, ErrAdmissionUnavailable
	}
	scope, _ := ctx.Value(scopeContextKey{}).(CallScope)
	attempt, _ := strconv.Atoi(req.Header.Get("X-Stainless-Retry-Count"))
	reservation, err := requestTokenReservation(raw, output, c.contextTokens)
	if err != nil {
		cancel()
		return nil, err
	}
	call := Call{Scope: scope, Model: c.model, RetryAttempt: max(0, attempt), ReservedTokens: reservation}
	finish, err := acquireWithWait(ctx, c.admission, call)
	if err != nil {
		cancel()
		// The SDK retries nil-response errors as transport failures. Admission has
		// already exhausted its own bounded wait policy; this local response stops
		// that retry loop while the original error remains the returned failure.
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"X-Should-Retry": {"false"}}, Body: http.NoBody, Request: req}, err
	}
	started := time.Now()
	resp, err := c.upstream.Do(req)
	if err != nil {
		outcome := "failed"
		if ctx.Err() != nil {
			outcome = "cancelled"
		}
		finishAdmission(ctx, finish, CallResult{Outcome: outcome, Duration: time.Since(started)})
		cancel()
		return nil, err
	}
	resp.Body = &admittedBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, finish: finish, started: started, status: resp.StatusCode, streaming: params.Stream, responses: params.MaxOutputTokens > 0}
	return resp, nil
}

// acquireWithWait retains the exact request and its durable tool history while
// admission is denied. No transaction or reservation is held during the wait.
func acquireWithWait(ctx context.Context, admission Admission, call Call) (func(context.Context, CallResult) error, error) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		finish, err := admission.Acquire(ctx, call)
		if err == nil {
			return finish, nil
		}
		// Connection diagnostics report quota denial instead of waiting until
		// their shorter probe deadline hides it behind a cancellation error.
		if call.Scope.Purpose == "connection_test" {
			return nil, err
		}
		var quota *QuotaError
		if !errors.As(err, &quota) || quota.RetryAfter <= 0 || !time.Now().Before(deadline) {
			return nil, err
		}
		if emit, ok := ctx.Value(admissionEventKey{}).(func(Event) error); ok && emit != nil {
			// Use the existing display-only event so installed daemons can read it.
			if err := emit(Event{Text: "\n[Waiting for shared model quota; completed tools are preserved.]\n"}); err != nil {
				return nil, err
			}
		}
		timer := time.NewTimer(min(quota.RetryAfter, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// requestTokenReservation keeps transport bytes out of the vision estimate.
// Without a provider-specific image tokenizer, 64 Ki tokens per image is a
// conservative provisional allowance, capped by the configured context window.
// Finish replaces this reservation with reported input/output token usage.
func requestTokenReservation(raw []byte, output, contextTokens int64) (int64, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return 0, ErrAdmissionUnavailable
	}
	images := int64(0)
	for _, key := range []string{"messages", "input"} {
		var messages []map[string]json.RawMessage
		if json.Unmarshal(envelope[key], &messages) != nil {
			continue
		}
		changed := false
		for _, message := range messages {
			var parts []map[string]json.RawMessage
			if json.Unmarshal(message["content"], &parts) != nil {
				continue
			}
			for _, part := range parts {
				var kind string
				_ = json.Unmarshal(part["type"], &kind)
				if kind != "image_url" && kind != "input_image" {
					continue
				}
				images++
				delete(part, "image_url")
				changed = true
			}
			if changed {
				message["content"], _ = json.Marshal(parts)
			}
		}
		if changed {
			envelope[key], _ = json.Marshal(messages)
		}
	}
	if images == 0 {
		return int64(len(raw)) + output, nil
	}
	if contextTokens <= 0 {
		return 0, ErrAdmissionUnavailable
	}
	text, err := json.Marshal(envelope)
	if err != nil {
		return 0, ErrAdmissionUnavailable
	}
	return min(contextTokens, int64(len(text))+output+images*(64<<10)), nil
}

// Usage observation is independent of executable response validation. A model
// step may fail validation after the upstream has already billed its tokens.
// Only bounded usage metadata is retained; response text is never logged/stored.
type admittedBody struct {
	io.ReadCloser
	ctx              context.Context
	cancel           context.CancelFunc
	finish           func(context.Context, CallResult) error
	started          time.Time
	status           int
	streaming        bool
	responses        bool
	once             sync.Once
	mu               sync.Mutex
	buffer           []byte
	discard          bool
	eof              bool
	usage            *Usage
	failedTerminal   bool
	terminalObserved bool
}

func (b *admittedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status >= 200 && b.status < 300 {
		if b.streaming {
			for _, part := range bytes.SplitAfter(p[:n], []byte{'\n'}) {
				limit := 64 << 10
				if b.responses {
					limit = 4 << 20
				}
				if len(b.buffer)+len(part) > limit {
					b.buffer, b.discard = nil, true
				}
				if !b.discard {
					b.buffer = append(b.buffer, part...)
				}
				if bytes.HasSuffix(part, []byte{'\n'}) {
					line := bytes.TrimSpace(b.buffer)
					if bytes.HasPrefix(line, []byte("data:")) {
						payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
						b.observeUsage(payload)
					}
					b.buffer, b.discard = nil, false
				}
			}
		} else if !b.discard {
			if len(b.buffer)+n > 4<<20 {
				b.buffer, b.discard = nil, true
			} else {
				b.buffer = append(b.buffer, p[:n]...)
			}
		}
	}
	b.eof = b.eof || err == io.EOF
	return n, err
}

type responsesUsage struct {
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Details struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (b *admittedBody) observeUsage(raw []byte) {
	var response struct {
		Type     string `json:"type"`
		Response *struct {
			Usage  *responsesUsage `json:"usage"`
			Status string          `json:"status"`
			Error  struct {
				Code string `json:"code"`
			} `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &response) == nil && (response.Type == "response.completed" || response.Type == "response.incomplete" || response.Type == "response.failed") && response.Response != nil {
		b.terminalObserved = true
		b.failedTerminal = response.Type != "response.completed" || response.Response.Status != "completed" || response.Response.Error.Code != ""
		if u := response.Response.Usage; u != nil && u.Input != nil && u.Output != nil && *u.Input >= 0 && *u.Output >= 0 && u.Details.Cached >= 0 && u.Details.Cached <= *u.Input && *u.Input <= 1_000_000_000 && *u.Output <= 1_000_000_000 {
			b.usage = &Usage{InputTokens: *u.Input, OutputTokens: *u.Output, CachedTokens: u.Details.Cached}
		}
		return
	}
	var frame struct {
		Choices []struct {
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Error json.RawMessage `json:"error"`
		Usage *struct {
			Input   *int64 `json:"prompt_tokens"`
			Output  *int64 `json:"completion_tokens"`
			Details struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &frame) != nil {
		return
	}
	if len(frame.Error) > 0 && string(frame.Error) != "null" {
		b.failedTerminal = true
	}
	for _, choice := range frame.Choices {
		if choice.Finish != "" {
			b.terminalObserved = true
			if choice.Finish != "stop" && choice.Finish != "tool_calls" {
				b.failedTerminal = true
			}
		}
	}
	if frame.Usage == nil {
		return
	}
	u := frame.Usage
	if u.Input == nil || u.Output == nil || *u.Input < 0 || *u.Output < 0 || u.Details.Cached < 0 || u.Details.Cached > *u.Input || *u.Input > 1_000_000_000 || *u.Output > 1_000_000_000 {
		return
	}
	b.usage = &Usage{InputTokens: *u.Input, OutputTokens: *u.Output, CachedTokens: u.Details.Cached}
}

func (b *admittedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		defer b.cancel()
		if !b.streaming && !b.discard {
			b.observeUsage(b.buffer)
		}
		outcome := "failed"
		if b.status >= 200 && b.status < 300 && !b.failedTerminal && ((!b.streaming && b.eof) || (b.streaming && b.terminalObserved)) {
			outcome = "completed"
		} else if b.ctx.Err() != nil {
			outcome = "cancelled"
		}
		finishAdmission(b.ctx, b.finish, CallResult{Outcome: outcome, HTTPStatus: b.status, Duration: time.Since(b.started), Usage: b.usage})
	})
	return err
}

func finishAdmission(ctx context.Context, finish func(context.Context, CallResult) error, result CallResult) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := finish(ctx, result); err != nil {
		// Database/gateway errors can carry private URLs. Keep the reservation
		// conservative until lease expiry and emit only a stable diagnostic.
		slog.Error("model call accounting unavailable; reservation retained")
	}
}
