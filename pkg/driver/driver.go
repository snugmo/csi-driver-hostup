// SPDX-License-Identifier: Apache-2.0
//
// Package driver implements the HostUp CSI driver services (Identity and
// Controller for the controller plugin; the Node service lands in Phase 4).
//
// The Driver type embeds the generated Unimplemented*Server structs so it
// stays forward-compatible with new CSI spec methods: only the RPCs this
// driver actually supports are overridden, everything else returns
// codes.Unimplemented.
package driver

import (
	"context"
	"log/slog"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/snugmo/csi-driver-hostup/pkg/driver/mounter"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

// fileSystem is the subset of mount operations the node service needs.
// *mounter.Mounter implements it; tests substitute a fake.
type fileSystem interface {
	FormatIfNeeded(ctx context.Context, device, fsType string) error
	EnsureMount(ctx context.Context, device, target, fsType string) error
	EnsureBindMount(ctx context.Context, source, target string, readonly bool) error
	Unmount(ctx context.Context, target string) error
}

// DriverName is the CSI driver (provisioner) name. It must match the name in
// the CSIDriver object and the StorageClass provisioner field. Reverse-DNS
// convention; this is the standing proposal (work-plan task 0.5).
const DriverName = "csi.hostup.se"

// Driver implements the CSI Identity and Controller services against the
// HostUp v2 API.
type Driver struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedControllerServer
	csi.UnimplementedNodeServer

	client     *api.Client
	cfg        Config
	log        *slog.Logger
	fs         fileSystem
	fileExists func(string) bool
}

// compile-time checks that Driver satisfies the CSI service interfaces.
var (
	_ csi.IdentityServer   = &Driver{}
	_ csi.ControllerServer = &Driver{}
	_ csi.NodeServer       = &Driver{}
)

// New builds a Driver. client must already be configured (base URL, retry);
// cfg carries node/VPS mapping and version; log receives operational logs.
func New(client *api.Client, cfg Config, log *slog.Logger) *Driver {
	if log == nil {
		log = slog.Default()
	}
	return &Driver{
		client:     client,
		cfg:        cfg,
		log:        log,
		fs:         mounter.New(),
		fileExists: pathExists,
	}
}

// pathExists reports whether path exists (symlinks count via Lstat).
func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
