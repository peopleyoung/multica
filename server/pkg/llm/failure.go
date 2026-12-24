package llm

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// ErrTransport marks a failure of the actual HTTP attempt, independently of
// request validation, quota admission, and provider HTTP rejection responses.
var ErrTransport = errors.New("llm: model transport failed")

// TransportFailureKind returns fixed diagnostics without inspecting arbitrary
// error strings, which may contain endpoints, credentials or request content.
func TransportFailureKind(err error) string {
	switch {
	case errors.Is(err, ErrUploadTimeout):
		return "upload_timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	}
	var transport net.Error
	if errors.As(err, &transport) && transport.Timeout() {
		return "timeout"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	return "other"
}

// FailureCode is safe to log or return to a daemon. Never expose err.Error():
// upstream errors can contain credentials, request bodies or private URLs.
func FailureCode(err error) string {
	switch {
	case errors.Is(err, ErrUploadTimeout):
		return "model_transport_error"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "model_step_cancelled"
	case errors.Is(err, ErrTransport):
		return "model_transport_error"
	case errors.Is(err, ErrQuotaExceeded):
		var quota *QuotaError
		if errors.As(err, &quota) && quota.Reason == "request_exceeds_minute_budget" {
			return "model_request_exceeds_quota"
		}
		return "model_quota_exceeded"
	case errors.Is(err, ErrIncompleteResponse):
		reason, _, _ := FailureDetails(err)
		if reason == "length" || reason == "max_output_tokens" {
			return "model_output_limit_exceeded"
		}
		if reason == "stream_interrupted" {
			return "model_stream_interrupted"
		}
		return "model_response_incomplete"
	case errors.Is(err, ErrUpstreamResponse):
		return "model_upstream_error"
	case errors.Is(err, ErrEmptyResponse):
		return "model_response_empty"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "model_stream_interrupted"
	}
	var upstream *openai.Error
	if errors.As(err, &upstream) {
		switch upstream.StatusCode {
		case 400, 422:
			return "model_request_rejected"
		case 401, 403:
			return "model_authentication_failed"
		case 404:
			return "model_not_found"
		case 429:
			return "model_rate_limited"
		}
		return "model_upstream_error"
	}
	var stream *ssestream.StreamError
	if errors.As(err, &stream) {
		return "model_upstream_error"
	}
	var transport net.Error
	if errors.As(err, &transport) {
		return "model_transport_error"
	}
	return "model_step_failed"
}
