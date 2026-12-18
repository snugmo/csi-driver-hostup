// SPDX-License-Identifier: Apache-2.0
package driver

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestServe(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{Version: "test"})

	sock := t.TempDir() + "/csi.sock"
	endpoint := "unix://" + sock

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- Serve(ctx, endpoint, d, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	// Poll until the server answers (it may take a moment to listen).
	var info *csi.GetPluginInfoResponse
	var caps *csi.ControllerGetCapabilitiesResponse
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && info == nil {
		conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		callCtx, callCancel := context.WithTimeout(context.Background(), time.Second)
		i, ierr := csi.NewIdentityClient(conn).GetPluginInfo(callCtx, &csi.GetPluginInfoRequest{})
		var c *csi.ControllerGetCapabilitiesResponse
		var cerr error
		if ierr == nil {
			c, cerr = csi.NewControllerClient(conn).ControllerGetCapabilities(callCtx, &csi.ControllerGetCapabilitiesRequest{})
		}
		callCancel()
		conn.Close()
		if ierr == nil && cerr == nil {
			info, caps = i, c
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info == nil {
		t.Fatal("server never became ready")
	}
	if info.GetName() != DriverName {
		t.Errorf("plugin name = %q, want %q", info.GetName(), DriverName)
	}
	if info.GetVendorVersion() != "test" {
		t.Errorf("vendorVersion = %q, want test", info.GetVendorVersion())
	}
	if len(caps.GetCapabilities()) == 0 {
		t.Error("controller advertised no capabilities over gRPC")
	}

	// Cancel and expect a clean shutdown, socket removed.
	cancel()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("Serve returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not shut down after context cancellation")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("socket file still present after shutdown (stat err = %v)", err)
	}
}

func TestEndpointAddress(t *testing.T) {
	cases := []struct {
		endpoint string
		network  string
		addr     string
		wantErr  bool
	}{
		{endpoint: "unix:///var/lib/csi.sock", network: "unix", addr: "/var/lib/csi.sock"},
		{endpoint: "unix:/var/lib/csi.sock", network: "unix", addr: "/var/lib/csi.sock"},
		{endpoint: "/var/lib/csi.sock", network: "unix", addr: "/var/lib/csi.sock"},
		{endpoint: "tcp://127.0.0.1:10000", network: "tcp", addr: "127.0.0.1:10000"},
		{endpoint: "unix://", wantErr: true},
	}
	for _, tc := range cases {
		network, addr, err := endpointAddress(tc.endpoint)
		if tc.wantErr {
			if err == nil {
				t.Errorf("endpointAddress(%q) = %q,%q; want error", tc.endpoint, network, addr)
			}
			continue
		}
		if err != nil {
			t.Errorf("endpointAddress(%q) unexpected error: %v", tc.endpoint, err)
			continue
		}
		if network != tc.network || addr != tc.addr {
			t.Errorf("endpointAddress(%q) = %q,%q; want %q,%q", tc.endpoint, network, addr, tc.network, tc.addr)
		}
	}
}
