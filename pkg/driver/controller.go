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
// volume name. The CSI volumeHandle carries the HostUp volume ID plus a
// PVC-derived identity token so ID reuse is detectable later.
func (d *Driver) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume name is required")
	}
	sizeGB, err := computeSizeGB(req.GetCapacityRange())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	token := deriveToken(req.GetName())

	// Idempotency: HostUp create is not documented as idempotent and there is
	// no confirmed duplicate-name guard, so match on the token before creating.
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
		return d.volumeResponse(existing[0], token, sizeGB), nil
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
			return d.volumeResponse(matches[0], token, sizeGB), nil
		}
		return nil, status.Errorf(codes.Aborted,
			"%d volumes named %q (%d match requested size %d GiB); cannot disambiguate", len(existing), req.GetName(), len(matches), sizeGB)
	}

	// Create (no target server; the volume comes up unattached).
	vol, err := d.client.CreateVolume(ctx, api.CreateVolumeRequest{Name: token, SizeGB: sizeGB})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create volume: %v", err)
	}
	if vol.ID == "" {
		return nil, status.Error(codes.Internal,
			"create volume returned no ID (response schema may have changed; staff schema pending)")
	}
	// HostUp advises not to trust the create response: poll until it settles.
	settled, err := d.client.WaitForVolumeStatus(ctx, vol.ID, api.VolumeStatusAvailable, d.cfg.waitOptions())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "volume %s did not settle after create: %v", vol.ID, err)
	}
	d.log.Info("CreateVolume: created", "volumeId", settled.ID, "sizeGb", sizeGB)
	return d.volumeResponse(*settled, token, sizeGB), nil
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
		if api.IsNotFound(err) {
			return &csi.DeleteVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "delete volume %s: %v", hostupID, err)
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

	// Idempotency: already attached to the target VPS.
	if vol.Status == api.VolumeStatusAttached {
		if vol.AttachedVPSID != nil && *vol.AttachedVPSID == vpsID {
			d.log.Info("ControllerPublishVolume: already attached", "volumeId", hostupID, "vpsId", vpsID)
			return &csi.ControllerPublishVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s is already attached to a different VPS (%s); HostUp volumes are single-node", hostupID, derefString(vol.AttachedVPSID))
	}

	diskName := d.pickFreeSlot(ctx, vpsID)
	if err := d.client.AttachVolume(ctx, api.AttachVolumeRequest{VolumeID: hostupID, VPSID: vpsID, DiskName: diskName}); err != nil {
		if !api.IsConflict(err) {
			return nil, status.Errorf(codes.Internal, "attach volume %s to %s: %v", hostupID, vpsID, err)
		}
		d.log.Info("ControllerPublishVolume: attach reported conflict, verifying state", "volumeId", hostupID)
	}

	settled, err := d.client.WaitForVolumeStatus(ctx, hostupID, api.VolumeStatusAttached, d.cfg.waitOptions())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "volume %s did not reach attached state: %v", hostupID, err)
	}
	if settled.AttachedVPSID == nil || *settled.AttachedVPSID != vpsID {
		return nil, status.Errorf(codes.Internal,
			"volume %s reports attached to %s, want %s", hostupID, derefString(settled.AttachedVPSID), vpsID)
	}
	d.log.Info("ControllerPublishVolume: attached", "volumeId", hostupID, "vpsId", vpsID, "diskName", diskName)
	// Carry the attach target so it is observable (the HostUp disks list has
	// no volume-ID field, so slot↔volume linkage otherwise has to be inferred).
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			"hostupVpsId":    vpsID,
			"hostupDiskName": diskName,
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

	if err := d.client.DetachVolume(ctx, hostupID); err != nil {
		if api.IsNotFound(err) || api.IsConflict(err) {
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "detach volume %s: %v", hostupID, err)
	}
	d.log.Info("ControllerUnpublishVolume: detached", "volumeId", hostupID)
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// volumeResponse builds the CreateVolume response for a HostUp volume.
func (d *Driver) volumeResponse(vol api.Volume, token string, sizeGB int) *csi.CreateVolumeResponse {
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId: makeHandle(vol.ID, token),
			// sizeGb counts binary GiB (verified 2026-12-18), so the byte
			// capacity is exact.
			CapacityBytes: int64(sizeGB) << 30,
			VolumeContext: map[string]string{
				"hostupVolumeName": token,
				"sizeGb":           strconv.Itoa(sizeGB),
			},
		},
	}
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

// pickFreeSlot chooses the first unused scsi{N} disk slot (N starts at 1;
// scsi0 is the root disk and is never used). It is best-effort: if the disk
// list cannot be read or no slot is free, it returns "" so the API picks a
// slot.
func (d *Driver) pickFreeSlot(ctx context.Context, vpsID string) string {
	disks, err := d.client.GetDisks(ctx, vpsID)
	if err != nil {
		d.log.Warn("pickFreeSlot: could not list disks, letting the API choose a slot",
			"vpsId", vpsID, "error", err)
		return ""
	}
	used := make(map[string]bool, len(disks))
	for _, disk := range disks {
		used[disk.Name] = true
	}
	for n := 1; n < 64; n++ {
		name := fmt.Sprintf("scsi%d", n)
		if !used[name] {
			return name
		}
	}
	d.log.Warn("pickFreeSlot: no free scsi slot found, letting the API choose", "vpsId", vpsID)
	return ""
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
