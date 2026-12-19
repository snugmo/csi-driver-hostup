// SPDX-License-Identifier: Apache-2.0
package driver

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testDriver(t *testing.T, f *fakeHostUp, cfg Config) *Driver {
	t.Helper()
	if cfg.Version == "" {
		cfg.Version = "test"
	}
	return New(f.client, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func mountCap() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func createReq(name string, sizeGB int) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: int64(sizeGB) << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	}
}

func TestControllerGetCapabilities(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})

	resp, err := d.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[csi.ControllerServiceCapability_RPC_Type]bool{}
	for _, c := range resp.GetCapabilities() {
		got[c.GetRpc().GetType()] = true
	}
	for _, want := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
	} {
		if !got[want] {
			t.Errorf("capability %v not advertised", want)
		}
	}
	if got[csi.ControllerServiceCapability_RPC_EXPAND_VOLUME] {
		t.Error("EXPAND_VOLUME must not be advertised (deferred past v0.1)")
	}
}

func TestCreateVolume(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})

	resp, err := d.CreateVolume(context.Background(), createReq("pvc-abc", 10))
	if err != nil {
		t.Fatal(err)
	}
	vol := resp.GetVolume()
	hostupID, token, err := parseHandle(vol.GetVolumeId())
	if err != nil {
		t.Fatalf("volumeHandle %q: %v", vol.GetVolumeId(), err)
	}
	if token != deriveToken("pvc-abc") {
		t.Errorf("token = %q, want %q", token, deriveToken("pvc-abc"))
	}
	if vol.GetCapacityBytes() != int64(10)<<30 {
		t.Errorf("capacity = %d, want %d", vol.GetCapacityBytes(), int64(10)<<30)
	}
	if vc := vol.GetVolumeContext(); vc["sizeGb"] != "10" || vc["hostupVpsId"] != "vps_target" {
		t.Errorf("volumeContext = %v", vc)
	}
	// HostUp create is synchronous and returns the volume already attached
	// to the target VPS (OpenAPI spec, 2026-12-19).
	if len(f.order) != 1 {
		t.Fatalf("fake holds %d volumes, want 1", len(f.order))
	}
	stored := f.volumes[hostupID]
	if stored.Name != token || stored.SizeGB != 10 || stored.Status != api.VolumeStatusAttached {
		t.Errorf("stored volume = %+v", stored)
	}
	if derefString(stored.AttachedVPSID) != "vps_target" {
		t.Errorf("attachedVpsId = %q, want vps_target", derefString(stored.AttachedVPSID))
	}
}

func TestCreateVolumeUsesTopology(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{NodeVPS: map[string]string{"node9": "vps_nine"}})

	req := createReq("pvc-topo", 10)
	req.AccessibilityRequirements = &csi.TopologyRequirement{
		Preferred: []*csi.Topology{
			{Segments: map[string]string{topologyKeyHostname: "node9"}},
		},
	}
	resp, err := d.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	stored := f.volumes[mustHostupID(t, resp.GetVolume().GetVolumeId())]
	if derefString(stored.AttachedVPSID) != "vps_nine" {
		t.Errorf("attachedVpsId = %q, want vps_nine (from topology)", derefString(stored.AttachedVPSID))
	}
}

func TestCreateVolumeNoTarget(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{}) // no NodeVPS, no VPSID, no topology

	if _, err := d.CreateVolume(context.Background(), createReq("pvc-noTarget", 10)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument (no target VPS resolvable)", status.Code(err))
	}
}

func TestCreateVolumeIdempotent(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	ctx := context.Background()

	r1, err := d.CreateVolume(ctx, createReq("pvc-dup", 12))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := d.CreateVolume(ctx, createReq("pvc-dup", 12))
	if err != nil {
		t.Fatal(err)
	}
	if r1.GetVolume().GetVolumeId() != r2.GetVolume().GetVolumeId() {
		t.Errorf("handles differ: %q vs %q", r1.GetVolume().GetVolumeId(), r2.GetVolume().GetVolumeId())
	}
	if len(f.order) != 1 {
		t.Errorf("fake holds %d volumes, want 1 (idempotent)", len(f.order))
	}
}

func TestCreateVolumeSizeBounds(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	ctx := context.Background()

	if _, err := d.CreateVolume(ctx, createReq("pvc-small", 5)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("5 GiB: code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := d.CreateVolume(ctx, createReq("pvc-large", 1001)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("1001 GiB: code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := d.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-nocap"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no capacity: code = %v, want InvalidArgument", status.Code(err))
	}
	// Non-whole size rounds up to the next whole GiB.
	resp, err := d.CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name:          "pvc-round",
		CapacityRange: &csi.CapacityRange{RequiredBytes: (10 << 30) + (1 << 29)}, // 10.5 GiB
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetVolume().GetCapacityBytes() != int64(11)<<30 {
		t.Errorf("rounded capacity = %d, want %d", resp.GetVolume().GetCapacityBytes(), int64(11)<<30)
	}
}

func TestDeleteVolume(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	ctx := context.Background()

	created, err := d.CreateVolume(ctx, createReq("pvc-del", 10))
	if err != nil {
		t.Fatal(err)
	}
	handle := created.GetVolume().GetVolumeId()

	// Creates come back attached; the API refuses to delete attached
	// volumes (400 volume_attached), so delete must report Aborted first.
	if _, err := d.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: handle}); status.Code(err) != codes.Aborted {
		t.Errorf("delete of attached volume: code = %v, want Aborted", status.Code(err))
	}

	// After unpublish the volume is detached and deletable.
	if _, err := d.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: handle}); err != nil {
		t.Fatal(err)
	}
	if len(f.order) != 0 {
		t.Errorf("fake still holds %d volumes, want 0", len(f.order))
	}
}

func TestDeleteVolumeNotFoundIsSuccess(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})

	handle := makeHandle("vol_missing", deriveToken("pvc-gone"))
	if _, err := d.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: handle}); err != nil {
		t.Errorf("delete of missing volume should succeed, got %v", err)
	}
}

func TestDeleteVolumeIdentityMismatchIsFailSafe(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})

	// A reused ID now belongs to someone else (different name/token).
	f.putVolume(api.Volume{ID: "vol_reused", Name: "other-pvc-token", SizeGB: 20, Status: api.VolumeStatusAvailable})

	handle := makeHandle("vol_reused", deriveToken("pvc-mine"))
	if _, err := d.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: handle}); err != nil {
		t.Errorf("fail-safe delete should succeed, got %v", err)
	}
	if _, ok := f.volumes["vol_reused"]; !ok {
		t.Error("fail-safe delete must NOT remove the mismatched volume")
	}
}

func TestValidateVolumeCapabilities(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})
	ctx := context.Background()

	if _, err := d.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "vol_x",
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	}); err != nil {
		t.Errorf("RWO+mount should validate, got %v", err)
	}

	block := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
	if _, err := d.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: "vol_x", VolumeCapabilities: []*csi.VolumeCapability{block},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("block: code = %v, want InvalidArgument", status.Code(err))
	}

	rwx := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
	}
	if _, err := d.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: "vol_x", VolumeCapabilities: []*csi.VolumeCapability{rwx},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("RWX: code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestControllerPublishVolume(t *testing.T) {
	f := newFakeHostUp(t)
	f.putRootDisk("vps_target")
	d := testDriver(t, f, Config{NodeVPS: map[string]string{"node1": "vps_target"}})

	// An available (detached) volume, e.g. one reused after a previous
	// unpublish. Publish must attach it to the node's VPS.
	f.putVolume(api.Volume{ID: "vol_pub", Name: deriveToken("pvc-pub"), SizeGB: 10, Status: api.VolumeStatusAvailable})
	handle := makeHandle("vol_pub", deriveToken("pvc-pub"))

	pubResp, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1", VolumeCapability: mountCap(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if pubResp.GetPublishContext()["hostupVpsId"] != "vps_target" {
		t.Errorf("publishContext = %v, want hostupVpsId=vps_target", pubResp.GetPublishContext())
	}
	if pubResp.GetPublishContext()["hostupDiskSlot"] != "scsi1" {
		t.Errorf("publishContext = %v, want hostupDiskSlot=scsi1 (first free slot)", pubResp.GetPublishContext())
	}
	vol := f.volumes["vol_pub"]
	if vol.Status != api.VolumeStatusAttached {
		t.Errorf("status = %q, want attached", vol.Status)
	}
	if derefString(vol.AttachedVPSID) != "vps_target" {
		t.Errorf("attachedVpsId = %q, want vps_target", derefString(vol.AttachedVPSID))
	}
	if f.attachCalls != 1 {
		t.Errorf("attachCalls = %d, want 1", f.attachCalls)
	}
}

func TestControllerPublishSlotsExhausted(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	for n := 0; n <= api.DiskSlotMax; n++ {
		f.putDisk("vps_target", api.Disk{ID: fmt.Sprintf("vpsdisk_%d", n), Name: fmt.Sprintf("scsi%d", n), Type: "SCSI"})
	}
	f.putVolume(api.Volume{ID: "vol_full", Name: deriveToken("pvc-full"), SizeGB: 10, Status: api.VolumeStatusAvailable})

	handle := makeHandle("vol_full", deriveToken("pvc-full"))
	_, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition (all scsi1..scsi%d occupied)", status.Code(err), api.DiskSlotMax)
	}
	if f.attachCalls != 0 {
		t.Errorf("attachCalls = %d, want 0", f.attachCalls)
	}
}

func TestControllerPublishAlreadyAttachedIsIdempotent(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	vps := "vps_target"
	f.putVolume(api.Volume{
		ID: "vol_att", Name: deriveToken("pvc-att"), SizeGB: 10,
		Status: api.VolumeStatusAttached, AttachedVPSID: &vps,
	})

	handle := makeHandle("vol_att", deriveToken("pvc-att"))
	if _, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	}); err != nil {
		t.Errorf("publish to the already-attached VPS should succeed, got %v", err)
	}
	if f.attachCalls != 0 {
		t.Errorf("attachCalls = %d, want 0 (should be pre-checked)", f.attachCalls)
	}
}

func TestControllerPublishWrongVPS(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	other := "vps_other"
	f.putVolume(api.Volume{
		ID: "vol_elsewhere", Name: deriveToken("pvc-elsewhere"), SizeGB: 10,
		Status: api.VolumeStatusAttached, AttachedVPSID: &other,
	})

	handle := makeHandle("vol_elsewhere", deriveToken("pvc-elsewhere"))
	_, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", status.Code(err))
	}
}

func TestControllerPublishNoMapping(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{}) // no NodeVPS, no VPSID
	f.putVolume(api.Volume{ID: "vol_1", Name: deriveToken("pvc-1"), SizeGB: 10, Status: api.VolumeStatusAvailable})

	handle := makeHandle("vol_1", deriveToken("pvc-1"))
	_, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestControllerPublishIdentityMismatch(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	f.putVolume(api.Volume{ID: "vol_swapped", Name: "someone-else", SizeGB: 10, Status: api.VolumeStatusAvailable})

	handle := makeHandle("vol_swapped", deriveToken("pvc-mine"))
	_, err := d.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", status.Code(err))
	}
	if f.attachCalls != 0 {
		t.Errorf("attachCalls = %d, want 0 (must not attach a mismatched volume)", f.attachCalls)
	}
}

func TestControllerUnpublishVolume(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	vps := "vps_target"
	f.putVolume(api.Volume{
		ID: "vol_det", Name: deriveToken("pvc-det"), SizeGB: 10,
		Status: api.VolumeStatusAttached, AttachedVPSID: &vps,
	})

	handle := makeHandle("vol_det", deriveToken("pvc-det"))
	if _, err := d.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	}); err != nil {
		t.Fatal(err)
	}
	if f.volumes["vol_det"].Status != api.VolumeStatusAvailable {
		t.Errorf("status = %q, want available after detach", f.volumes["vol_det"].Status)
	}
}

func TestControllerUnpublishAlreadyAvailableIsIdempotent(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	f.putVolume(api.Volume{ID: "vol_free", Name: deriveToken("pvc-free"), SizeGB: 10, Status: api.VolumeStatusAvailable})

	handle := makeHandle("vol_free", deriveToken("pvc-free"))
	if _, err := d.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	}); err != nil {
		t.Errorf("unpublish of an available volume should succeed, got %v", err)
	}
}

func TestControllerUnpublishIdentityMismatchIsFailSafe(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{VPSID: "vps_target"})
	vps := "vps_target"
	f.putVolume(api.Volume{
		ID: "vol_notmine", Name: "another-owner", SizeGB: 10,
		Status: api.VolumeStatusAttached, AttachedVPSID: &vps,
	})

	handle := makeHandle("vol_notmine", deriveToken("pvc-mine"))
	if _, err := d.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node1",
	}); err != nil {
		t.Errorf("fail-safe unpublish should succeed, got %v", err)
	}
	// The mismatched volume must remain attached (we did not detach it).
	if f.volumes["vol_notmine"].Status != api.VolumeStatusAttached {
		t.Error("fail-safe unpublish must NOT detach a mismatched volume")
	}
}

// mustHostupID extracts the HostUp ID from a volumeHandle, failing the test.
func mustHostupID(t *testing.T, handle string) string {
	t.Helper()
	id, _, err := parseHandle(handle)
	if err != nil {
		t.Fatalf("parseHandle(%q): %v", handle, err)
	}
	return id
}
