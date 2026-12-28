package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"easy-proxies/internal/version"
)

const testCommitFull = "bbbbbbb1234567890abcdef1234567890abcdef1"

func TestCheckOnlyStableViaDirectManifest(t *testing.T) {
	originalVersion := version.Version
	defer func() { version.Version = originalVersion }()
	version.Version = "v1.0.0"

	u := testUpdater(Config{
		Channel: "stable",
		Source:  "github",
		Repo:    "owner/repo",
	})
	target := u.targetName()
	digest := strings.Repeat("a", 64)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/owner/repo/releases/latest/download/version.json":
			_ = json.NewEncoder(w).Encode(releaseManifest{
				Version:      "v1.4.0",
				Commit:       testCommitFull,
				BuildTime:    "2026-12-28T00:00:00Z",
				Tag:          "v1.4.0",
				Assets:       map[string]string{target: digest},
				ReleaseNotes: "## Release\n\n- feat: direct CDN check",
			})
		case "/owner/repo/releases/download/v1.4.0/version.json.sig":
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	withGitHubBaseURL(t, server.URL)

	result, err := u.CheckOnly(context.Background())
	if err != nil {
		t.Fatalf("CheckOnly returned error: %v", err)
	}
	if !result.HasUpdate {
		t.Fatalf("expected update to be available")
	}
	if result.LatestVersion != "v1.4.0" {
		t.Fatalf("expected latest version v1.4.0, got %q", result.LatestVersion)
	}
	if !strings.Contains(result.ReleaseNotes, "direct CDN check") {
		t.Fatalf("expected release notes from manifest, got %q", result.ReleaseNotes)
	}
}

func TestStrictManifestAndUnifiedSHA256SUMSRequired(t *testing.T) {
	originalVersion := version.Version
	defer func() { version.Version = originalVersion }()
	version.Version = "v1.0.0"

	dataDir := t.TempDir()
	u := New(
		func() Config { return Config{Channel: "stable", Source: "github", Repo: "owner/repo"} },
		func() string { return dataDir },
		log.New(io.Discard, "", 0),
		RestartHooks{},
	)
	target := u.targetName()
	digest := strings.Repeat("e", 64)

	// 1. Missing version.json on stable returns no update (no /releases/latest redirect fallback).
	noManifestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/owner/repo/releases/latest/download/version.json" {
			t.Fatalf("unexpected fallback path requested: %s", r.URL.Path)
		}
		http.NotFound(w, r)
	}))
	defer noManifestSrv.Close()
	withGitHubBaseURL(t, noManifestSrv.URL)

	res, err := u.CheckOnly(context.Background())
	if err != nil {
		t.Fatalf("CheckOnly on 404 version.json returned error: %v", err)
	}
	if res.HasUpdate {
		t.Fatalf("expected HasUpdate=false when version.json is missing, got %+v", res)
	}

	// 2. Missing SHA256SUMS must fail download without falling back to <bin>.sha256.
	noSumsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/owner/repo/releases/latest/download/version.json":
			_ = json.NewEncoder(w).Encode(releaseManifest{
				Version:   "v1.5.0",
				Commit:    testCommitFull,
				BuildTime: "2026-12-28T00:00:00Z",
				Tag:       "v1.5.0",
				Assets:    map[string]string{target: digest},
			})
		case "/owner/repo/releases/download/v1.5.0/version.json.sig":
			http.NotFound(w, r)
		case "/owner/repo/releases/download/v1.5.0/SHA256SUMS":
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected fallback path requested: %s", r.URL.Path)
		}
	}))
	defer noSumsSrv.Close()
	withGitHubBaseURL(t, noSumsSrv.URL)

	release, hasUpdate, err := u.checkForUpdate(context.Background(), normalizeConfig(u.cfg()))
	if err != nil || !hasUpdate || release == nil {
		t.Fatalf("checkForUpdate failed: release=%+v hasUpdate=%v err=%v", release, hasUpdate, err)
	}
	if _, _, err := u.download(context.Background(), normalizeConfig(u.cfg()), release); err == nil {
		t.Fatal("expected download to fail when SHA256SUMS is missing")
	}

	// 3. Manifest without assets or with short commit must be rejected strictly.
	if err := validateManifest(releaseManifest{
		Version: "dev-0042-20261228-bbbbbbb",
		Commit:  "bbbbbbb",
		Tag:     "dev",
	}); err == nil {
		t.Fatal("expected short-commit manifest without assets to be rejected")
	}
	if err := validateManifest(releaseManifest{
		Version: "dev-0042-20261228-bbbbbbb",
		Commit:  testCommitFull,
		Tag:     "dev",
	}); err == nil {
		t.Fatal("expected manifest with empty assets to be rejected")
	}
}

func TestCheckOnlyDevAndProxySource(t *testing.T) {
	originalVersion := version.Version
	originalCommit := version.Commit
	defer func() {
		version.Version = originalVersion
		version.Commit = originalCommit
	}()
	version.Version = "dev-0007-20260401-aaaaaaa"
	version.Commit = "aaaaaaa1234567890abcdef1234567890abcdef1"
	remoteVersion := "dev-0042-20261228-bbbbbbb"

	u := testUpdater(Config{
		Channel: "dev",
		Source:  "proxy",
		Repo:    "owner/repo",
	})
	target := u.targetName()
	digest := strings.Repeat("b", 64)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/releases/owner/repo/dev":
			_ = json.NewEncoder(w).Encode(proxyRelease{
				TagName: "dev",
				Body:    "proxy body fallback",
			})
		case "/download/owner/repo/dev/version.json":
			_ = json.NewEncoder(w).Encode(releaseManifest{
				Version:      remoteVersion,
				Commit:       testCommitFull,
				BuildTime:    "2026-12-28T00:00:00Z",
				Tag:          "dev",
				Assets:       map[string]string{target: digest},
				ReleaseNotes: "manifest notes win",
			})
		case "/download/owner/repo/dev/version.json.sig":
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected proxy path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	u.cfg = func() Config {
		return Config{
			Channel:  "dev",
			Source:   "proxy",
			ProxyURL: server.URL,
			Repo:     "owner/repo",
		}
	}

	result, err := u.CheckOnly(context.Background())
	if err != nil {
		t.Fatalf("proxy CheckOnly returned error: %v", err)
	}
	if !result.HasUpdate || result.LatestVersion != remoteVersion {
		t.Fatalf("unexpected proxy check result: %+v", result)
	}
	if result.ReleaseNotes != "manifest notes win" {
		t.Fatalf("expected manifest release_notes to override proxy body, got %q", result.ReleaseNotes)
	}

	// Missing proxy_url must fail cleanly.
	u.cfg = func() Config { return Config{Channel: "dev", Source: "proxy", ProxyURL: "", Repo: "owner/repo"} }
	if _, err := u.CheckOnly(context.Background()); err == nil {
		t.Fatal("expected error when source=proxy and proxy_url is empty")
	}
}

func TestCheckOnlyUsesFastestDialer(t *testing.T) {
	originalVersion := version.Version
	defer func() { version.Version = originalVersion }()
	version.Version = "v1.0.0"

	dialer := &recordingDialer{}
	u := testUpdater(Config{
		Channel:        "stable",
		Source:         "github",
		Repo:           "owner/repo",
		UseFastestNode: true,
		ProxyDialerTag: "proxy-pool",
	})
	target := u.targetName()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/owner/repo/releases/latest/download/version.json":
			_ = json.NewEncoder(w).Encode(releaseManifest{
				Version:   "v1.4.0",
				Commit:    testCommitFull,
				BuildTime: "2026-12-28T00:00:00Z",
				Tag:       "v1.4.0",
				Assets:    map[string]string{target: strings.Repeat("c", 64)},
			})
		case "/owner/repo/releases/download/v1.4.0/version.json.sig":
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	withGitHubBaseURL(t, server.URL)

	u.SetDialerProvider(func(tag string, fastest bool) (NetDialer, bool) {
		if tag != "proxy-pool" || !fastest {
			t.Fatalf("unexpected dialer request: tag=%q fastest=%v", tag, fastest)
		}
		return dialer, true
	})

	result, err := u.CheckOnly(context.Background())
	if err != nil {
		t.Fatalf("CheckOnly returned error: %v", err)
	}
	if !result.HasUpdate {
		t.Fatalf("expected update to be available")
	}
	if dialer.calls.Load() == 0 {
		t.Fatalf("expected HTTP request to use injected fastest dialer")
	}
}

func TestPerformUpdateWithUnifiedSHA256SUMSAndEd25519Signatures(t *testing.T) {
	originalVersion := version.Version
	originalCommit := version.Commit
	defer func() {
		version.Version = originalVersion
		version.Commit = originalCommit
	}()
	version.Version = "dev-0007-20260401-aaaaaaa"
	version.Commit = "aaaaaaa1234567890abcdef1234567890abcdef1"

	pubKey, privKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	withSigningPublicKeyHex(t, hex.EncodeToString(pubKey))

	cfg := Config{
		Channel: "dev",
		Source:  "github",
		Repo:    "owner/repo",
	}
	dataDir := t.TempDir()
	u := New(
		func() Config { return cfg },
		func() string { return dataDir },
		log.New(io.Discard, "", 0),
		RestartHooks{},
	)

	tag := "dev"
	remoteVersion := "dev-0042-20261228-bbbbbbb"
	targetName := u.targetName()
	binary := []byte("signed new binary payload")
	sum := fmt.Sprintf("%x", sha256.Sum256(binary))
	sumsBody := []byte(sum + "  " + targetName + "\n" + strings.Repeat("d", 64) + "  " + targetName + ".tar.gz\n")
	manifestBytes, err := json.Marshal(releaseManifest{
		Version:      remoteVersion,
		Commit:       testCommitFull,
		BuildTime:    "2026-12-28T00:00:00Z",
		Tag:          tag,
		Assets:       map[string]string{targetName: sum, targetName + ".tar.gz": strings.Repeat("d", 64)},
		ReleaseNotes: "### Features\n- signed update",
	})
	if err != nil {
		t.Fatal(err)
	}

	manifestSig := base64.StdEncoding.EncodeToString(ed25519.Sign(privKey, manifestBytes)) + "\n"
	sumsSig := base64.StdEncoding.EncodeToString(ed25519.Sign(privKey, sumsBody)) + "\n"
	var badSig atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/owner/repo/releases/download/dev/version.json":
			_, _ = w.Write(manifestBytes)
		case "/owner/repo/releases/download/dev/version.json.sig":
			if badSig.Load() {
				_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + "\n"))
				return
			}
			_, _ = w.Write([]byte(manifestSig))
		case "/owner/repo/releases/download/dev/SHA256SUMS":
			_, _ = w.Write(sumsBody)
		case "/owner/repo/releases/download/dev/SHA256SUMS.sig":
			_, _ = w.Write([]byte(sumsSig))
		case "/owner/repo/releases/download/dev/" + targetName:
			_, _ = w.Write(binary)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	withGitHubBaseURL(t, server.URL)

	// Bad signature MUST be strictly rejected.
	badSig.Store(true)
	if _, err := u.CheckOnly(context.Background()); err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("expected bad signature to be rejected, got: %v", err)
	}

	// Valid signature succeeds end-to-end.
	badSig.Store(false)
	u.performUpdate(context.Background())

	status := u.Status()
	if status.State != "ready" {
		t.Fatalf("expected update ready, got %q: %s", status.State, status.Error)
	}
	if status.LatestVersion != remoteVersion || u.pendingTag != tag || u.pendingHash != sum {
		t.Fatalf("unexpected pending state: latest=%q tag=%q hash=%q", status.LatestVersion, u.pendingTag, u.pendingHash)
	}
	got, err := os.ReadFile(u.pendingBinaryPath)
	if err != nil || string(got) != string(binary) {
		t.Fatalf("pending binary content mismatch: %v", err)
	}
}

func TestVerifyFileDigestRejectsTamperedBinary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "easy-proxies-staged")
	content := []byte("original verified binary")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(content))
	if err := verifyFileDigest(path, sum); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
	if err := os.WriteFile(path, []byte("tampered after download"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyFileDigest(path, sum); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("tampered binary was not rejected: %v", err)
	}
}

func TestParseChecksumSumsValidation(t *testing.T) {
	goodHash := strings.Repeat("a", 64)
	body := []byte(goodHash + "  easy-proxies-linux-amd64\n" + strings.Repeat("b", 64) + "  easy-proxies-linux-amd64.tar.gz\n")
	got, err := parseChecksumSums(body, "easy-proxies-linux-amd64")
	if err != nil || got != goodHash {
		t.Fatalf("parseChecksumSums failed: got=%q err=%v", got, err)
	}

	cases := map[string][]byte{
		"missing target": []byte(goodHash + "  easy-proxies-linux-arm64\n"),
		"path prefix":    []byte(goodHash + "  dist/easy-proxies-linux-amd64\n"),
		"duplicate":      []byte(goodHash + "  easy-proxies-linux-amd64\n" + goodHash + "  easy-proxies-linux-amd64\n"),
		"extra column":   []byte(goodHash + "  easy-proxies-linux-amd64 extra\n"),
		"short hash":     []byte("deadbeef  easy-proxies-linux-amd64\n"),
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseChecksumSums(tc, "easy-proxies-linux-amd64"); err == nil {
				t.Fatalf("expected %s to fail", name)
			}
		})
	}
}

func TestApplyPendingMovesToApplyingBeforeAsyncRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	u := testUpdater(Config{})
	u.bgCtx = ctx
	u.hooks.BeforeExec = func(tag string) error {
		return context.Canceled
	}
	u.status.State = "ready"
	u.pendingBinaryPath = filepath.Join(t.TempDir(), "easy-proxies-new")
	u.pendingTag = "v1.2.0"
	payload := []byte("binary")
	u.pendingHash = fmt.Sprintf("%x", sha256.Sum256(payload))

	if err := os.WriteFile(u.pendingBinaryPath, payload, 0o755); err != nil {
		t.Fatalf("write pending binary: %v", err)
	}

	if err := u.ApplyPending(context.Background()); err != nil {
		t.Fatalf("ApplyPending returned error: %v", err)
	}

	status := u.Status()
	if status.State != "applying" {
		t.Fatalf("expected state applying immediately, got %q", status.State)
	}
	if status.Progress != progressApplying {
		t.Fatalf("expected applying progress %d, got %.0f", progressApplying, status.Progress)
	}
	if u.pendingBinaryPath != "" || u.pendingTag != "" || u.pendingHash != "" {
		t.Fatalf("expected pending update to be consumed")
	}

	err := u.ApplyPending(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no pending update") {
		t.Fatalf("expected duplicate apply to be rejected, got %v", err)
	}

	time.Sleep(250 * time.Millisecond)
}

type recordingDialer struct {
	calls atomic.Int32
}

func (d *recordingDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.calls.Add(1)
	var nd net.Dialer
	return nd.DialContext(ctx, network, address)
}

func testUpdater(cfg Config) *Updater {
	return New(
		func() Config { return cfg },
		func() string { return "" },
		log.New(io.Discard, "", 0),
		RestartHooks{},
	)
}

func withGitHubBaseURL(t *testing.T, baseURL string) {
	t.Helper()
	original := githubBaseURL
	githubBaseURL = baseURL
	t.Cleanup(func() {
		githubBaseURL = original
	})
}

func withSigningPublicKeyHex(t *testing.T, pubHex string) {
	t.Helper()
	original := signingPublicKeyHex
	signingPublicKeyHex = pubHex
	t.Cleanup(func() {
		signingPublicKeyHex = original
	})
}
