// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// jobBody renders the legacy jobs envelope (GET /api/jobs/{id} wraps the
// job in "data", per the OpenAPI spec).
func jobBody(status, extra string) string {
	completed, failed := "false", "false"
	if status == "completed" {
		completed = "true"
	}
	if status == "failed" {
		failed = "true"
	}
	return `{"success":true,"data":{"jobId":"job_1","status":"` + status +
		`","isCompleted":` + completed + `,"isFailed":` + failed + extra + "}}"
}

func TestWaitForJobSucceeded(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/jobs/job_1" {
			t.Errorf("path = %q", r.URL.Path)
		}
		status := "running"
		if calls.Add(1) >= 2 {
			status = "completed"
		}
		_, _ = w.Write([]byte(jobBody(status, "")))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	job, err := c.WaitForJob(context.Background(), "job_1", WaitOptions{Interval: time.Millisecond, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "completed" || !job.IsCompleted {
		t.Errorf("job = %+v", job)
	}
}

func TestWaitForJobFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(jobBody("failed", `,"error":"disk could not be created"`)))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.WaitForJob(context.Background(), "job_1", WaitOptions{Interval: time.Millisecond, Timeout: 2 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "disk could not be created") {
		t.Fatalf("err = %v, want job failure with the job error message", err)
	}
}

func TestWaitForJobTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(jobBody("running", "")))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	start := time.Now()
	_, err := c.WaitForJob(context.Background(), "job_1", WaitOptions{Interval: 5 * time.Millisecond, Timeout: 30 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not complete") {
		t.Fatalf("err = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("WaitForJob took %v, expected ~30ms", elapsed)
	}
}

func TestWaitForVolumeStatus(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := VolumeStatusAvailable
		if calls.Add(1) >= 2 {
			status = VolumeStatusAttached
		}
		_, _ = w.Write([]byte(`{"id":"vol_1","sizeGb":10,"status":"` + status + `"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	vol, err := c.WaitForVolumeStatus(context.Background(), "vol_1", VolumeStatusAttached,
		WaitOptions{Interval: time.Millisecond, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if vol.Status != VolumeStatusAttached {
		t.Errorf("status = %q", vol.Status)
	}

	// Timeout case: never reaches "error".
	_, err = c.WaitForVolumeStatus(context.Background(), "vol_1", "error",
		WaitOptions{Interval: 5 * time.Millisecond, Timeout: 30 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not reach") {
		t.Fatalf("err = %v, want timeout", err)
	}
}
