// SPDX-License-Identifier: Apache-2.0
//
// CSI Controller service: volume lifecycle (create/delete), capability
// validation, and attach/detach (publish/unpublish). Expansion
// (ControllerExpandVolume) is deferred past v0.1 and is intentionally not
// advertised; the embedded UnimplementedControllerServer returns
// codes.Unimplemented for it.
package driver

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HostUp volume size bounds (whole binary GiB), confirmed by support and
// empirical testing 2026-12-18.
const (
	minSizeGB = 10
	maxSizeGB = 1000
)

// topologyKeyHostname is the CSI topology key the Kubernetes CO uses for
// node names (the CSI spec defines no constant for it).
const topologyKeyHostname = "kubernetes.io/hostname"

// ControllerGetCapabilities advertises create/delete and publish/unpublish.
// Expansion is deliberately NOT advertised (deferred past v0.1).
func (d *Driver) ControllerGetCapabilities(_ context.Context, _ *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	rpc := func(t csi.ControllerServiceCapability_RPC_Type) *csi.ControllerServiceCapability {
		return &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{Type: t},
			},
		}
	}
	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: []*csi.ControllerServiceCapability{
			rpc(csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME),
			rpc(csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME),
		},
	}, nil
}

// CreateVolume provisions a HostUp volume, idempotently keyed on the CSI
// volume name. HostUp creation is synchronous and requires a target VPS
// (targetVpsId): the API returns 201 with the volume already attached. The
// target comes from the CSI topology (WaitForFirstConsumer provisioning
// passes the scheduled node) or falls back to the configured --vps-id.
// The CSI volumeHandle carries the HostUp volume ID plus a PVC-derived
// identity token so the 2026-12 ID-reuse incident stays detectable.
func (d *Driver) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume name is required")
	}
	sizeGB, err := computeSizeGB(req.GetCapacityRange())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	vpsID, err := d.createTargetVPS(req)
	if err != nil {
		return nil, err
	}
	token := deriveToken(req.GetName())

	// Idempotency: HostUp create is not idempotent and names CAN repeat
	// (support, 2026-12-19), so name matching is best-effort only. Volume
	// IDs are stable since the 2026-12-19 platform fixes, which makes a
	// single name+size match safe to reuse.
	existing, err := d.findVolumesByName(ctx, token)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list volumes for idempotency check: %v", err)
	}
	if len(existing) == 1 {
		if existing[0].SizeGB != sizeGB {
			return nil, status.Errorf(codes.AlreadyExists,
				"a volume named %q already exists at %d GiB, requested %d GiB", req.GetName(), existing[0].SizeGB, sizeGB)
		}
		d.log.Info("CreateVolume: reusing existing volume", "volumeId", existing[0].ID, "sizeGb", sizeGB)
		return d.volumeResponse(existing[0], token, sizeGB, vpsID), nil
	}
	if len(existing) > 1 {
		// Duplicate names: resolve by recorded size; never blindly delete.
		var matches []api.Volume
		for _, v := range existing {
			if v.SizeGB == sizeGB {
				matches = append(matches, v)
			}
		}
		if len(matches) == 1 {
			return d.volumeResponse(matches[0], token, sizeGB, vpsID), nil
		}
		return nil, status.Errorf(codes.Aborted,
			"%d volumes named %q (%d match requested size %d GiB); cannot disambiguate", len(existing), req.GetName(), len(matches), sizeGB)
	}

	// Create: synchronous; 201 returns the volume already attached to vpsID
	// (the API verifies the allocated disk before returning the ID).
	vol, err := d.client.CreateVolume(ctx, api.CreateVolumeRequest{
		Name:        token,
		SizeGB:      sizeGB,
		TargetVPSID: vpsID,
	})
	if err != nil {
		switch {
		case api.IsNotFound(err):
			return nil, status.Errorf(codes.InvalidArgument,
				"target VPS %s not found: %v", vpsID, err)
		case api.IsRateLimited(err):
			return nil, status.Errorf(codes.Unavailable, "create volume rate limited: %v", err)
		default:
			return nil, status.Errorf(codes.Internal, "create volume: %v", err)
		}
	}
	if vol.ID == "" {
		return nil, status.Error(codes.Internal, "create volume returned no ID")
	}
	d.log.Info("CreateVolume: created", "volumeId", vol.ID, "sizeGb", sizeGB, "vpsId", vpsID, "status", vol.Status)
	return d.volumeResponse(*vol, token, sizeGB, vpsID), nil
}

// DeleteVolume deletes a HostUp volume. It is idempotent (not-found succeeds)
// and fail-safe: a volume whose identity token no longer matches (reused ID)
// is never deleted.
func (d *Driver) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	hostupID, token, err := parseHandle(req.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := d.verifyIdentity(ctx, hostupID, token); err != nil {
		switch {
		case api.IsNotFound(err):
			d.log.Info("DeleteVolume: volume not found, treating as deleted", "volumeId", hostupID)
			return &csi.DeleteVolumeResponse{}, nil
		case errors.Is(err, errIdentityMismatch):
			d.log.Error("DeleteVolume: identity mismatch, refusing to delete (ID reuse?)",
				"volumeId", hostupID, "wantToken", token, "error", err)
			return &csi.DeleteVolumeResponse{}, nil
		default:
			return nil, status.Errorf(codes.Internal, "get volume %s: %v", hostupID, err)
		}
	}
	if err := d.client.DeleteVolume(ctx, hostupID); err != nil {
		switch {
		case api.IsNotFound(err):
			return &csi.DeleteVolumeResponse{}, nil
		case api.IsVolumeAttached(err):
			// The API refuses to delete attached volumes, and right after a
			// detach it can still see the volume as attached for up to 30s
			// (OpenAPI spec). Report Aborted so the provisioner retries.
			return nil, status.Errorf(codes.Aborted,
				"volume %s is still attached (or the detach has not propagated yet): %v", hostupID, err)
		default:
			return nil, status.Errorf(codes.Internal, "delete volume %s: %v", hostupID, err)
		}
	}
	d.log.Info("DeleteVolume: deleted", "volumeId", hostupID)
	return &csi.DeleteVolumeResponse{}, nil
}

// ValidateVolumeCapabilities verifies the requested capabilities are
// supported. v0.1 supports filesystem (mount) volumes with single-node
// (RWO) access only.
func (d *Driver) ValidateVolumeCapabilities(_ context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities are required")
	}
	for _, cap := range req.GetVolumeCapabilities() {
		if err := validateCapability(cap); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "unsupported volume capability: %v", err)
		}
	}
	return &csi.ValidateVolumeCapabilitiesResponse{}, nil
}

// ControllerPublishVolume attaches a volume to the VPS backing the named
// Kubernetes node. It reads the volume state first (verify-before-write),
// treats "already attached to the target" as success, and verifies the attach
// settled by polling volume status.
func (d *Driver) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	hostupID, token, err := parseHandle(req.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	vol, err := d.verifyIdentity(ctx, hostupID, token)
	if err != nil {
		switch {
		case api.IsNotFound(err):
			return nil, status.Errorf(codes.NotFound, "volume %s not found", hostupID)
		case errors.Is(err, errIdentityMismatch):
			return nil, status.Errorf(codes.FailedPrecondition,
				"volume %s identity mismatch (ID reuse?); refusing to attach: %v", hostupID, err)
		default:
			return nil, status.Errorf(codes.Internal, "get volume %s: %v", hostupID, err)
		}
	}

	vpsID, err := d.resolveVPS(req.GetNodeId())
	if err != nil {
		return nil, err // already a gRPC status error
	}

	// Idempotency: already attached to the target VPS. With
	// WaitForFirstConsumer + synchronous create this is the normal path.
	if vol.Status == api.VolumeStatusAttached {
		if vol.AttachedVPSID != nil && *vol.AttachedVPSID == vpsID {
			d.log.Info("ControllerPublishVolume: already attached", "volumeId", hostupID, "vpsId", vpsID)
			return &csi.ControllerPublishVolumeResponse{}, nil
		}
		// Attached elsewhere: HostUp attach would MOVE the volume, which is
		// only safe when the other node has unmounted it. v0.1 refuses;
		// moves are a manual/reconciler operation (support move flow,
		// 2026-12-19).
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s is attached to a different VPS (%s); HostUp volumes are single-node", hostupID, derefString(vol.AttachedVPSID))
	}

	// The API does NOT check that the requested slot is free, so pick one
	// that the disks list shows as unused. Only scsi1..scsi6 are valid.
	diskSlot, err := d.pickFreeSlot(ctx, vpsID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "pick free disk slot on %s: %v", vpsID, err)
	}
	if diskSlot == "" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"no free disk slot on VPS %s (HostUp allows %d data disks, scsi1..scsi%d)", vpsID, api.DiskSlotMax, api.DiskSlotMax)
	}
	op, err := d.client.AttachVolume(ctx, api.AttachVolumeRequest{VolumeID: hostupID, VPSID: vpsID, DiskSlot: diskSlot})
	if err != nil {
		switch {
		case api.IsAlreadyAttached(err):
			d.log.Info("ControllerPublishVolume: attach reported already-attached, verifying state", "volumeId", hostupID)
		case api.IsConflict(err):
			// 409 volume_operation_in_progress: a previous attach/move is
			// still running; let the attacher retry.
			return nil, status.Errorf(codes.Aborted, "attach volume %s to %s: %v", hostupID, vpsID, err)
		default:
			return nil, status.Errorf(codes.Internal, "attach volume %s to %s: %v", hostupID, vpsID, err)
		}
	} else if op.JobID != "" {
		if _, err := d.client.WaitForJob(ctx, op.JobID, d.cfg.waitOptions()); err != nil {
			return nil, status.Errorf(codes.Internal, "attach job %s for volume %s: %v", op.JobID, hostupID, err)
		}
	}

	// Verify the attach settled (the API data can be up to 30s stale).
	settled, err := d.client.WaitForVolumeStatus(ctx, hostupID, api.VolumeStatusAttached, d.cfg.waitOptions())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "volume %s did not reach attached state: %v", hostupID, err)
	}
	if settled.AttachedVPSID == nil || *settled.AttachedVPSID != vpsID {
		return nil, status.Errorf(codes.Internal,
			"volume %s reports attached to %s, want %s", hostupID, derefString(settled.AttachedVPSID), vpsID)
	}
	d.log.Info("ControllerPublishVolume: attached", "volumeId", hostupID, "vpsId", vpsID, "diskSlot", diskSlot)
	// Carry the attach target so it is observable (the HostUp disks list has
	// no volume-ID field, so slot↔volume linkage otherwise has to be inferred).
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			"hostupVpsId":    vpsID,
			"hostupDiskSlot": diskSlot,
		},
	}, nil
}

// ControllerUnpublishVolume detaches a volume, keeping it (HostUp detach does
// not delete). It is idempotent (not-found / already-detached succeed) and
// fail-safe: a volume whose identity token no longer matches is never detached.
func (d *Driver) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	hostupID, token, err := parseHandle(req.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	vol, err := d.verifyIdentity(ctx, hostupID, token)
	if err != nil {
		switch {
		case api.IsNotFound(err):
			d.log.Info("ControllerUnpublishVolume: volume not found, treating as unpublished", "volumeId", hostupID)
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		case errors.Is(err, errIdentityMismatch):
			d.log.Error("ControllerUnpublishVolume: identity mismatch, refusing to detach (ID reuse?)",
				"volumeId", hostupID, "wantToken", token, "error", err)
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		default:
			return nil, status.Errorf(codes.Internal, "get volume %s: %v", hostupID, err)
		}
	}

	if vol.Status == api.VolumeStatusAvailable {
		// Already detached: idempotent success.
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	op, err := d.client.DetachVolume(ctx, hostupID)
	if err != nil {
		switch {
		case api.IsNotFound(err), api.IsNotAttached(err):
			// Already detached (or vanished): idempotent success.
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		case api.IsConflict(err):
			return nil, status.Errorf(codes.Aborted, "detach volume %s: %v", hostupID, err)
		default:
			return nil, status.Errorf(codes.Internal, "detach volume %s: %v", hostupID, err)
		}
	}
	if op.JobID != "" {
		if _, err := d.client.WaitForJob(ctx, op.JobID, d.cfg.waitOptions()); err != nil {
			return nil, status.Errorf(codes.Internal, "detach job %s for volume %s: %v", op.JobID, hostupID, err)
		}
	}
	// Confirm the detach settled before reporting success: a subsequent
	// DeleteVolume fails while the API still sees the volume attached.
	if _, err := d.client.WaitForVolumeStatus(ctx, hostupID, api.VolumeStatusAvailable, d.cfg.waitOptions()); err != nil {
		return nil, status.Errorf(codes.Internal, "volume %s did not reach available state after detach: %v", hostupID, err)
	}
	d.log.Info("ControllerUnpublishVolume: detached", "volumeId", hostupID)
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// volumeResponse builds the CreateVolume response for a HostUp volume.
func (d *Driver) volumeResponse(vol api.Volume, token string, sizeGB int, vpsID string) *csi.CreateVolumeResponse {
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId: makeHandle(vol.ID, token),
			// sizeGb counts binary GiB (verified 2026-12-18), so the byte
			// capacity is exact.
			CapacityBytes: int64(sizeGB) << 30,
			VolumeContext: map[string]string{
				"hostupVolumeName": token,
				"sizeGb":           strconv.Itoa(sizeGB),
				"hostupVpsId":      vpsID,
			},
		},
	}
}

// createTargetVPS resolves the VPS a new volume is created on. HostUp
// creation requires targetVpsId, so the driver needs a target at create
// time. With WaitForFirstConsumer the CO passes the scheduled node in the
// request topology; otherwise the configured --vps-id is the fallback.
func (d *Driver) createTargetVPS(req *csi.CreateVolumeRequest) (string, error) {
	nodeName := ""
	if topo := req.GetAccessibilityRequirements(); topo != nil {
		for _, seg := range topo.GetPreferred() {
			if n := seg.GetSegments()[topologyKeyHostname]; n != "" {
				nodeName = n
				break
			}
		}
		if nodeName == "" {
			for _, seg := range topo.GetRequisite() {
				if n := seg.GetSegments()[topologyKeyHostname]; n != "" {
					nodeName = n
					break
				}
			}
		}
	}
	if nodeName != "" {
		if v, ok := d.cfg.NodeVPS[nodeName]; ok && v != "" {
			return v, nil
		}
	}
	return d.resolveVPS("")
}

// findVolumesByName lists all volumes and returns those whose name equals the
// identity token.
func (d *Driver) findVolumesByName(ctx context.Context, token string) ([]api.Volume, error) {
	vols, err := d.client.ListVolumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.Volume
	for _, v := range vols {
		if v.Name == token {
			out = append(out, v)
		}
	}
	return out, nil
}

// resolveVPS maps a Kubernetes node name to a HostUp VPS ID. The mapping is
// injected (no guest metadata service exists); an explicit VPSID is the
// fallback for single-node setups and tests.
func (d *Driver) resolveVPS(nodeName string) (string, error) {
	if nodeName != "" {
		if v, ok := d.cfg.NodeVPS[nodeName]; ok && v != "" {
			return v, nil
		}
	}
	if d.cfg.VPSID != "" {
		return d.cfg.VPSID, nil
	}
	return "", status.Errorf(codes.InvalidArgument,
		"no HostUp VPS ID configured for node %q (configure a node→VPS mapping or --vps-id)", nodeName)
}

// pickFreeSlot chooses the first unused disk slot scsi1..scsi6 (scsi0 is
// the VPS root disk and is never used). The API does not check slot
// availability, so this is the only guard against slot collisions; "" means
// every slot is taken.
func (d *Driver) pickFreeSlot(ctx context.Context, vpsID string) (string, error) {
	disks, err := d.client.GetDisks(ctx, vpsID)
	if err != nil {
		return "", fmt.Errorf("list disks: %w", err)
	}
	used := make(map[string]bool, len(disks))
	for _, disk := range disks {
		used[disk.Name] = true
	}
	for n := 1; n <= api.DiskSlotMax; n++ {
		name := fmt.Sprintf("scsi%d", n)
		if !used[name] {
			return name, nil
		}
	}
	return "", nil
}

// computeSizeGB converts a CSI CapacityRange to a whole-GiB volume size and
// validates it against the HostUp bounds.
func computeSizeGB(cr *csi.CapacityRange) (int, error) {
	if cr == nil {
		return 0, errors.New("capacity range is required")
	}
	bytes := cr.GetRequiredBytes()
	if bytes <= 0 {
		bytes = cr.GetLimitBytes()
	}
	if bytes <= 0 {
		return 0, errors.New("capacity required (requiredBytes or limitBytes must be > 0)")
	}
	gib := bytes / (1 << 30)
	if bytes%(1<<30) != 0 {
		gib++ // round up to a whole GiB
	}
	if gib < minSizeGB || gib > maxSizeGB {
		return 0, fmt.Errorf("requested size %d GiB is outside the supported range %d-%d GiB", gib, minSizeGB, maxSizeGB)
	}
	return int(gib), nil
}

// validateCapability checks a single requested volume capability against
// v0.1 support (filesystem/mount, single-node RWO).
func validateCapability(cap *csi.VolumeCapability) error {
	if cap.GetAccessMode().GetMode() != csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER {
		return fmt.Errorf("access mode %s not supported (only SINGLE_NODE_WRITER / RWO)", cap.GetAccessMode().GetMode())
	}
	if cap.GetBlock() != nil {
		return errors.New("block access type not supported (filesystem only in v0.1)")
	}
	if cap.GetMount() == nil {
		return errors.New("mount (filesystem) access type is required")
	}
	return nil
}

// derefString renders an optional string for log/error messages.
func derefString(s *string) string {
	if s == nil {
		return "<none>"
	}
	return *s
}
