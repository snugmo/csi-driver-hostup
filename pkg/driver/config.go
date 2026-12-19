// SPDX-License-Identifier: Apache-2.0
//
// Driver configuration.
package driver

import (
	"time"

	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

// Config holds everything the CSI services need that is not part of an
// individual gRPC request. It is built once at startup from flags/environment
// and injected into the Driver.
type Config struct {
	// NodeName is the Kubernetes node name this plugin runs on. The node
	// plugin (Phase 4) uses it; the controller services ignore it.
	NodeName string

	// VPSID is an explicit HostUp VPS ID (vps_...). It is used as a fallback
	// when NodeVPS has no entry for a node — handy for single-node setups and
	// for tests. May be empty.
	VPSID string

	// NodeVPS maps Kubernetes node names to HostUp VPS IDs. There is no guest
	// metadata service, so the mapping is injected (design decision,
	// 2026-12-18). The controller uses it to resolve the attach target for
	// ControllerPublishVolume.
	NodeVPS map[string]string

	// Version is the driver version reported by Identity.GetPluginInfo.
	Version string

	// PollInterval and PollTimeout bound the volume-state polling used after
	// create/attach. Zero values fall back to the api package defaults.
	PollInterval time.Duration
	PollTimeout  time.Duration

	// NodeWaitTimeout bounds how long the node plugin waits for a hotplugged
	// volume device to appear (the documented remedy for intermittent hotplug
	// failure is a VPS restart, so this is sized generously). Zero falls back
	// to the default.
	NodeWaitTimeout time.Duration
}

// waitOptions returns the polling options for the api client, applying
// defaults for zero values.
func (c Config) waitOptions() api.WaitOptions {
	return api.WaitOptions{Interval: c.PollInterval, Timeout: c.PollTimeout}
}
