// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

func TestAuditClean(t *testing.T) {
	_, anom := audit([]api.Volume{
		{ID: "vol_a", Name: "tok-a", SizeGB: 10, Status: api.VolumeStatusAttached},
		{ID: "vol_b", Name: "tok-b", SizeGB: 20, Status: api.VolumeStatusAvailable},
	})
	if len(anom) != 0 {
		t.Errorf("anomalies = %+v, want none", anom)
	}
}

func TestAuditDuplicateNames(t *testing.T) {
	_, anom := audit([]api.Volume{
		{ID: "vol_a", Name: "tok", SizeGB: 10, Status: api.VolumeStatusAvailable},
		{ID: "vol_b", Name: "tok", SizeGB: 10, Status: api.VolumeStatusAvailable},
	})
	if len(anom) != 1 || anom[0].Kind != kindDuplicateName {
		t.Fatalf("anomalies = %+v, want one duplicate-name", anom)
	}
	if !strings.Contains(anom[0].Detail, "vol_a") || !strings.Contains(anom[0].Detail, "vol_b") {
		t.Errorf("detail should name both IDs: %q", anom[0].Detail)
	}
}

func TestAuditStatuses(t *testing.T) {
	_, anom := audit([]api.Volume{
		{ID: "vol_err", Name: "n1", Status: api.VolumeStatusError},
		{ID: "vol_creating", Name: "n2", Status: api.VolumeStatusCreating},
		{ID: "vol_deleting", Name: "n3", Status: api.VolumeStatusDeleting},
	})
	kinds := map[anomalyKind]int{}
	for _, a := range anom {
		kinds[a.Kind]++
	}
	if kinds[kindErrorStatus] != 1 || kinds[kindTransientState] != 2 {
		t.Errorf("kinds = %v, want 1 error-status + 2 transient-state", kinds)
	}
}

func TestAuditGateInconsistent(t *testing.T) {
	_, anom := audit([]api.Volume{
		{
			ID: "vol_bad", Name: "n1", Status: api.VolumeStatusAttached,
			Actions: api.VolumeActions{CanDelete: api.ActionGate{Allowed: true}},
		},
	})
	if len(anom) != 1 || anom[0].Kind != kindGateInconsistent {
		t.Errorf("anomalies = %+v, want one gate-inconsistent", anom)
	}
}

func TestRunVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--version"}, &out, &errOut); code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "csi-hostup-reconcile") {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestRunBadFormat(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--format", "yaml"}, &out, &errOut); code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
}

func TestRunMissingAPIKey(t *testing.T) {
	_ = os.Unsetenv(apiKeyEnv)
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), apiKeyEnv) {
		t.Errorf("stderr = %q, want the env var named", errOut.String())
	}
}

func TestWriteTextReport(t *testing.T) {
	vps := "vps_1"
	var out bytes.Buffer
	writeTextReport(&out,
		[]api.Volume{{ID: "vol_a", Name: "tok-a", SizeGB: 10, Status: api.VolumeStatusAttached, AttachedVPSID: &vps}},
		[]anomaly{{Kind: kindDuplicateName, VolumeID: "vol_a", Name: "tok-a", Detail: "boom"}})
	got := out.String()
	for _, want := range []string{"vol_a", "tok-a", "10GiB", "attached", vps, "ANOMALY", "duplicate-name", "boom"} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q:\n%s", want, got)
		}
	}
}
