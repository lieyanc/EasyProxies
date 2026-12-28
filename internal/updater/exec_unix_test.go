//go:build !windows

package updater

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidRollbackMarkerRequiresExactBackupPath(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "easy-proxies")
	t.Setenv(updateRollbackEnv, "")
	if validRollbackMarker(executable) {
		t.Fatal("missing update marker authorized rollback")
	}
	t.Setenv(updateRollbackEnv, executable+".bak.other")
	if validRollbackMarker(executable) {
		t.Fatal("mismatched update marker authorized rollback")
	}
	t.Setenv(updateRollbackEnv, executable+".bak")
	if !validRollbackMarker(executable) {
		t.Fatal("exact update backup marker did not authorize rollback")
	}
}

func TestPreflightApplyChecksWritableDirectory(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "easy-proxies")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := preflightApply(exe); err != nil {
		t.Fatalf("preflightApply failed on writable directory: %v", err)
	}

	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		if err := preflightApply(exe); err == nil {
			t.Fatal("expected preflightApply to reject read-only install directory")
		}
	}
}
