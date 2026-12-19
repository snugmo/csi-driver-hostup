// SPDX-License-Identifier: Apache-2.0
package mounter

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeMounter returns a Mounter whose commands and mount table are recorded
// and controlled by the test.
type fakeMounter struct {
	m       *Mounter
	cmds    []string // "name arg1 arg2" records
	out     []byte
	outErr  error
	mounts  []MountPoint
	mountsE error
}

func newFakeMounter() *fakeMounter {
	f := &fakeMounter{}
	f.m = &Mounter{
		run: func(_ context.Context, name string, args ...string) error {
			f.cmds = append(f.cmds, strings.Join(append([]string{name}, args...), " "))
			return nil
		},
		output: func(_ context.Context, name string, args ...string) ([]byte, error) {
			f.cmds = append(f.cmds, strings.Join(append([]string{name}, args...), " "))
			return f.out, f.outErr
		},
		mounts: func() ([]MountPoint, error) { return f.mounts, f.mountsE },
	}
	return f
}

func TestFormatIfNeededCreatesWhenAbsent(t *testing.T) {
	f := newFakeMounter() // blkid: empty output, no error -> no filesystem
	if err := f.m.FormatIfNeeded(context.Background(), "/dev/disk/by-id/x", "ext4"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 2 || f.cmds[1] != "mkfs.ext4 /dev/disk/by-id/x" {
		t.Errorf("commands = %v, want blkid + mkfs.ext4", f.cmds)
	}
}

func TestFormatIfNeededSkipsWhenPresent(t *testing.T) {
	f := newFakeMounter()
	f.out = []byte("ext4\n")
	if err := f.m.FormatIfNeeded(context.Background(), "/dev/sdb", "ext4"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 1 || !strings.HasPrefix(f.cmds[0], "blkid") {
		t.Errorf("commands = %v, want only blkid (no mkfs)", f.cmds)
	}
}

func TestFormatIfNeededUnsupportedFSType(t *testing.T) {
	f := newFakeMounter()
	err := f.m.FormatIfNeeded(context.Background(), "/dev/sdb", "ntfs")
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("err = %v, want unsupported-type error", err)
	}
}

func TestHasFileSystem(t *testing.T) {
	// Empty output with no error: no filesystem.
	f := newFakeMounter()
	has, err := f.m.HasFileSystem(context.Background(), "/dev/sdb")
	if err != nil {
		t.Fatalf("empty output with nil error: has=%v err=%v", has, err)
	}
	if has {
		t.Error("empty blkid output should mean no filesystem")
	}

	// blkid exit code 2 means "no filesystem signature" -> not an error.
	f2 := newFakeMounter()
	f2.outErr = exitCode2(t)
	has, err = f2.m.HasFileSystem(context.Background(), "/dev/sdb")
	if err != nil || has {
		t.Errorf("exit-2: has=%v err=%v, want false/nil", has, err)
	}

	// Any other error surfaces.
	f3 := newFakeMounter()
	f3.outErr = errors.New("blkid missing")
	if _, err := f3.m.HasFileSystem(context.Background(), "/dev/sdb"); err == nil {
		t.Error("blkid failure should surface as error")
	}
}

// exitCode2 returns a real *exec.ExitError with exit code 2 (as blkid uses
// for "no filesystem found"), obtained by running a command that exits 2.
func exitCode2(t *testing.T) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit 2").Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("could not produce exit-code-2 error: %v", err)
	}
	return err
}

func TestEnsureMountIdempotent(t *testing.T) {
	// Already mounted with the same device -> no mount command.
	f := newFakeMounter()
	f.mounts = []MountPoint{{Device: "/dev/disk/by-id/x", Target: "/staging", FSType: "ext4"}}
	if err := f.m.EnsureMount(context.Background(), "/dev/disk/by-id/x", "/staging", "ext4"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 0 {
		t.Errorf("commands = %v, want none (idempotent)", f.cmds)
	}

	// Different device at target -> error, never remount.
	f2 := newFakeMounter()
	f2.mounts = []MountPoint{{Device: "/dev/sdz", Target: "/staging", FSType: "ext4"}}
	err := f2.m.EnsureMount(context.Background(), "/dev/disk/by-id/x", "/staging", "ext4")
	if err == nil || !strings.Contains(err.Error(), "different device") {
		t.Errorf("err = %v, want different-device error", err)
	}
	if len(f2.cmds) != 0 {
		t.Errorf("commands = %v, want none", f2.cmds)
	}
}

func TestEnsureMountMounts(t *testing.T) {
	f := newFakeMounter()
	target := filepath.Join(t.TempDir(), "staging")
	if err := f.m.EnsureMount(context.Background(), "/dev/disk/by-id/x", target, "ext4"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 1 || f.cmds[0] != "mount -t ext4 /dev/disk/by-id/x "+target {
		t.Errorf("commands = %v", f.cmds)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("mount point not created: %v", err)
	}
}

func TestEnsureBindMount(t *testing.T) {
	// Read-write bind.
	f := newFakeMounter()
	target := filepath.Join(t.TempDir(), "pod")
	if err := f.m.EnsureBindMount(context.Background(), "/staging", target, false); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 1 || f.cmds[0] != "mount --bind /staging "+target {
		t.Errorf("commands = %v", f.cmds)
	}

	// Read-only bind adds a remount.
	f2 := newFakeMounter()
	target2 := filepath.Join(t.TempDir(), "pod-ro")
	if err := f2.m.EnsureBindMount(context.Background(), "/staging", target2, true); err != nil {
		t.Fatal(err)
	}
	if len(f2.cmds) != 2 || f2.cmds[1] != "mount -o remount,ro,bind "+target2 {
		t.Errorf("commands = %v", f2.cmds)
	}

	// Already mounted -> idempotent no-op.
	f3 := newFakeMounter()
	f3.mounts = []MountPoint{{Device: "/dev/sdb", Target: "/pod", FSType: "ext4"}}
	if err := f3.m.EnsureBindMount(context.Background(), "/staging", "/pod", false); err != nil {
		t.Fatal(err)
	}
	if len(f3.cmds) != 0 {
		t.Errorf("commands = %v, want none (idempotent)", f3.cmds)
	}
}

func TestUnmount(t *testing.T) {
	// Mounted -> umount runs.
	f := newFakeMounter()
	f.mounts = []MountPoint{{Device: "/dev/sdb", Target: "/pod", FSType: "ext4"}}
	if err := f.m.Unmount(context.Background(), "/pod"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 1 || f.cmds[0] != "umount /pod" {
		t.Errorf("commands = %v", f.cmds)
	}

	// Not mounted -> idempotent success.
	f2 := newFakeMounter()
	if err := f2.m.Unmount(context.Background(), "/pod"); err != nil {
		t.Fatal(err)
	}
	if len(f2.cmds) != 0 {
		t.Errorf("commands = %v, want none", f2.cmds)
	}
}

func TestParseMounts(t *testing.T) {
	content := "# /proc/mounts sample\n/dev/sdb /staging ext4 rw,discard 0 0\n" +
		`tmpfs /var/lib/kubelet\040dir tmpfs rw 0 0` + "\n" +
		"\nmalformed line\n"
	path := filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	pts, err := ParseMounts(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 {
		t.Fatalf("parsed %d entries, want 2: %+v", len(pts), pts)
	}
	if pts[0].Device != "/dev/sdb" || pts[0].Target != "/staging" || pts[0].FSType != "ext4" {
		t.Errorf("entry 0 = %+v", pts[0])
	}
	if pts[1].Target != "/var/lib/kubelet dir" {
		t.Errorf("escaped target = %q, want decoded space", pts[1].Target)
	}
}
