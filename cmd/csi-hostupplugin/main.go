// SPDX-License-Identifier: Apache-2.0
//
// csi-hostupplugin is the entry point for the HostUp CSI driver. It serves the
// CSI Identity and Controller services (controller plugin); the Node service
// lands in Phase 4.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/snugmo/csi-driver-hostup/pkg/driver"
	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

// apiKeyEnv is the environment variable carrying the HostUp API key. The key
// is read from the environment (not a flag) so it does not appear in process
// listings.
const apiKeyEnv = "HOSTUP_API_KEY"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses arguments, validates configuration, and serves the CSI driver.
// It returns the process exit code. Missing required configuration fails fast
// with a clear message.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("csi-hostupplugin", flag.ContinueOnError)
	fs.SetOutput(stderr)

	endpoint := fs.String("endpoint", "", "CSI endpoint to serve on, e.g. unix:///var/lib/kubelet/plugins/csi.hostup.se/csi.sock (required)")
	nodeName := fs.String("node-name", "", "Kubernetes node name this plugin runs on (required)")
	vpsID := fs.String("vps-id", "", "HostUp VPS ID (vps_...); fallback attach target and required for node-plugin operations from Phase 4 on")
	nodeVPS := fs.String("node-vps", "", "comma-separated node=vpsId pairs mapping Kubernetes nodes to HostUp VPS IDs (controller attach target)")
	deviceWait := fs.Duration("device-wait", 5*time.Minute, "how long the node plugin waits for a hotplugged volume device to appear (sized for the VPS-restart case)")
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

	nodeMap, err := parseNodeVPS(*nodeVPS)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	apiKey := os.Getenv(apiKeyEnv)
	if apiKey == "" {
		fmt.Fprintf(stderr, "error: %s must be set to a HostUp API key\n", apiKeyEnv)
		return 2
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg := driver.Config{
		NodeName:        *nodeName,
		VPSID:           *vpsID,
		NodeVPS:         nodeMap,
		Version:         version,
		NodeWaitTimeout: *deviceWait,
	}

	client := api.New(apiKey)
	drv := driver.New(client, cfg, log)

	if err := driver.Serve(context.Background(), *endpoint, drv, log); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

// parseNodeVPS parses a comma-separated list of node=vpsId pairs into a map.
func parseNodeVPS(spec string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		node, vps, ok := strings.Cut(pair, "=")
		node, vps = strings.TrimSpace(node), strings.TrimSpace(vps)
		if !ok || node == "" || vps == "" {
			return nil, fmt.Errorf("invalid --node-vps entry %q (want node=vpsId)", pair)
		}
		out[node] = vps
	}
	return out, nil
}
