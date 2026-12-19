// SPDX-License-Identifier: Apache-2.0
//
// CSI Node service: makes a HostUp volume available at a pod volume path on
// the node where it is attached.
//
// Device discovery relies on the observations of 2026-12-18: each volume
// arrives as its own virtio-scsi disk whose QEMU serial is "drive-" + the
// hypervisor slot name (scsi{N}), exposed as the stable udev symlink
// /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi{N}. The /dev/sdX
// letter must not be trusted (LUN assignments can shift), so the driver
// correlates the HostUp disks list (slot, cross-checked by size) with the
// by-id symlink and waits for it to appear (hotplug can be delayed; the
// documented remedy is a VPS restart).
//
// NodeExpandVolume is intentionally not implemented (expansion is deferred
// past v0.1); the embedded UnimplementedNodeServer returns
// codes.Unimplemented and NodeGetCapabilities does not advertise it.
package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// byIDDir is where udev places stable per-disk symlinks.
	byIDDir = "/dev/disk/by-id"
	// byIDPrefix is the udev symlink prefix for a QEMU virtio-scsi disk whose
	// serial is "drive-<slot>" (observed 2026-12-18).
	byIDPrefix = "scsi-0QEMU_QEMU_HARDDISK_drive-"
	// defaultFSType is used when the CO does not request one.
	defaultFSType = "ext4"
	// devicePollInterval is how often the device-presence check retries.
	devicePollInterval = time.Second
	// defaultNodeWaitTimeout bounds the hotplug wait when unconfigured.
	defaultNodeWaitTimeout = 5 * time.Minute
)

// NodeGetInfo reports this node's identity. The Kubernetes node name (injected
// via --node-name) is used as the CSI node ID and reported as
// kubernetes.io/hostname topology. The topology is what makes
// WaitForFirstConsumer work: kubelet propagates it to the CSINode object, and
// the scheduler/external-provisioner pass it back in CreateVolume, where it
// selects the target VPS (create requires targetVpsId).
func (d *Driver) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	if d.cfg.NodeName == "" {
		return nil, status.Error(codes.Internal, "node name is not configured (--node-name)")
	}
	return &csi.NodeGetInfoResponse{
		NodeId: d.cfg.NodeName,
		AccessibleTopology: &csi.Topology{
			Segments: map[string]string{topologyKeyHostname: d.cfg.NodeName},
		},
	}, nil
}

// nodeVPSID resolves this node's HostUp VPS: the node→VPS mapping wins
// (shared ConfigMap with the controller), --vps-id is the single-node
// fallback. "" means unconfigured.
func (d *Driver) nodeVPSID() string {
	if v, ok := d.cfg.NodeVPS[d.cfg.NodeName]; ok && v != "" {
		return v
	}
	return d.cfg.VPSID
}

// NodeGetCapabilities advertises stage/unstage. Expansion is deferred past
// v0.1 and is deliberately not advertised.
func (d *Driver) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
					},
				},
			},
		},
	}, nil
}

// NodeStageVolume resolves the volume's device, creates a filesystem if the
// device is bare, and mounts it at the staging target path.
func (d *Driver) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	stagingPath := req.GetStagingTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "staging target path is required")
	}
	fsType := req.GetVolumeCapability().GetMount().GetFsType()
	if fsType == "" {
		fsType = defaultFSType
	}
	sizeGB, err := contextSizeGB(req.GetVolumeContext())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}

	device, err := d.resolveDevice(ctx, sizeGB)
	if err != nil {
		return nil, err // already a gRPC status error
	}

	if err := d.fs.FormatIfNeeded(ctx, device, fsType); err != nil {
		return nil, status.Errorf(codes.Internal, "format %s (%s): %v", device, fsType, err)
	}
	if err := d.fs.EnsureMount(ctx, device, stagingPath, fsType); err != nil {
		return nil, status.Errorf(codes.Internal, "mount %s at %s: %v", device, stagingPath, err)
	}
	d.log.Info("NodeStageVolume: staged", "device", device, "target", stagingPath, "fsType", fsType)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodePublishVolume bind-mounts the staged volume at the pod's target path.
func (d *Driver) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target path is required")
	}
	staging := req.GetStagingTargetPath()
	if staging == "" {
		return nil, status.Error(codes.InvalidArgument, "staging target path is required")
	}
	if req.GetVolumeCapability().GetBlock() != nil {
		return nil, status.Error(codes.Unimplemented, "block volumes are not supported (filesystem only in v0.1)")
	}
	if err := d.fs.EnsureBindMount(ctx, staging, target, req.GetReadonly()); err != nil {
		return nil, status.Errorf(codes.Internal, "bind mount %s -> %s: %v", staging, target, err)
	}
	d.log.Info("NodePublishVolume: published", "staging", staging, "target", target, "readonly", req.GetReadonly())
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts the pod's target path (idempotent).
func (d *Driver) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target path is required")
	}
	if err := d.fs.Unmount(ctx, target); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", target, err)
	}
	d.log.Info("NodeUnpublishVolume: unpublished", "target", target)
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeUnstageVolume unmounts the staging path (idempotent). The CO guarantees
// unpublish happens first, so no pod bind-mount should still reference it.
func (d *Driver) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	staging := req.GetStagingTargetPath()
	if staging == "" {
		return nil, status.Error(codes.InvalidArgument, "staging target path is required")
	}
	if err := d.fs.Unmount(ctx, staging); err != nil {
		return nil, status.Errorf(codes.Internal, "unmount %s: %v", staging, err)
	}
	d.log.Info("NodeUnstageVolume: unstaged", "target", staging)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// resolveDevice finds the guest device for the volume of the given size on
// this node's VPS. It correlates the HostUp disks list (slot name, cross-
// checked by size, root disk and CD-ROMs excluded) with the stable by-id
// symlink, then waits for that symlink to appear.
func (d *Driver) resolveDevice(ctx context.Context, sizeGB int) (string, error) {
	vpsID := d.nodeVPSID()
	if vpsID == "" {
		return "", status.Error(codes.FailedPrecondition,
			"node plugin is not configured with its HostUp VPS ID (--vps-id or a --node-vps entry for this node)")
	}
	disks, err := d.client.GetDisks(ctx, vpsID)
	if err != nil {
		return "", status.Errorf(codes.Internal, "list disks of %s: %v", vpsID, err)
	}

	var candidates []string
	for _, disk := range disks {
		// The root disk (bootOrder set) and CD-ROMs are never volume slots.
		if disk.IsCdrom || disk.BootOrder != nil {
			continue
		}
		if float64(sizeGB) != disk.Capacity.TotalGB {
			continue
		}
		candidates = append(candidates, disk.Name)
	}
	switch len(candidates) {
	case 0:
		return "", status.Errorf(codes.NotFound,
			"no disk of size %d GiB attached to %s; is the volume attached to this node?", sizeGB, vpsID)
	case 1:
		// exactly one candidate; fall through
	default:
		return "", status.Errorf(codes.FailedPrecondition,
			"%d disks of size %d GiB attached to %s; equal-size volumes are indistinguishable (HostUp disks carry no volume ID)",
			len(candidates), sizeGB, vpsID)
	}
	return d.waitForDevice(ctx, candidates[0])
}

// devicePathForDisk returns the stable udev by-id path for a disk slot name
// (e.g. "scsi1" -> /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1).
func (d *Driver) devicePathForDisk(diskName string) string {
	return filepath.Join(byIDDir, byIDPrefix+diskName)
}

// waitForDevice polls until the device's by-id symlink exists, returning the
// path. Hotplug can be delayed (the documented remedy is a VPS restart), so
// this waits with a generous timeout rather than failing fast.
func (d *Driver) waitForDevice(ctx context.Context, diskName string) (string, error) {
	path := d.devicePathForDisk(diskName)
	timeout := d.cfg.NodeWaitTimeout
	if timeout <= 0 {
		timeout = defaultNodeWaitTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		if d.fileExists(path) {
			return path, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", status.Errorf(codes.DeadlineExceeded,
				"device %s (disk %s) did not appear within %s; hotplug can be delayed — the documented remedy is a VPS restart",
				path, diskName, timeout)
		}
		poll := devicePollInterval
		if poll > remaining {
			poll = remaining
		}
		select {
		case <-ctx.Done():
			return "", status.Errorf(codes.Canceled, "waiting for device %s: %v", path, ctx.Err())
		case <-time.After(poll):
		}
	}
}

// contextSizeGB reads the requested size (whole GiB) from the CSI volume
// context set by CreateVolume.
func contextSizeGB(vc map[string]string) (int, error) {
	raw, ok := vc["sizeGb"]
	if !ok || raw == "" {
		return 0, fmt.Errorf("volume context is missing sizeGb (set by CreateVolume)")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("volume context sizeGb %q is invalid", raw)
	}
	return n, nil
}
