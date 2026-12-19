// SPDX-License-Identifier: Apache-2.0
//
// Package mounter performs the filesystem and mount operations the node
// plugin needs: detect/create filesystems, mount devices, bind-mount for pod
// volume paths, and unmount. It shells out to util-linux/e2fsprogs/xfsprogs
// (blkid, mkfs.*, mount, umount), which must be present in the node plugin
// container image.
//
// The command runners and the mount table source are function fields so unit
// tests can exercise the logic without root privileges or a real /dev.
package mounter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// MountPoint is one entry of the mount table (/proc/mounts).
type MountPoint struct {
	Device string
	Target string
	FSType string
}

// Mounter performs mount operations. Use New; the zero value is not usable.
type Mounter struct {
	run    func(ctx context.Context, name string, args ...string) error
	output func(ctx context.Context, name string, args ...string) ([]byte, error)
	mounts func() ([]MountPoint, error)
}

// New returns a Mounter backed by real commands and /proc/mounts.
func New() *Mounter {
	return &Mounter{
		run:    defaultRun,
		output: defaultOutput,
		mounts: func() ([]MountPoint, error) { return ParseMounts("/proc/mounts") },
	}
}

// mkfsByFSType maps a filesystem type to its mkfs command.
var mkfsByFSType = map[string]string{
	"ext4": "mkfs.ext4",
	"xfs":  "mkfs.xfs",
}

// HasFileSystem reports whether device already carries a filesystem.
func (m *Mounter) HasFileSystem(ctx context.Context, device string) (bool, error) {
	out, err := m.output(ctx, "blkid", "-o", "value", "-s", "TYPE", device)
	if len(bytes.TrimSpace(out)) > 0 {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
		// blkid exit code 2: no (useful) filesystem signature found.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("blkid %s: %w", device, err)
	}
	return false, nil
}

// FormatIfNeeded creates a filesystem on device only if it does not already
// carry one (never destroys existing data).
func (m *Mounter) FormatIfNeeded(ctx context.Context, device, fsType string) error {
	has, err := m.HasFileSystem(ctx, device)
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	mkfs, ok := mkfsByFSType[fsType]
	if !ok {
		return fmt.Errorf("unsupported filesystem type %q (supported: ext4, xfs)", fsType)
	}
	return m.run(ctx, mkfs, device)
}

// EnsureMount mounts device at target with the given filesystem type. It is
// idempotent: if target is already mounted with the same device it succeeds;
// a different device at target is an error (never silently remounted).
func (m *Mounter) EnsureMount(ctx context.Context, device, target, fsType string) error {
	mp, err := m.mountAt(target)
	if err != nil {
		return err
	}
	if mp != nil {
		if mp.Device == device {
			return nil
		}
		return fmt.Errorf("different device (%s) is already mounted at %s", mp.Device, target)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return fmt.Errorf("create mount point %s: %w", target, err)
	}
	return m.run(ctx, "mount", "-t", fsType, device, target)
}

// EnsureBindMount bind-mounts source at target, optionally read-only. It is
// idempotent: an existing mount at target is left alone.
func (m *Mounter) EnsureBindMount(ctx context.Context, source, target string, readonly bool) error {
	mp, err := m.mountAt(target)
	if err != nil {
		return err
	}
	if mp != nil {
		return nil
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return fmt.Errorf("create mount point %s: %w", target, err)
	}
	if err := m.run(ctx, "mount", "--bind", source, target); err != nil {
		return err
	}
	if readonly {
		return m.run(ctx, "mount", "-o", "remount,ro,bind", target)
	}
	return nil
}

// Unmount unmounts target. It is idempotent: an unmounted target succeeds.
func (m *Mounter) Unmount(ctx context.Context, target string) error {
	mp, err := m.mountAt(target)
	if err != nil {
		return err
	}
	if mp == nil {
		return nil
	}
	return m.run(ctx, "umount", target)
}

// IsMounted reports whether target is a mount point.
func (m *Mounter) IsMounted(ctx context.Context, target string) (bool, error) {
	mp, err := m.mountAt(target)
	if err != nil {
		return false, err
	}
	return mp != nil, nil
}

// mountAt returns the mount-table entry for target, or nil when unmounted.
func (m *Mounter) mountAt(target string) (*MountPoint, error) {
	pts, err := m.mounts()
	if err != nil {
		return nil, err
	}
	for i := range pts {
		if pts[i].Target == target {
			return &pts[i], nil
		}
	}
	return nil, nil
}

// defaultRun runs a command, returning an error that includes its combined
// output (mkfs/mount diagnostics are essential for troubleshooting).
func defaultRun(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// defaultOutput runs a command and returns its stdout.
func defaultOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.Output()
}

// ParseMounts parses a /proc/mounts-style table. Fields are space-separated;
// spaces/tabs/newlines inside fields appear as octal escapes (\040 etc.), so
// plain field splitting is safe. Escapes are decoded for comparison.
func ParseMounts(path string) ([]MountPoint, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read mount table %s: %w", path, err)
	}
	var out []MountPoint
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		out = append(out, MountPoint{
			Device: unescapeMountField(fields[0]),
			Target: unescapeMountField(fields[1]),
			FSType: unescapeMountField(fields[2]),
		})
	}
	return out, nil
}

// unescapeMountField decodes the octal escapes used in /proc/mounts.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}
