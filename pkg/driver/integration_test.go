// SPDX-License-Identifier: Apache-2.0
//
// Integration suite (work-plan task 6.1): controller + node services over a
// real gRPC server on a unix socket, exercised through generated CSI gRPC
// clients against the in-memory fake HostUp API — one process, no cluster.
// It covers the full PVC lifecycle the CO drives:
// create (with topology) → publish → stage → node-publish → node-unpublish
// → unstage → controller-unpublish → re-publish (attach path) → delete,
// plus the health service.
package driver

import (
	"context"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// startDriver serves d on a fresh unix socket and returns a connected CSI
// client set; the server shuts down with the test.
func startDriver(t *testing.T, d *Driver) (csi.IdentityClient, csi.ControllerClient, csi.NodeClient, *grpc.ClientConn) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "csi.sock")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() {
		if err := Serve(ctx, "unix://"+socket, d, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
			t.Logf("Serve: %v", err)
		}
	}()

	// Wait for the server to accept connections.
	var conn *grpc.ClientConn
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err == nil {
			cctx, cancelDial := context.WithTimeout(context.Background(), time.Second)
			if err = c.Invoke(cctx, "/csi.v1.Identity/GetPluginInfo", &csi.GetPluginInfoRequest{}, &csi.GetPluginInfoResponse{}); err == nil {
				cancelDial()
				conn = c
				break
			}
			cancelDial()
			c.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("driver server never became ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { conn.Close() })

	return csi.NewIdentityClient(conn), csi.NewControllerClient(conn), csi.NewNodeClient(conn), conn
}

func TestIntegrationFullLifecycle(t *testing.T) {
	f := newFakeHostUp(t)
	f.putRootDisk("vps_int")

	d, fs := nodeDriver(t, f, Config{
		NodeName: "node-int",
		NodeVPS:  map[string]string{"node-int": "vps_int"},
	})
	identity, controller, node, conn := startDriver(t, d)
	ctx := context.Background()

	// Identity + health.
	info, err := identity.GetPluginInfo(ctx, &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetName() != DriverName {
		t.Errorf("plugin name = %q, want %q", info.GetName(), DriverName)
	}
	hc := healthpb.NewHealthClient(conn)
	hresp, err := hc.Check(ctx, &healthpb.HealthCheckRequest{Service: DriverName})
	if err != nil || hresp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health = %v, %v; want SERVING", hresp, err)
	}

	// CreateVolume with the topology WaitForFirstConsumer would pass.
	createResp, err := controller.CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name:               "pvc-integration",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 10 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
		AccessibilityRequirements: &csi.TopologyRequirement{
			Preferred: []*csi.Topology{{Segments: map[string]string{topologyKeyHostname: "node-int"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	handle := createResp.GetVolume().GetVolumeId()
	vc := createResp.GetVolume().GetVolumeContext()
	if vc["hostupVpsId"] != "vps_int" || vc["sizeGb"] != "10" {
		t.Fatalf("volumeContext = %v", vc)
	}
	hostupID := mustHostupID(t, handle)

	// Publish: the volume was created attached to this node's VPS, so this
	// is the idempotent path.
	if _, err := controller.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node-int", VolumeCapability: mountCap(),
	}); err != nil {
		t.Fatal(err)
	}

	// Node stage + publish.
	if _, err := node.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          handle,
		StagingTargetPath: "/staging",
		VolumeCapability:  mountCap(),
		VolumeContext:     vc,
	}); err != nil {
		t.Fatal(err)
	}
	if len(fs.formatCalls) != 1 {
		t.Errorf("formatCalls = %v, want exactly one format of the new volume", fs.formatCalls)
	}
	if _, err := node.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:          handle,
		StagingTargetPath: "/staging",
		TargetPath:        "/target",
		VolumeCapability:  mountCap(),
		Readonly:          false,
	}); err != nil {
		t.Fatal(err)
	}

	// Node unpublish + unstage.
	if _, err := node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: handle, TargetPath: "/target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: handle, StagingTargetPath: "/staging",
	}); err != nil {
		t.Fatal(err)
	}

	// Controller unpublish: detach (202 + job) and wait for available.
	if _, err := controller.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node-int",
	}); err != nil {
		t.Fatal(err)
	}
	if vol := f.volumes[hostupID]; vol.Status != api.VolumeStatusAvailable {
		t.Fatalf("status after unpublish = %q, want available", vol.Status)
	}

	// Re-publish exercises the real attach path (slot pick + job wait).
	pubResp, err := controller.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
		VolumeId: handle, NodeId: "node-int", VolumeCapability: mountCap(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if pubResp.GetPublishContext()["hostupVpsId"] != "vps_int" {
		t.Errorf("publishContext = %v", pubResp.GetPublishContext())
	}
	if f.attachCalls != 1 {
		t.Errorf("attachCalls = %d, want 1 (the re-publish must attach)", f.attachCalls)
	}
	if len(f.disks["vps_int"]) != 2 { // root + reattached volume
		t.Errorf("vps_int disks = %+v, want root + volume", f.disks["vps_int"])
	}

	// Delete: attached volumes are refused, so unpublish first.
	if _, err := controller.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: handle, NodeId: "node-int",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: handle}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.volumes[hostupID]; ok {
		t.Error("volume should be deleted from the fake")
	}
}

func TestIntegrationSocketRemovedOnShutdown(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{Version: "test"})
	socket := filepath.Join(t.TempDir(), "csi.sock")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Serve(ctx, "unix://"+socket, d, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	// Wait until the socket exists, then shut down and confirm cleanup.
	// Serve's GracefulStop waits for open connections, so the probe
	// connection must be closed before cancelling (as sidecars do on
	// SIGTERM).
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.Dial("unix", socket)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if _, err := net.Dial("unix", socket); err == nil {
		t.Error("socket should be removed after shutdown")
	}
}
