// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Volume statuses, per the OpenAPI spec (docs/openapi.json, 2026-12-19):
// attached (on the VPS in attachedVpsId), available (detached, data kept),
// creating/deleting (an operation is running), error (unexpected state).
const (
	VolumeStatusAttached  = "attached"
	VolumeStatusAvailable = "available"
	VolumeStatusCreating  = "creating"
	VolumeStatusDeleting  = "deleting"
	VolumeStatusError     = "error"
)

// DiskSlotMax is the highest attachable SCSI slot. The API accepts
// scsi1..scsi6 only (scsi0 is the VPS root disk); scsi1 is the default.
const DiskSlotMax = 6

// ActionGate is a per-resource permission check with an optional reason.
type ActionGate struct {
	Allowed bool    `json:"allowed"`
	Reason  *string `json:"reason"`
}

// VolumeActions are the action gates on a volume.
type VolumeActions struct {
	CanAttach ActionGate `json:"canAttach"`
	CanDetach ActionGate `json:"canDetach"`
	CanDelete ActionGate `json:"canDelete"`
}

// Volume is a HostUp block storage volume.
//
// Volume IDs were reused across deletion until 2026-12-19 (two platform
// bugs, since fixed: IDs derived from the disk slot, and new disks
// inheriting old volume IDs). HostUp states IDs are now stable through
// detach, reattach and verified moves. The driver still verifies identity
// before mutating as defense in depth.
type Volume struct {
	ID            string        `json:"id"`
	DisplayID     string        `json:"displayId"`
	Name          string        `json:"name"`
	SizeGB        int           `json:"sizeGb"` // binary GiB (verified 2026-12-18)
	Status        string        `json:"status"`
	AttachedVPSID *string       `json:"attachedVpsId"`
	Actions       VolumeActions `json:"actions"`
	// CreatedAt is unreliable (observed both null and populated; HostUp
	// could not confirm semantics). Do not use for ordering or retention.
	CreatedAt *string `json:"createdAt"`
}

// volumePage is the cursor-paginated list envelope (same shape as the DNS
// record lists: data/hasMore/nextCursor).
type volumePage struct {
	Data       []Volume `json:"data"`
	HasMore    bool     `json:"hasMore"`
	NextCursor *string  `json:"nextCursor"`
}

// CreateVolumeRequest describes a volume creation. Per the OpenAPI spec,
// both SizeGB (10-1000, whole GiB) and TargetVPSID are required; Name is
// optional (1-255 chars, generated when omitted). Creation is synchronous:
// the API returns 201 with the volume already attached to TargetVPSID.
// Names can repeat, so do not rely on name matching alone for retries.
type CreateVolumeRequest struct {
	Name        string `json:"name,omitempty"`
	SizeGB      int    `json:"sizeGb"`
	TargetVPSID string `json:"targetVpsId"`
}

// AttachVolumeRequest describes a volume attach (POST
// /volumes/{id}/actions/attach). DiskSlot must be "scsi1".."scsi6"; omitting
// it lets the API default to scsi1. The API does not check that the slot is
// free, so callers must pick an unused slot. Attaching a volume that is
// attached to another VPS moves it (data kept).
type AttachVolumeRequest struct {
	VolumeID string `json:"-"`
	VPSID    string `json:"vpsId"`
	DiskSlot string `json:"diskSlot,omitempty"` // e.g. "scsi1"
}

// Operation is the queued-job envelope returned (202) by attach and detach.
type Operation struct {
	Status  string `json:"status"` // queued | pending | in_progress
	JobID   string `json:"jobId"`
	PollURL string `json:"pollUrl"` // e.g. /api/jobs/job_…
}

// GetVolume returns a single volume. Note the ID-reuse caveat on Volume.
func (c *Client) GetVolume(ctx context.Context, id string) (*Volume, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/volumes/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	var vol Volume
	if err := c.doJSON(req, &vol); err != nil {
		return nil, err
	}
	return &vol, nil
}

// ListVolumes returns all volumes, following cursor pagination.
func (c *Client) ListVolumes(ctx context.Context) ([]Volume, error) {
	var out []Volume
	cursor := ""
	for {
		// limit=100 (the documented maximum page size) keeps the request
		// count down against the 300-requests-per-5-minutes rate limit.
		path := "/volumes?limit=100"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		req, err := c.newRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		var page volumePage
		if err := c.doJSON(req, &page); err != nil {
			return nil, err
		}
		// Defensive: if the server echoes back the cursor we just sent, the
		// page is looping; drop it rather than collecting duplicates forever.
		if cursor != "" && page.NextCursor != nil && *page.NextCursor == cursor {
			break
		}
		out = append(out, page.Data...)
		if !page.HasMore || page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	return out, nil
}

// CreateVolume creates a volume attached to req.TargetVPSID. The call is
// synchronous: 201 carries the volume object with status "attached" (the
// API verifies the allocated disk before returning the ID).
func (c *Client) CreateVolume(ctx context.Context, req CreateVolumeRequest) (*Volume, error) {
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/volumes", req)
	if err != nil {
		return nil, err
	}
	var vol Volume
	if err := c.doJSON(httpReq, &vol); err != nil {
		return nil, err
	}
	return &vol, nil
}

// DeleteVolume deletes a detached volume (204). An attached volume is
// refused with 400 volume_attached; right after a detach the API can still
// see the volume as attached for up to 30 seconds.
func (c *Client) DeleteVolume(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	return c.doJSON(req, nil)
}

// AttachVolume attaches a volume to a VPS (or moves it from another VPS).
// The call is asynchronous: 202 carries a queued Operation; wait for its
// job and verify via GetVolume. Attaching a volume already on the target
// VPS fails with 400 volume_already_attached; a concurrent attach/move
// fails with 409 volume_operation_in_progress.
func (c *Client) AttachVolume(ctx context.Context, req AttachVolumeRequest) (*Operation, error) {
	if req.VolumeID == "" || strings.TrimSpace(req.VPSID) == "" {
		return nil, errAttachIncomplete
	}
	if req.DiskSlot != "" && !ValidDiskSlot(req.DiskSlot) {
		return nil, fmt.Errorf("hostup api: invalid disk slot %q (want scsi1..scsi%d)", req.DiskSlot, DiskSlotMax)
	}
	httpReq, err := c.newRequest(ctx, http.MethodPost,
		"/volumes/"+url.PathEscape(req.VolumeID)+"/actions/attach", req)
	if err != nil {
		return nil, err
	}
	var env operationEnvelope
	if err := c.doJSON(httpReq, &env); err != nil {
		return nil, err
	}
	return &env.Operation, nil
}

// DetachVolume detaches a volume from its VPS, keeping it (status becomes
// "available"). The call is asynchronous: 202 carries a queued Operation;
// wait for its job and verify status "available" with attachedVpsId null.
//
// NEVER use the VPS disk-delete endpoint
// (DELETE /vps/{id}/disks/{diskName}) as a substitute — it is the
// destructive sibling of detach.
func (c *Client) DetachVolume(ctx context.Context, volumeID string) (*Operation, error) {
	req, err := c.newRequest(ctx, http.MethodPost,
		"/volumes/"+url.PathEscape(volumeID)+"/actions/detach", nil)
	if err != nil {
		return nil, err
	}
	var env operationEnvelope
	if err := c.doJSON(req, &env); err != nil {
		return nil, err
	}
	return &env.Operation, nil
}

type operationEnvelope struct {
	Operation Operation `json:"operation"`
}

// ValidDiskSlot reports whether slot is a legal attach slot (scsi1..scsi6).
func ValidDiskSlot(slot string) bool {
	if len(slot) < 5 || !strings.HasPrefix(slot, "scsi") {
		return false
	}
	n, err := strconv.Atoi(slot[4:])
	if err != nil {
		return false
	}
	return n >= 1 && n <= DiskSlotMax
}

var errAttachIncomplete = errors.New("hostup api: attach request incomplete: VolumeID and VPSID are required")
