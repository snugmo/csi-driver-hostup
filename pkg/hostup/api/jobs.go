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

// Job models a long-running action result (GET /api/jobs/{id}). The schema
// is not publicly documented (staff confirmation pending); only id and
// status are modeled, and the terminal-status names below are provisional.
type Job struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Terminal job statuses (provisional; HostUp has not confirmed the enum).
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

// WaitForJob polls GET /jobs/{id} until the job reaches a terminal status.
// It returns the final job; failed jobs and timeouts produce errors.
func (c *Client) WaitForJob(ctx context.Context, jobID string, opts WaitOptions) (*Job, error) {
	opts = opts.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	for {
		req, err := c.newRequest(ctx, http.MethodGet, "/jobs/"+url.PathEscape(jobID), nil)
		if err != nil {
			return nil, err
		}
		var job Job
		if err := c.doJSON(req, &job); err != nil {
			return nil, err
		}
		status := strings.ToLower(job.Status)
		if jobSucceeded[status] {
			return &job, nil
		}
		if jobFailed[status] {
			return &job, fmt.Errorf("hostup api: job %s %s", jobID, job.Status)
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
