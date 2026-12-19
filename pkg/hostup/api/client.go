// SPDX-License-Identifier: Apache-2.0
//
// Package api is a client for the HostUp v2 REST API
// (https://cloud.hostup.se/api/v2).
//
// It covers the volume endpoints the CSI driver needs (list/get/create/
// delete/attach/detach), read-only VPS disk and job helpers, RFC 7807 error
// parsing, and retry/backoff tuned for the documented 300-requests-per-5-
// minutes rate limit.
//
// The HTTP core (auth, retry, 429/Retry-After handling, Problem Details
// parsing) is adapted from libdns-hostup (github.com/libdns/hostup, MIT,
// copyright Joakim Nohlgård), with exponential backoff plus jitter replacing
// the original linear delays. The package is DNS-agnostic by design so it
// can later be extracted as a shared hostup-api module.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBaseURL     = "https://cloud.hostup.se/api/v2"
	defaultHTTPTimeout = 30 * time.Second
	defaultMaxAttempts = 3
	defaultRetryBase   = 100 * time.Millisecond
	maxRetryBackoff    = 5 * time.Second
)

// Client is a HostUp API client. It is safe for concurrent use.
type Client struct {
	httpClient  *http.Client
	apiKey      string
	baseURL     string
	maxAttempts int
	retryBase   time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL overrides the API base URL (used by tests).
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = u } }

// WithHTTPClient replaces the underlying HTTP client (tests, timeouts).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.httpClient = h } }

// WithRetry sets the total attempt count and the base backoff delay.
func WithRetry(maxAttempts int, base time.Duration) Option {
	return func(c *Client) {
		if maxAttempts > 0 {
			c.maxAttempts = maxAttempts
		}
		if base > 0 {
			c.retryBase = base
		}
	}
}

// New returns a Client authenticated with apiKey.
func New(apiKey string, opts ...Option) *Client {
	c := &Client{
		httpClient:  &http.Client{Timeout: defaultHTTPTimeout},
		apiKey:      apiKey,
		baseURL:     defaultBaseURL,
		maxAttempts: defaultMaxAttempts,
		retryBase:   defaultRetryBase,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// do executes req with authentication and the retry policy:
//
//   - 429: always retried; honours Retry-After when present, else
//     exponential backoff with jitter.
//   - 5xx: retried for idempotent methods (GET/HEAD/DELETE) only. For
//     POST/PUT the error is returned immediately: a 5xx may have been
//     served after the side effect happened, and re-sending a create or
//     attach could duplicate it. Callers guard non-idempotent operations
//     with state checks instead.
//   - transport errors: retried for all methods (a POST that never got a
//     response most likely never reached the server; the duplicate-create
//     risk is guarded at the caller layer by name matching).
func (c *Client) do(ctx context.Context, req *http.Request) (*http.Response, error) {
	c.setHeaders(req)

	var lastErr error
	for attempt := range c.maxAttempts {
		if attempt > 0 {
			if err := resetBody(req); err != nil {
				return nil, err
			}
		}

		resp, err := c.httpClient.Do(req.WithContext(ctx))
		if err != nil {
			lastErr = err
			if attempt == c.maxAttempts-1 {
				break
			}
			if err := sleepCtx(ctx, c.backoff(attempt, nil)); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode >= 500 && isIdempotent(req.Method)) {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastErr = newAPIError(resp.StatusCode, body)
			if attempt == c.maxAttempts-1 {
				return nil, lastErr
			}
			if err := sleepCtx(ctx, c.backoff(attempt, resp.Header)); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode >= 500 {
			// Non-idempotent method and 5xx: do not retry (see policy).
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, newAPIError(resp.StatusCode, body)
		}

		return resp, nil
	}
	return nil, lastErr
}

// backoff returns the delay before the next attempt. Retry-After wins when
// present; otherwise exponential backoff with up to 50% jitter, capped.
func (c *Client) backoff(attempt int, header http.Header) time.Duration {
	if d, ok := retryAfter(header); ok {
		return d
	}
	d := c.retryBase * (1 << uint(attempt))
	if d > maxRetryBackoff {
		d = maxRetryBackoff
	}
	if jitter := time.Duration(rand.Float64() * float64(d) * 0.5); jitter > 0 {
		d += jitter
	}
	return d
}

// retryAfter parses a Retry-After header expressed in seconds.
func retryAfter(header http.Header) (time.Duration, bool) {
	if header == nil {
		return 0, false
	}
	if val := header.Get("Retry-After"); val != "" {
		if secs, err := strconv.Atoi(val); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second, true
		}
	}
	return 0, false
}

// rootURL returns the server root, with the /api/v2 suffix removed. The
// legacy jobs endpoint lives at /api/jobs/{id}, outside the v2 base path.
func (c *Client) rootURL() string {
	return strings.TrimSuffix(c.baseURL, "/api/v2")
}

// newRequest builds a request against the client's base URL. A non-nil body
// is JSON-marshaled over a bytes.Reader so http.NewRequest sets GetBody,
// which do uses to rebuild the body on retries.
func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	return req, nil
}

// doJSON performs req, maps non-2xx responses to *APIError, and decodes a
// successful JSON body into dst (dst may be nil to ignore the body).
func (c *Client) doJSON(req *http.Request, dst any) error {
	resp, err := c.do(req.Context(), req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newAPIError(resp.StatusCode, body)
	}
	if dst == nil {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("decode response: %w (body: %.200s)", err, body)
	}
	return nil
}

// setHeaders sets authentication and content headers on the request.
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if req.GetBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
}

// resetBody rebuilds the request body before a retry: the HTTP client
// consumes req.Body while sending, so a retried request would otherwise
// re-send an empty body.
func resetBody(req *http.Request) error {
	if req.GetBody == nil {
		return nil
	}
	body, err := req.GetBody()
	if err != nil {
		return err
	}
	req.Body = body
	return nil
}

// sleepCtx sleeps for d, aborting early if ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isIdempotent reports whether a method may be safely retried on 5xx.
func isIdempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodDelete:
		return true
	}
	return false
}
