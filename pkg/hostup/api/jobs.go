// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Job models a long-running action result. Per the OpenAPI spec the jobs
// endpoint (GET /api/jobs/{jobId}, legacy, outside /api/v2) wraps the job
// in a data envelope; errors from it are plain JSON {code, message}, not
// Problem Details.
type Job struct {
	JobID        string  `json:"jobId"`
	Status       string  `json:"status"` // waiting | running | completed | failed
	IsCompleted  bool    `json:"isCompleted"`
	IsFailed     bool    `json:"isFailed"`
	ProgressText string  `json:"progressText"`
	Error        *string `json:"error"` // set when the job failed
}

// jobResponse is the data envelope of GET /api/jobs/{jobId}.
type jobResponse struct {
	Success bool `json:"success"`
	Data    Job  `json:"data"`
}

// Terminal job statuses per the spec enum, plus defensive extras.
var (
	jobSucceeded = map[string]bool{"completed": true, "succeeded": true, "success": true}
	jobFailed    = map[string]bool{"failed": true, "error": true}
)

const (
	defaultPollInterval = 2 * time.Second
	defaultPollTimeout  = 5 * time.Minute
)

// WaitOptions configures the polling helpers.
type WaitOptions struct {
	Interval time.Duration // default 2s
	Timeout  time.Duration // default 5m
}

func (o WaitOptions) withDefaults() WaitOptions {
	if o.Interval <= 0 {
		o.Interval = defaultPollInterval
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultPollTimeout
	}
	return o
}

// WaitForJob polls the legacy jobs endpoint (GET /api/jobs/{id}, outside
// the /api/v2 base path, so it is addressed via the client root URL) until
// the job reaches a terminal status. It returns the final job; failed jobs
// and timeouts produce errors.
func (c *Client) WaitForJob(ctx context.Context, jobID string, opts WaitOptions) (*Job, error) {
	opts = opts.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	for {
		target := c.rootURL() + "/api/jobs/" + url.PathEscape(jobID)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		var env jobResponse
		if err := c.doJSON(req, &env); err != nil {
			return nil, err
		}
		job := env.Data
		status := strings.ToLower(job.Status)
		if job.IsCompleted || jobSucceeded[status] {
			return &job, nil
		}
		if job.IsFailed || jobFailed[status] {
			msg := "Job failed."
			if job.Error != nil && *job.Error != "" {
				msg = *job.Error
			}
			return nil, fmt.Errorf("hostup api: job %s %s: %s", jobID, job.Status, msg)
		}
		if err := sleepCtx(ctx, opts.Interval); err != nil {
			return nil, fmt.Errorf("hostup api: job %s did not complete within %s (last status %q): %w",
				jobID, opts.Timeout, job.Status, err)
		}
	}
}

// WaitForVolumeStatus polls GetVolume until the volume's status equals want
// (case-insensitive) or the timeout expires. HostUp advises polling the
// volume rather than trusting action responses (support guidance,
// 2026-12-18).
func (c *Client) WaitForVolumeStatus(ctx context.Context, volumeID, want string, opts WaitOptions) (*Volume, error) {
	opts = opts.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	for {
		vol, err := c.GetVolume(ctx, volumeID)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(vol.Status, want) {
			return vol, nil
		}
		if err := sleepCtx(ctx, opts.Interval); err != nil {
			return nil, fmt.Errorf("hostup api: volume %s did not reach status %q within %s (last status %q): %w",
				volumeID, want, opts.Timeout, vol.Status, err)
		}
	}
}
