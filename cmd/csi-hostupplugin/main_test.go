// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	// Force the API key unset so the "complete config" case deterministically
	// exercises the missing-key path instead of trying to start the server.
	t.Setenv(apiKeyEnv, "")

	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string // substring
		wantStdout string // substring
	}{
		{
			name:       "no flags fails fast",
			args:       nil,
			wantCode:   2,
			wantStderr: "--endpoint is required",
		},
		{
			name:       "missing node-name fails fast",
			args:       []string{"--endpoint=unix:///tmp/csi.sock"},
			wantCode:   2,
			wantStderr: "--node-name is required",
		},
		{
			name:     "unknown flag fails",
			args:     []string{"--nope"},
			wantCode: 2,
		},
		{
			name:       "version prints and exits",
			args:       []string{"--version"},
			wantCode:   0,
			wantStdout: "csi-hostupplugin " + version,
		},
		{
			name:       "complete config without API key fails",
			args:       []string{"--endpoint=unix:///tmp/csi.sock", "--node-name=node1"},
			wantCode:   2,
			wantStderr: apiKeyEnv + " must be set",
		},
		{
			name:       "invalid node-vps fails",
			args:       []string{"--endpoint=unix:///tmp/csi.sock", "--node-name=node1", "--node-vps=bad-entry"},
			wantCode:   2,
			wantStderr: "invalid --node-vps entry",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr: %q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
		})
	}
}

func TestParseNodeVPS(t *testing.T) {
	cases := []struct {
		name    string
		spec    string
		want    map[string]string
		wantErr bool
	}{
		{name: "empty", spec: "", want: map[string]string{}},
		{name: "single", spec: "node1=vps_1", want: map[string]string{"node1": "vps_1"}},
		{
			name: "multiple with spaces",
			spec: "node1=vps_1, node2=vps_2",
			want: map[string]string{"node1": "vps_1", "node2": "vps_2"},
		},
		{name: "missing equals", spec: "node1", wantErr: true},
		{name: "empty vps", spec: "node1=", wantErr: true},
		{name: "empty node", spec: "=vps_1", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseNodeVPS(tc.spec)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseNodeVPS(%q) = %v, want error", tc.spec, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseNodeVPS(%q) unexpected error: %v", tc.spec, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("parseNodeVPS(%q) = %v, want %v", tc.spec, got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("parseNodeVPS(%q)[%q] = %q, want %q", tc.spec, k, got[k], v)
				}
			}
		})
	}
}
