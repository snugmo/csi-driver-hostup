// SPDX-License-Identifier: Apache-2.0
package driver

import (
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func TestDeriveToken(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "pvc name unchanged", in: "pvc-abc123-def", want: "pvc-abc123-def"},
		{name: "lowercased", in: "PVC-ABC", want: "pvc-abc"},
		{name: "invalid replaced", in: "pvc/abc def!", want: "pvc-abc-def"},
		{name: "empty fallback", in: "", want: "csi-volume"},
		{name: "only invalid", in: "///", want: "csi-volume"}, // trimmed to empty by Trim("-.")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveToken(tc.in); got != tc.want {
				t.Errorf("deriveToken(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDeriveTokenTruncates(t *testing.T) {
	long := strings.Repeat("a", 100)
	got := deriveToken(long)
	if len(got) > 63 {
		t.Errorf("token length = %d, want <= 63", len(got))
	}
}

func TestHandleRoundTrip(t *testing.T) {
	handle := makeHandle("vol_06h8", "pvc-token")
	id, token, err := parseHandle(handle)
	if err != nil {
		t.Fatal(err)
	}
	if id != "vol_06h8" || token != "pvc-token" {
		t.Errorf("parseHandle(%q) = %q, %q", handle, id, token)
	}
}

func TestParseHandleMalformed(t *testing.T) {
	for _, bad := range []string{"", "no-separator", "|leading", "trailing|", "vol_x|"} {
		if _, _, err := parseHandle(bad); err == nil {
			t.Errorf("parseHandle(%q) = nil error, want error", bad)
		}
	}
}

func TestComputeSizeGB(t *testing.T) {
	gb := func(n int64) *csi.CapacityRange { return &csi.CapacityRange{RequiredBytes: n << 30} }

	cases := []struct {
		name    string
		cr      *csi.CapacityRange
		want    int
		wantErr bool
	}{
		{name: "exact 10", cr: gb(10), want: 10},
		{name: "exact 1000", cr: gb(1000), want: 1000},
		{name: "rounds up 10.5", cr: &csi.CapacityRange{RequiredBytes: (10 << 30) + (1 << 29)}, want: 11},
		{name: "too small", cr: gb(5), wantErr: true},
		{name: "too large", cr: gb(1001), wantErr: true},
		{name: "nil range", cr: nil, wantErr: true},
		{name: "zero capacity", cr: &csi.CapacityRange{}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := computeSizeGB(tc.cr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("computeSizeGB = %d, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("computeSizeGB unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("computeSizeGB = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestComputeSizeGBUsesLimitWhenNoRequired(t *testing.T) {
	got, err := computeSizeGB(&csi.CapacityRange{LimitBytes: 20 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if got != 20 {
		t.Errorf("computeSizeGB = %d, want 20", got)
	}
}
