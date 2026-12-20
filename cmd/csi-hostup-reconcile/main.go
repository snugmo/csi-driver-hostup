// SPDX-License-Identifier: Apache-2.0
//
// csi-hostup-reconcile is a read-only auditor for HostUp volumes (work-plan
// task 3.9, offline scope). It lists every volume on the account and flags
// what the platform side can tell us without cluster context:
//
//   - duplicate names (names CAN repeat — a repeat is a bookkeeping hazard,
//     never auto-resolved)
//   - volumes stuck in a non-terminal odd state (error always; creating/
//     deleting as a warning, they may be transient)
//   - inconsistent action gates (e.g. canDelete allowed while attached)
//
// Cross-checking against cluster PVs would need client-go; deliberately
// not a v0.1 dependency. Anomalies exit 1 so the tool can gate automation.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

const apiKeyEnv = "HOSTUP_API_KEY"

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

// anomalyKind classifies a finding.
type anomalyKind string

const (
	kindDuplicateName    anomalyKind = "duplicate-name"
	kindErrorStatus      anomalyKind = "error-status"
	kindTransientState   anomalyKind = "transient-state"
	kindGateInconsistent anomalyKind = "gate-inconsistent"
)

// anomaly is one finding.
type anomaly struct {
	Kind     anomalyKind `json:"kind"`
	VolumeID string      `json:"volumeId"`
	Name     string      `json:"name"`
	Detail   string      `json:"detail"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses arguments and audits the account. It returns the process exit
// code: 0 clean, 1 anomalies found, 2 configuration/API failure.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("csi-hostup-reconcile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "text", "output format: text or json")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintf(stdout, "csi-hostup-reconcile %s\n", version)
		return 0
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "error: --format must be text or json\n")
		return 2
	}

	apiKey := os.Getenv(apiKeyEnv)
	if apiKey == "" {
		fmt.Fprintf(stderr, "error: %s must be set to a HostUp API key\n", apiKeyEnv)
		return 2
	}
	client := api.New(apiKey)

	vols, err := client.ListVolumes(context.Background())
	if err != nil {
		fmt.Fprintf(stderr, "error: list volumes: %v\n", err)
		return 2
	}
	sorted, anom := audit(vols)
	switch *format {
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"volumes": sorted, "anomalies": anom}); err != nil {
			fmt.Fprintf(stderr, "error: encode: %v\n", err)
			return 2
		}
	default:
		writeTextReport(stdout, sorted, anom)
	}
	if len(anom) > 0 {
		return 1
	}
	return 0
}

// audit applies the offline checks to a volume list and returns the
// anomalies found.
func audit(vols []api.Volume) ([]api.Volume, []anomaly) {
	sorted := make([]api.Volume, len(vols))
	copy(sorted, vols)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var anom []anomaly

	// Duplicate names: support confirmed names can repeat, so a repeat means
	// name-based matching (our CreateVolume idempotency aid) is ambiguous.
	byName := map[string][]api.Volume{}
	for _, v := range sorted {
		byName[v.Name] = append(byName[v.Name], v)
	}
	for name, group := range byName {
		if len(group) < 2 {
			continue
		}
		ids := make([]string, 0, len(group))
		for _, v := range group {
			ids = append(ids, v.ID)
		}
		anom = append(anom, anomaly{
			Kind: kindDuplicateName, VolumeID: group[0].ID, Name: name,
			Detail: fmt.Sprintf("%d volumes share the name %q (%s); name-based matching is ambiguous",
				len(group), name, strings.Join(ids, ", ")),
		})
	}

	for _, v := range sorted {
		switch v.Status {
		case api.VolumeStatusError:
			anom = append(anom, anomaly{
				Kind: kindErrorStatus, VolumeID: v.ID, Name: v.Name,
				Detail: "volume reports status error (unexpected platform state)",
			})
		case api.VolumeStatusCreating, api.VolumeStatusDeleting:
			anom = append(anom, anomaly{
				Kind: kindTransientState, VolumeID: v.ID, Name: v.Name,
				Detail: fmt.Sprintf("volume is %s; re-run to see if it settles", v.Status),
			})
		}
		// Gate sanity: a attached volume must not offer deletion.
		if v.Status == api.VolumeStatusAttached && v.Actions.CanDelete.Allowed {
			anom = append(anom, anomaly{
				Kind: kindGateInconsistent, VolumeID: v.ID, Name: v.Name,
				Detail: "canDelete is allowed while the volume is attached",
			})
		}
	}
	return sorted, anom
}

func writeTextReport(w io.Writer, vols []api.Volume, anom []anomaly) {
	for _, v := range vols {
		attached := "-"
		if v.AttachedVPSID != nil {
			attached = *v.AttachedVPSID
		}
		fmt.Fprintf(w, "%s\t%s\t%dGiB\t%s\t%s\n", v.ID, v.Name, v.SizeGB, v.Status, attached)
	}
	for _, a := range anom {
		fmt.Fprintf(w, "ANOMALY %s %s (%s): %s\n", a.Kind, a.VolumeID, a.Name, a.Detail)
	}
	if len(anom) == 0 {
		fmt.Fprintln(w, "no anomalies")
	}
}
