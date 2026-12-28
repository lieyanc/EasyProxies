package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestEnsureConfigReleasesTemplateWithRandomPasswordsAnd0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	created, err := EnsureConfig(path)
	if err != nil {
		t.Fatalf("EnsureConfig failed: %v", err)
	}
	if !created {
		t.Fatal("expected EnsureConfig to report created=true on first run")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat generated config: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("expected mode 0600, got %#o", got)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read generated config: %v", err)
	}
	if strings.Contains(string(raw), "proxy_base_url") {
		t.Fatalf("generated config contains deprecated proxy_base_url field")
	}
	if !strings.Contains(string(raw), "source: github") {
		t.Fatalf("generated config missing default update source: github")
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load generated config: %v", err)
	}
	if cfg.Listener.Password == "" || cfg.Listener.Password == "password" {
		t.Fatalf("expected randomized listener password, got %q", cfg.Listener.Password)
	}
	if cfg.MultiPort.Password == "" || cfg.MultiPort.Password == "mppass" {
		t.Fatalf("expected randomized multi_port password, got %q", cfg.MultiPort.Password)
	}
	if cfg.Listener.Password == cfg.MultiPort.Password {
		t.Fatal("expected distinct randomized passwords for listener and multi_port")
	}
	if cfg.Update.Source != "github" || cfg.Update.ProxyURL != "" {
		t.Fatalf("unexpected default update config: %+v", cfg.Update)
	}

	// Second call must be a no-op and preserve existing file content.
	created2, err := EnsureConfig(path)
	if err != nil {
		t.Fatalf("second EnsureConfig failed: %v", err)
	}
	if created2 {
		t.Fatal("expected EnsureConfig to return created=false when file exists")
	}
}

func TestLoadAutoCompletesMissingKeysAndPreservesUserValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	minimal := `mode: hybrid
listener:
  address: 127.0.0.1
  port: 3333
management:
  enabled: false
  listen: 127.0.0.1:9099
update:
  enabled: true
  channel: dev
  use_fastest_node: true
nodes:
  - name: custom-node
    uri: "socks5://127.0.0.1:1080#custom-node"
`
	if err := os.WriteFile(path, []byte(minimal), 0o644); err != nil {
		t.Fatalf("write minimal config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// User values must be preserved.
	if cfg.Mode != "hybrid" || cfg.Listener.Port != 3333 || cfg.ManagementEnabled() {
		t.Fatalf("user values were overwritten: mode=%q port=%d mgmtEnabled=%v", cfg.Mode, cfg.Listener.Port, cfg.ManagementEnabled())
	}
	if !cfg.Update.Enabled || cfg.Update.Channel != "dev" || !cfg.Update.UseFastestNode {
		t.Fatalf("user update values were overwritten: %+v", cfg.Update)
	}
	if cfg.Update.Source != "github" || cfg.Update.ProxyURL != "" {
		t.Fatalf("missing update defaults not populated: %+v", cfg.Update)
	}
	// Existing config without geoip must NOT auto-enable geoip.
	if cfg.GeoIP.Enabled {
		t.Fatal("missing geoip section must default to enabled=false when auto-completed")
	}
	// Existing config must NOT receive dummy template nodes or weak passwords.
	if len(cfg.Nodes) != 1 || cfg.Nodes[0].Name != "custom-node" {
		t.Fatalf("unexpected nodes after completion: %+v", cfg.Nodes)
	}
	if cfg.Listener.Password != "" || cfg.MultiPort.Password != "" {
		t.Fatalf("weak placeholder passwords must not be injected into existing config: listener=%q multi=%q",
			cfg.Listener.Password, cfg.MultiPort.Password)
	}

	// Verify write-back persisted missing keys and tightened permissions to 0600.
	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted config: %v", err)
	}
	for _, want := range []string{"source: github", "proxy_url:", "retry_enabled:", "log:"} {
		if !strings.Contains(string(persisted), want) {
			t.Fatalf("persisted config missing auto-completed key %q:\n%s", want, persisted)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("expected config mode tightened to 0600, got %#o", got)
		}
	}
}

func TestWriteFileAtomicPreservesSymlinkAndSyncsDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix permissions")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "real-config.yaml")
	link := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(target, []byte("old: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	synced := false
	origSync := syncDirFn
	syncDirFn = func(p string) error {
		synced = true
		return origSync(p)
	}
	t.Cleanup(func() { syncDirFn = origSync })

	if err := WriteFileAtomic(link, []byte("new: 2\n"), DefaultFilePerm); err != nil {
		t.Fatalf("WriteFileAtomic failed: %v", err)
	}
	if !synced {
		t.Fatal("expected syncDir to be called after atomic rename")
	}
	linfo, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected symlink to remain a symlink")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new: 2\n" {
		t.Fatalf("target content = %q, want %q", string(got), "new: 2\n")
	}
	tinfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if tinfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected target mode 0600, got %#o", tinfo.Mode().Perm())
	}
}

func TestWriteFileAtomicFallsBackOnMountBusyRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("old-longer-content: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origRename := renameFileFn
	renameFileFn = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}
	t.Cleanup(func() { renameFileFn = origRename })

	if err := WriteFileAtomic(path, []byte("new: 1\n"), DefaultFilePerm); err != nil {
		t.Fatalf("WriteFileAtomic fallback failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new: 1\n" {
		t.Fatalf("fallback content = %q, want %q", string(got), "new: 1\n")
	}
}

func TestValidateUpdateConfig(t *testing.T) {
	if err := ValidateUpdateConfig(UpdateConfig{Source: "github"}); err != nil {
		t.Fatalf("github source rejected: %v", err)
	}
	if err := ValidateUpdateConfig(UpdateConfig{Source: "proxy", ProxyURL: ""}); err == nil {
		t.Fatal("expected proxy source without proxy_url to fail")
	}
	if err := ValidateUpdateConfig(UpdateConfig{Source: "proxy", ProxyURL: "https://mirror.example.com"}); err != nil {
		t.Fatalf("valid proxy source rejected: %v", err)
	}
	if err := ValidateUpdateConfig(UpdateConfig{Source: "proxy", ProxyURL: "https://user:pass@mirror.example.com"}); err == nil {
		t.Fatal("expected proxy_url with credentials to fail")
	}
	if err := ValidateUpdateConfig(UpdateConfig{Source: "invalid"}); err == nil {
		t.Fatal("expected unknown update source to fail")
	}
}
