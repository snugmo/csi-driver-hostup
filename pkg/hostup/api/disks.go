// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"net/http"
	"net/url"
)

// DiskCapacity is a disk's capacity as reported by the API (in GiB).
type DiskCapacity struct {
	TotalGB      float64 `json:"totalGb"`
	UsedGB       float64 `json:"usedGb"`
	FreeGB       float64 `json:"freeGb"`
	UsagePercent float64 `json:"usagePercent"`
}

// Disk is a disk attached to a VPS. Observed 2026-12-18: the root disk is
// named scsi0 (bootOrder set), volume-backed disks follow as scsi1, scsi2
// ..., and CD-ROM drives appear as ide0 with guestDevice null.
//
// GuestDevice is the in-guest device path (e.g. /dev/sdb) and is the
// primary means of correlating an API disk with a guest device. The list
// carries NO volume ID: correlate volume-backed disks via the slot chosen
// at attach time, cross-checked by capacity.
type Disk struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Type        string       `json:"type"`
	Device      string       `json:"device"`
	GuestDevice *string      `json:"guestDevice"`
	IsCdrom     bool         `json:"isCdrom"`
	BootOrder   *int         `json:"bootOrder"`
	Capacity    DiskCapacity `json:"capacity"`
}

// GetDisks lists the disks of a VPS (GET /vps/{id}/disks).
func (c *Client) GetDisks(ctx context.Context, vpsID string) ([]Disk, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/vps/"+url.PathEscape(vpsID)+"/disks", nil)
	if err != nil {
		return nil, err
	}
	var disks []Disk
	if err := c.doJSON(req, &disks); err != nil {
		return nil, err
	}
	return disks, nil
}
