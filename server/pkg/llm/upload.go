package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	"github.com/openai/openai-go/v3/option"
)

// ModelUploadTimeout bounds connection establishment and request transmission,
// after quota admission. Model reasoning and streaming retain their own limits.
const ModelUploadTimeout = time.Minute

const maxModelUploadTimeout = 5 * time.Minute

// ParseUploadTimeout accepts a bounded connection/upload budget, independent of
// model reasoning and streaming. Empty configuration retains the default.
func ParseUploadTimeout(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return ModelUploadTimeout, nil
	}
	timeout, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || timeout <= 0 || timeout > maxModelUploadTimeout {
		return 0, errors.New("llm: upload timeout must be a positive duration no greater than 5m")
	}
	return timeout, nil
}

var ErrUploadTimeout = errors.New("llm: model request upload timed out")

type uploadBoundClient struct {
	upstream option.HTTPClient
	timeout  time.Duration
}

func (c *uploadBoundClient) Do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(c.timeout, func() { cancel(ErrUploadTimeout) })
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				timer.Stop()
			}
		},
	})
	response, err := c.upstream.Do(req.Clone(ctx))
	if err != nil {
		timer.Stop()
		cause := context.Cause(ctx)
		cancel(nil)
		if errors.Is(cause, ErrUploadTimeout) {
			return nil, ErrUploadTimeout
		}
		return response, errors.Join(ErrTransport, err)
	}
	// Injected clients may not implement httptrace; receiving a response also
	// ends the upload phase. Keep cancellation alive until the stream closes.
	timer.Stop()
	response.Body = &uploadBody{ReadCloser: response.Body, cancel: func() { cancel(nil) }}
	return response, nil
}

type uploadBody struct {
	io.ReadCloser
	cancel func()
	once   sync.Once
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.once.Do(b.cancel)
	}
	return n, err
}

func (b *uploadBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.cancel)
	return err
}
