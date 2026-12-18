// SPDX-License-Identifier: Apache-2.0
package driver

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func TestGetPluginInfo(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{Version: "1.2.3"})

	resp, err := d.GetPluginInfo(context.Background(), &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetName() != DriverName {
		t.Errorf("name = %q, want %q", resp.GetName(), DriverName)
	}
	if resp.GetVendorVersion() != "1.2.3" {
		t.Errorf("vendorVersion = %q, want 1.2.3", resp.GetVendorVersion())
	}
}

func TestGetPluginCapabilities(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})

	resp, err := d.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetCapabilities()) != 1 {
		t.Fatalf("capabilities = %d, want 1", len(resp.GetCapabilities()))
	}
	svc := resp.GetCapabilities()[0].GetService()
	if svc == nil {
		t.Fatal("expected a service capability")
	}
	if svc.GetType() != csi.PluginCapability_Service_CONTROLLER_SERVICE {
		t.Errorf("service type = %v, want CONTROLLER_SERVICE", svc.GetType())
	}
}

func TestProbe(t *testing.T) {
	f := newFakeHostUp(t)
	d := testDriver(t, f, Config{})

	resp, err := d.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetReady() == nil || !resp.GetReady().GetValue() {
		t.Errorf("ready = %v, want true", resp.GetReady())
	}
}
