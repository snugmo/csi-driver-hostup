// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Volume statuses observed in the wild (2026-12-18). The full enum is not
// publicly documented (staff confirmation pending); do not assume these are
// the only values.
const (
	VolumeStatusAttached  = "attached"
	VolumeStatusAvailable = "available"
)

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
// NOTE: volume IDs can be REUSED after deletion (observed 2026-12-18).
// Never treat an ID alone as identity; verify name/size before mutating.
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

// CreateVolumeRequest describes a volume creation. Field names are pending
// staff schema confirmation; they mirror the observed volume object and the
// create dialog (optional name, size in GiB, optional target server).
type CreateVolumeRequest struct {
	Name   string  `json:"name,omitempty"`
	SizeGB int     `json:"sizeGb"` // 10-1000, whole GiB
	VPSID  *string `json:"vpsId,omitempty"`
}

// AttachVolumeRequest describes a volume attach. The exact request schema
// is not publicly documented (staff confirmation pending); the fields
// mirror the client area's behavior: target VPS plus disk slot. Omitting
// DiskName lets the API pick a free slot (behavior unconfirmed).
type AttachVolumeRequest struct {
	VolumeID string `json:"-"`
	VPSID    string `json:"vpsId"`
	DiskName string `json:"diskName,omitempty"` // e.g. "scsi1"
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
		path := "/volumes"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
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

// CreateVolume creates a volume. The response is assumed to be the volume
// object; if the API instead returns a job representation, this will fail
// to decode and must be revisited (staff schema pending).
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

// DeleteVolume deletes a volume. A volume attached to a VPS cannot be
// deleted (the API refuses with an explicit reason).
func (c *Client) DeleteVolume(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	return c.doJSON(req, nil)
}

// AttachVolume attaches a volume to a VPS. The response shape is
// undocumented, so only the error is returned; callers should verify via
// GetVolume / WaitForVolumeStatus and GetDisks.
func (c *Client) AttachVolume(ctx context.Context, req AttachVolumeRequest) error {
	if req.VolumeID == "" || strings.TrimSpace(req.VPSID) == "" {
		return errAttachIncomplete
	}
	httpReq, err := c.newRequest(ctx, http.MethodPost,
		"/volumes/"+url.PathEscape(req.VolumeID)+"/actions/attach", req)
	if err != nil {
		return err
	}
	return c.doJSON(httpReq, nil)
}

// DetachVolume detaches a volume from its VPS. Keeping the volume is the
// platform default (confirmed by HostUp 2026-12-18); the response shape is
// undocumented, so callers should verify via GetVolume.
//
// NEVER use the VPS disk-delete endpoint
// (DELETE /vps/{id}/disks/{diskName}) as a substitute — it is the
// destructive sibling of detach.
func (c *Client) DetachVolume(ctx context.Context, volumeID string) error {
	req, err := c.newRequest(ctx, http.MethodPost,
		"/volumes/"+url.PathEscape(volumeID)+"/actions/detach", struct{}{})
	if err != nil {
		return err
	}
	return c.doJSON(req, nil)
}

var errAttachIncomplete = errors.New("hostup api: attach request incomplete: VolumeID and VPSID are required")
