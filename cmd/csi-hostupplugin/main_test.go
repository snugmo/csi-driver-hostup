// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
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
			name:       "complete config reaches scaffolding path",
			args:       []string{"--endpoint=unix:///tmp/csi.sock", "--node-name=node1"},
			wantCode:   0,
			wantStdout: "not yet implemented",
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
