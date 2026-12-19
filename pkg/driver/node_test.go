// SPDX-License-Identifier: Apache-2.0
package driver

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeFileSystem records the operations the node service requests.
type fakeFileSystem struct {
	formatCalls  []string
	mountCalls   []string
	bindCalls    []string
	unmountCalls []string

	formatErr, mountErr, bindErr, unmountErr error
}

func (f *fakeFileSystem) FormatIfNeeded(_ context.Context, device, fsType string) error {
	f.formatCalls = append(f.formatCalls, device+" "+fsType)
	return f.formatErr
}
func (f *fakeFileSystem) EnsureMount(_ context.Context, device, target, fsType string) error {
	f.mountCalls = append(f.mountCalls, device+" "+target+" "+fsType)
	return f.mountErr
}
func (f *fakeFileSystem) EnsureBindMount(_ context.Context, source, target string, readonly bool) error {
	f.bindCalls = append(f.bindCalls, source+" "+target+" "+boolStr(readonly))
	return f.bindErr
}
func (f *fakeFileSystem) Unmount(_ context.Context, target string) error {
	f.unmountCalls = append(f.unmountCalls, target)
	return f.unmountErr
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// nodeDriver builds a Driver with a fake filesystem and a device that always
// "exists".
func nodeDriver(t *testing.T, f *fakeHostUp, cfg Config) (*Driver, *fakeFileSystem) {
	t.Helper()
	d := testDriver(t, f, cfg)
	fs := &fakeFileSystem{}
	d.fs = fs
	d.fileExists = func(string) bool { return true }
	return d, fs
}

func stageReq(sizeGB int, staging string) *csi.NodeStageVolumeRequest {
	return &csi.NodeStageVolumeRequest{
		StagingTargetPath: staging,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
		VolumeContext: map[string]string{"sizeGb": strconv.Itoa(sizeGB)},
	}
}

func TestNodeStageVolume(t *testing.T) {
	f := newFakeHostUp(t)
	f.putRootDisk("vps_node") // scsi0 root, must be ignored
	f.putDisk("vps_node", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 10}})

	d, fs := nodeDriver(t, f, Config{VPSID: "vps_node"})
	resp, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging"))
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("nil response")
	}
	wantDevice := d.devicePathForDisk("scsi1")
	if len(fs.formatCalls) != 1 || fs.formatCalls[0] != wantDevice+" ext4" {
		t.Errorf("formatCalls = %v, want [%s ext4]", fs.formatCalls, wantDevice)
	}
	if len(fs.mountCalls) != 1 || fs.mountCalls[0] != wantDevice+" /staging ext4" {
		t.Errorf("mountCalls = %v", fs.mountCalls)
	}
}

func TestNodeStageVolumeRootDiskExcludedEvenIfSizeMatches(t *testing.T) {
	f := newFakeHostUp(t)
	// Root disk (bootOrder set) happens to be the same size; it must be skipped.
	boot := 1
	f.putDisk("vps_node", api.Disk{Name: "scsi0", BootOrder: &boot, Capacity: api.DiskCapacity{TotalGB: 10}})
	f.putDisk("vps_node", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 10}})

	d, fs := nodeDriver(t, f, Config{VPSID: "vps_node"})
	if _, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging")); err != nil {
		t.Fatal(err)
	}
	// Must resolve to scsi1, not the root scsi0.
	if len(fs.formatCalls) != 1 || fs.formatCalls[0] != d.devicePathForDisk("scsi1")+" ext4" {
		t.Errorf("formatCalls = %v, want scsi1 device", fs.formatCalls)
	}
}

func TestNodeStageVolumeMissingSizeGB(t *testing.T) {
	f := newFakeHostUp(t)
	d, _ := nodeDriver(t, f, Config{VPSID: "vps_node"})
	req := stageReq(10, "/staging")
	req.VolumeContext = map[string]string{}
	_, err := d.NodeStageVolume(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestNodeStageVolumeNoVPSID(t *testing.T) {
	f := newFakeHostUp(t)
	d, _ := nodeDriver(t, f, Config{}) // no VPSID
	_, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", status.Code(err))
	}
}

func TestNodeStageVolumeNoMatchingDisk(t *testing.T) {
	f := newFakeHostUp(t)
	f.putRootDisk("vps_node")
	f.putDisk("vps_node", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 20}}) // wrong size
	d, _ := nodeDriver(t, f, Config{VPSID: "vps_node"})
	_, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging"))
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %v, want NotFound", status.Code(err))
	}
}

func TestNodeStageVolumeAmbiguousDisks(t *testing.T) {
	f := newFakeHostUp(t)
	f.putDisk("vps_node", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 10}})
	f.putDisk("vps_node", api.Disk{Name: "scsi2", Capacity: api.DiskCapacity{TotalGB: 10}})
	d, _ := nodeDriver(t, f, Config{VPSID: "vps_node"})
	_, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", status.Code(err))
	}
}

func TestNodeStageVolumeDeviceNeverAppears(t *testing.T) {
	f := newFakeHostUp(t)
	f.putDisk("vps_node", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 10}})
	d, _ := nodeDriver(t, f, Config{VPSID: "vps_node", NodeWaitTimeout: 50 * time.Millisecond})
	d.fileExists = func(string) bool { return false }
	start := time.Now()
	_, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging"))
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("code = %v, want DeadlineExceeded", status.Code(err))
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Errorf("returned too quickly (%s), expected to wait for the timeout", time.Since(start))
	}
}

func TestNodePublishVolume(t *testing.T) {
	f := newFakeHostUp(t)
	d, fs := nodeDriver(t, f, Config{})

	resp, err := d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		StagingTargetPath: "/staging",
		TargetPath:        "/pods/pod1/volumes",
		Readonly:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("nil response")
	}
	if len(fs.bindCalls) != 1 || fs.bindCalls[0] != "/staging /pods/pod1/volumes true" {
		t.Errorf("bindCalls = %v", fs.bindCalls)
	}

	// Missing target path.
	_, err = d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{StagingTargetPath: "/staging"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing target: code = %v, want InvalidArgument", status.Code(err))
	}

	// Block volume unsupported.
	block := &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}
	_, err = d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		StagingTargetPath: "/staging", TargetPath: "/t", VolumeCapability: block,
	})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("block: code = %v, want Unimplemented", status.Code(err))
	}
}

func TestNodeUnpublishAndUnstage(t *testing.T) {
	f := newFakeHostUp(t)
	d, fs := nodeDriver(t, f, Config{})

	if _, err := d.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{TargetPath: "/pod"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{StagingTargetPath: "/staging"}); err != nil {
		t.Fatal(err)
	}
	if len(fs.unmountCalls) != 2 || fs.unmountCalls[0] != "/pod" || fs.unmountCalls[1] != "/staging" {
		t.Errorf("unmountCalls = %v", fs.unmountCalls)
	}

	// Missing target path.
	if _, err := d.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing target: want InvalidArgument")
	}
}

func TestNodeGetInfo(t *testing.T) {
	f := newFakeHostUp(t)
	d, _ := nodeDriver(t, f, Config{NodeName: "node-7"})
	resp, err := d.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetNodeId() != "node-7" {
		t.Errorf("nodeId = %q, want node-7", resp.GetNodeId())
	}
	// WaitForFirstConsumer depends on this topology reaching the CSINode.
	if got := resp.GetAccessibleTopology().GetSegments()[topologyKeyHostname]; got != "node-7" {
		t.Errorf("accessibleTopology[%s] = %q, want node-7", topologyKeyHostname, got)
	}

	d2, _ := nodeDriver(t, f, Config{}) // no node name
	if _, err := d2.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{}); status.Code(err) != codes.Internal {
		t.Errorf("missing node name: code = %v, want Internal", status.Code(err))
	}
}

func TestNodeStageVolumeUsesNodeVPSMapping(t *testing.T) {
	f := newFakeHostUp(t)
	f.putRootDisk("vps_mapped")
	f.putDisk("vps_mapped", api.Disk{Name: "scsi1", Capacity: api.DiskCapacity{TotalGB: 10}})
	// Node resolves its VPS from the mapping, not --vps-id.
	d, _ := nodeDriver(t, f, Config{NodeName: "node-7", NodeVPS: map[string]string{"node-7": "vps_mapped"}})
	if _, err := d.NodeStageVolume(context.Background(), stageReq(10, "/staging")); err != nil {
		t.Fatalf("stage via node→VPS mapping should succeed, got %v", err)
	}
}

func TestNodeGetCapabilities(t *testing.T) {
	f := newFakeHostUp(t)
	d, _ := nodeDriver(t, f, Config{})
	resp, err := d.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[csi.NodeServiceCapability_RPC_Type]bool{}
	for _, c := range resp.GetCapabilities() {
		got[c.GetRpc().GetType()] = true
	}
	if !got[csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME] {
		t.Error("STAGE_UNSTAGE_VOLUME not advertised")
	}
	if got[csi.NodeServiceCapability_RPC_EXPAND_VOLUME] {
		t.Error("EXPAND_VOLUME must not be advertised (deferred past v0.1)")
	}
}

func TestDevicePathForDisk(t *testing.T) {
	f := newFakeHostUp(t)
	d, _ := nodeDriver(t, f, Config{})
	got := d.devicePathForDisk("scsi1")
	want := "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"
	if got != want {
		t.Errorf("devicePathForDisk = %q, want %q", got, want)
	}
}

func TestContextSizeGB(t *testing.T) {
	if n, err := contextSizeGB(map[string]string{"sizeGb": "13"}); err != nil || n != 13 {
		t.Errorf("contextSizeGB = %d, %v; want 13, nil", n, err)
	}
	if _, err := contextSizeGB(map[string]string{}); err == nil {
		t.Error("missing sizeGb should error")
	}
	if _, err := contextSizeGB(map[string]string{"sizeGb": "abc"}); err == nil {
		t.Error("invalid sizeGb should error")
	}
}
