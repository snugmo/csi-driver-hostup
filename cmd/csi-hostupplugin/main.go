// SPDX-License-Identifier: Apache-2.0
//
// csi-hostupplugin is the entry point for the HostUp CSI driver
// (controller and node services). Phase 1 scaffolding: flags are parsed and
// validated, but no CSI services are wired up yet.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses arguments and validates configuration. It returns the process
// exit code. Missing required configuration fails fast with a clear message;
// otherwise it reports that the driver services are not implemented yet.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("csi-hostupplugin", flag.ContinueOnError)
	fs.SetOutput(stderr)

	endpoint := fs.String("endpoint", "", "CSI endpoint to serve on, e.g. unix:///var/lib/kubelet/plugins/csi.hostup.se/csi.sock (required)")
	nodeName := fs.String("node-name", "", "Kubernetes node name this plugin runs on (required)")
	vpsID := fs.String("vps-id", "", "HostUp VPS ID of this node (vps_...); required for node-plugin operations from Phase 4 on")
	showVersion := fs.Bool("version", false, "print version and exit")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: csi-hostupplugin [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		fmt.Fprintf(stdout, "csi-hostupplugin %s\n", version)
		return 0
	}

	if *endpoint == "" {
		fmt.Fprintln(stderr, "error: --endpoint is required")
		return 2
	}
	if *nodeName == "" {
		fmt.Fprintln(stderr, "error: --node-name is required")
		return 2
	}
	_ = *vpsID // used from Phase 4 on; not validated yet

	fmt.Fprintf(stdout, "csi-hostupplugin %s: driver services not yet implemented (Phase 1 scaffolding)\n", version)
	return 0
}
