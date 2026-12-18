// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, srv *httptest.Server, opts ...Option) *Client {
	t.Helper()
	base := []Option{WithBaseURL(srv.URL), WithRetry(3, time.Millisecond)}
	return New("test-key", append(base, opts...)...)
}

func TestSendsAuthAndAcceptHeaders(t *testing.T) {
	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, err := c.newRequest(context.Background(), http.MethodGet, "/volumes/vol_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.doJSON(req, nil); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept = %q", gotAccept)
	}
}

func TestRetries5xxForGET(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/volumes/vol_1", nil)
	if err := c.doJSON(req, nil); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 3 {
		t.Errorf("attempts = %d, want 3", attempts.Load())
	}
}

func TestNoRetry5xxForPOST(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := c.newRequest(context.Background(), http.MethodPost, "/volumes", map[string]any{"sizeGb": 10})
	err := c.doJSON(req, nil)
	if err == nil {
		t.Fatal("want error")
	}
	if attempts.Load() != 1 {
		t.Errorf("attempts = %d, want 1 (POST must not be retried on 5xx)", attempts.Load())
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 500 {
		t.Errorf("err = %v, want APIError 500", err)
	}
}

func TestRetries429HonouringRetryAfter(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/volumes/vol_1", nil)
	if err := c.doJSON(req, nil); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Errorf("attempts = %d, want 2", attempts.Load())
	}
}

func TestRateLimitedAfterRetries(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/volumes/vol_1", nil)
	err := c.doJSON(req, nil)
	if !IsRateLimited(err) {
		t.Fatalf("err = %v, want rate-limited", err)
	}
	if attempts.Load() != 3 {
		t.Errorf("attempts = %d, want 3", attempts.Load())
	}
}

func TestPOSTBodyRebuiltOnRetry(t *testing.T) {
	var attempts atomic.Int32
	bodies := make([]string, 0, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	payload := map[string]any{"sizeGb": 10, "name": "pvc-abc"}
	req, _ := c.newRequest(context.Background(), http.MethodPost, "/volumes", payload)
	if err := c.doJSON(req, nil); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(payload)
	for i, b := range bodies {
		if b != string(want) {
			t.Errorf("attempt %d body = %s, want %s", i+1, b, want)
		}
	}
}

func TestContextCancelDuringBackoff(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithRetry(10, 50*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	req, _ := c.newRequest(ctx, http.MethodGet, "/volumes/vol_1", nil)
	err := c.doJSON(req, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if attempts.Load() >= 10 {
		t.Errorf("attempts = %d, want fewer than 10 (cancel should cut retries short)", attempts.Load())
	}
}
