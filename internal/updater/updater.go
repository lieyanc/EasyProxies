package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"easy-proxies/internal/version"
)

const (
	checkTimeout             = 30 * time.Second
	downloadTimeout          = 30 * time.Minute
	maxReleaseBodySize       = 2 << 20
	maxManifestSize          = 64 << 10
	maxChecksumSize          = 64 << 10
	maxSignatureSize         = 4 << 10
	maxBinarySize      int64 = 512 << 20

	progressChecking      = 5
	progressReleaseFound  = 10
	progressDownloadStart = 10
	progressDownloadDone  = 90
	progressVerifyStart   = 92
	progressVerifyDone    = 95
	progressApplying      = 98
	progressComplete      = 100
)

var (
	githubBaseURL = "https://github.com"
	// signingPublicKeyHex holds the optional Ed25519 hex public key matching
	// GitHub secret UPDATE_SIGNING_KEY. When non-empty and a .sig file exists,
	// signatures are strictly verified; when .sig returns 404, verification
	// degrades to mandatory SHA-256.
	signingPublicKeyHex = ""
)

var (
	errReleaseNotFound  = errors.New("release not found")
	errManifestNotFound = errors.New("version manifest not found")
)

type Config struct {
	Enabled        bool          `json:"enabled"`
	Channel        string        `json:"channel"`
	CheckInterval  time.Duration `json:"check_interval"`
	Source         string        `json:"source"`
	ProxyURL       string        `json:"proxy_url"`
	Repo           string        `json:"repo"`
	UseFastestNode bool          `json:"use_fastest_node"`
	ProxyDialerTag string        `json:"proxy_dialer_tag"`
}

type Status struct {
	State            string  `json:"state"`
	CurrentVersion   string  `json:"current_version"`
	LatestVersion    string  `json:"latest_version,omitempty"`
	IsPrerelease     bool    `json:"is_prerelease"`
	Progress         float64 `json:"progress,omitempty"`
	DownloadProgress float64 `json:"download_progress,omitempty"`
	Error            string  `json:"error,omitempty"`
	LastCheck        string  `json:"last_check,omitempty"`
	ReleaseNotes     string  `json:"release_notes,omitempty"`
}

type CheckResult struct {
	HasUpdate      bool   `json:"has_update"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version,omitempty"`
	IsPrerelease   bool   `json:"is_prerelease"`
	ReleaseNotes   string `json:"release_notes,omitempty"`
	Channel        string `json:"channel"`
}

type RestartHooks struct {
	BeforeExec    func(tag string) error
	OnExecFailure func(error)
}

type NetDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type DialerProvider func(tag string, fastest bool) (NetDialer, bool)

type Updater struct {
	cfg            func() Config
	dataDir        func() string
	logger         *log.Logger
	hooks          RestartHooks
	dialerProvider DialerProvider

	mu     sync.RWMutex
	status Status

	bgCtx     context.Context
	bgStarted bool

	pendingBinaryPath string
	pendingTag        string
	pendingHash       string
}

type releaseManifest struct {
	Version      string            `json:"version"`
	Commit       string            `json:"commit"`
	BuildTime    string            `json:"build_time"`
	Tag          string            `json:"tag"`
	Assets       map[string]string `json:"assets,omitempty"`
	ReleaseNotes string            `json:"release_notes,omitempty"`
}

type releaseInfo struct {
	TagName              string
	DownloadTag          string
	Commit               string
	BuildTime            string
	Prerelease           bool
	Body                 string
	BinaryURL            string
	ChecksumURL          string
	ChecksumSigURL       string
	LegacyChecksumURL    string // TODO(ota-compat): fallback to per-file <bin>.sha256
	LegacyChecksumSigURL string // TODO(ota-compat): optional signature for legacy checksum
	ExpectedHash         string
}

type proxyRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
}

func New(cfg func() Config, dataDir func() string, logger *log.Logger, hooks RestartHooks) *Updater {
	if logger == nil {
		logger = log.Default()
	}
	return &Updater{
		cfg:     cfg,
		dataDir: dataDir,
		logger:  logger,
		hooks:   hooks,
		status: Status{
			State:          "idle",
			CurrentVersion: version.Version,
		},
	}
}

// ConfirmHealthy removes the rollback backup on Unix or writes the readiness
// marker file on Windows after the updated binary has run stably.
func (u *Updater) ConfirmHealthy() {
	cleanupSuccessfulBackup(u.logger)
}

func (u *Updater) Status() Status {
	u.mu.RLock()
	defer u.mu.RUnlock()
	s := u.status
	s.CurrentVersion = version.Version
	return s
}

func (u *Updater) SetDialerProvider(provider DialerProvider) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.dialerProvider = provider
}

func (u *Updater) CheckOnly(ctx context.Context) (CheckResult, error) {
	cfg := normalizeConfig(u.cfg())
	result := CheckResult{
		CurrentVersion: version.Version,
		Channel:        cfg.Channel,
	}

	release, hasUpdate, err := u.checkForUpdate(ctx, cfg)
	if err != nil {
		return result, err
	}

	u.mu.Lock()
	u.status.LastCheck = time.Now().UTC().Format(time.RFC3339)
	u.mu.Unlock()

	if release == nil {
		return result, nil
	}

	result.HasUpdate = hasUpdate
	result.LatestVersion = release.TagName
	result.IsPrerelease = release.Prerelease
	result.ReleaseNotes = release.Body

	u.mu.Lock()
	u.status.LatestVersion = release.TagName
	u.status.IsPrerelease = release.Prerelease
	u.status.ReleaseNotes = release.Body
	u.mu.Unlock()

	return result, nil
}

func (u *Updater) StartUpdate(_ context.Context) {
	go u.performUpdate(u.bgContext())
}

func (u *Updater) ApplyPending(_ context.Context) error {
	u.mu.Lock()
	state := u.status.State
	path := u.pendingBinaryPath
	tag := u.pendingTag
	expectedHash := u.pendingHash

	if state != "ready" || path == "" {
		u.mu.Unlock()
		return fmt.Errorf("no pending update to apply")
	}

	u.status.State = "applying"
	u.status.Progress = progressApplying
	u.status.DownloadProgress = 0
	u.pendingBinaryPath = ""
	u.pendingTag = ""
	u.pendingHash = ""
	u.mu.Unlock()

	go func() {
		time.Sleep(200 * time.Millisecond)
		if err := u.applyUpdate(path, tag, expectedHash); err != nil {
			u.notifyExecFailure(err)
			u.setError("apply failed: " + err.Error())
		}
	}()
	return nil
}

func (u *Updater) DismissPending() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State == "ready" {
		if u.pendingBinaryPath != "" {
			_ = os.Remove(u.pendingBinaryPath)
		}
		u.pendingBinaryPath = ""
		u.pendingTag = ""
		u.pendingHash = ""
		u.status.State = "idle"
		u.status.LatestVersion = ""
		u.status.Progress = 0
		u.status.DownloadProgress = 0
		u.status.Error = ""
	}
}

func (u *Updater) StartBackground(ctx context.Context) {
	cfg := normalizeConfig(u.cfg())
	u.mu.Lock()
	u.bgCtx = ctx
	if u.bgStarted {
		u.mu.Unlock()
		return
	}
	if !cfg.Enabled {
		u.mu.Unlock()
		u.logger.Printf("update: disabled")
		return
	}
	u.bgStarted = true
	u.mu.Unlock()
	u.logger.Printf("update: enabled, source=%s, channel=%s, interval=%s", cfg.Source, cfg.Channel, cfg.CheckInterval)
	go u.loop(ctx)
}

func (u *Updater) bgContext() context.Context {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.bgCtx != nil {
		return u.bgCtx
	}
	return context.Background()
}

func (u *Updater) loop(ctx context.Context) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return
	}

	u.checkAndUpdate(ctx)

	for {
		cfg := normalizeConfig(u.cfg())
		interval := cfg.CheckInterval
		if interval < time.Minute {
			interval = time.Minute
		}
		timer.Reset(interval)
		select {
		case <-timer.C:
			u.checkAndUpdate(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (u *Updater) checkAndUpdate(ctx context.Context) {
	cfg := normalizeConfig(u.cfg())
	if !cfg.Enabled {
		return
	}
	u.performUpdate(ctx)
}

func (u *Updater) performUpdate(ctx context.Context) {
	cfg := normalizeConfig(u.cfg())

	u.mu.Lock()
	if isActiveState(u.status.State) {
		u.mu.Unlock()
		return
	}
	u.status.State = "checking"
	u.status.Progress = progressChecking
	u.status.Error = ""
	u.status.DownloadProgress = 0
	u.mu.Unlock()

	release, hasUpdate, err := u.checkForUpdate(ctx, cfg)
	if err != nil {
		u.setError("check failed: " + err.Error())
		return
	}
	if release == nil || !hasUpdate {
		u.mu.Lock()
		u.status.State = "idle"
		u.status.Progress = 0
		u.status.DownloadProgress = 0
		u.status.LastCheck = time.Now().UTC().Format(time.RFC3339)
		if release != nil {
			u.status.LatestVersion = release.TagName
			u.status.IsPrerelease = release.Prerelease
			u.status.ReleaseNotes = release.Body
		}
		u.mu.Unlock()
		return
	}

	u.mu.Lock()
	u.status.LatestVersion = release.TagName
	u.status.IsPrerelease = release.Prerelease
	u.status.ReleaseNotes = release.Body
	u.status.LastCheck = time.Now().UTC().Format(time.RFC3339)
	u.status.Progress = progressReleaseFound
	u.mu.Unlock()

	binaryPath, verifiedHash, err := u.download(ctx, cfg, release)
	if err != nil {
		u.setError("download failed: " + err.Error())
		return
	}

	if cfg.Channel == "stable" {
		u.mu.Lock()
		u.status.State = "applying"
		u.status.Progress = progressApplying
		u.status.DownloadProgress = 0
		u.mu.Unlock()
		if err := u.applyUpdate(binaryPath, release.DownloadTag, verifiedHash); err != nil {
			u.notifyExecFailure(err)
			u.setError("apply failed: " + err.Error())
		}
		return
	}

	u.mu.Lock()
	u.status.State = "ready"
	u.status.Progress = progressVerifyDone
	u.status.DownloadProgress = 0
	u.pendingBinaryPath = binaryPath
	u.pendingTag = release.DownloadTag
	u.pendingHash = verifiedHash
	u.mu.Unlock()
	u.logger.Printf("update: development build %s ready, waiting for admin confirmation", release.TagName)
}

func isActiveState(state string) bool {
	return state == "checking" || state == "ready" || state == "downloading" || state == "applying"
}

func (u *Updater) setError(msg string) {
	u.logger.Printf("update: %s", msg)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status.State = "failed"
	u.status.Error = msg
	u.status.LastCheck = time.Now().UTC().Format(time.RFC3339)
}

func clampProgress(progress float64) float64 {
	if progress < 0 {
		return 0
	}
	if progress > 100 {
		return 100
	}
	return progress
}

func overallDownloadProgress(downloadProgress float64) float64 {
	downloadProgress = clampProgress(downloadProgress)
	span := progressDownloadDone - progressDownloadStart
	return progressDownloadStart + downloadProgress*float64(span)/100
}

func (u *Updater) notifyExecFailure(err error) {
	if err == nil || u.hooks.OnExecFailure == nil {
		return
	}
	u.hooks.OnExecFailure(err)
}

func (u *Updater) markApplyComplete() {
	u.mu.Lock()
	u.status.Progress = progressComplete
	u.mu.Unlock()
}

func (u *Updater) httpClient(cfg Config) (*http.Client, error) {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	if cfg.UseFastestNode {
		u.mu.RLock()
		provider := u.dialerProvider
		u.mu.RUnlock()
		if provider == nil {
			return nil, fmt.Errorf("fastest node dialer provider is not configured")
		}

		dialer, ok := provider(cfg.ProxyDialerTag, true)
		if !ok || dialer == nil {
			return nil, fmt.Errorf("fastest node dialer %q is not available", cfg.ProxyDialerTag)
		}
		transport.Proxy = nil
		transport.DialContext = dialer.DialContext
	}

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many update redirects")
			}
			return validateHTTPURL(req.URL)
		},
	}, nil
}

func validateHTTPURL(u *url.URL) error {
	if u == nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("update URL must be an absolute http(s) URL")
	}
	if u.User != nil || u.Fragment != "" {
		return fmt.Errorf("update URL must not contain credentials or a fragment")
	}
	return nil
}

func (u *Updater) checkForUpdate(ctx context.Context, cfg Config) (*releaseInfo, bool, error) {
	if cfg.Channel != "stable" && cfg.Channel != "dev" {
		return nil, false, fmt.Errorf("unsupported update channel %q", cfg.Channel)
	}
	if _, _, err := splitRepo(cfg.Repo); err != nil {
		return nil, false, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	var (
		release *releaseInfo
		err     error
	)
	switch cfg.Source {
	case "github":
		release, err = u.fetchReleaseFromGitHub(checkCtx, cfg)
	case "proxy":
		release, err = u.fetchReleaseViaProxy(checkCtx, cfg)
	default:
		return nil, false, fmt.Errorf("unsupported update source %q", cfg.Source)
	}
	if err != nil || release == nil {
		return release, false, err
	}
	if !u.isNewer(release.TagName, release.Commit, cfg.Channel) {
		u.logger.Printf("update: already up to date (%s)", release.TagName)
		return release, false, nil
	}
	return release, true, nil
}

func (u *Updater) fetchReleaseFromGitHub(ctx context.Context, cfg Config) (*releaseInfo, error) {
	base := strings.TrimRight(githubBaseURL, "/") + "/" + cfg.Repo + "/releases"
	downloadTag := "dev"
	manifestURL := base + "/download/dev/version.json"
	if cfg.Channel == "stable" {
		downloadTag = ""
		manifestURL = base + "/latest/download/version.json"
	}

	manifest, err := u.fetchManifest(ctx, cfg, manifestURL, func(m releaseManifest) string {
		tag := strings.TrimSpace(m.Tag)
		if tag == "" && cfg.Channel == "dev" {
			tag = "dev"
		}
		return base + "/download/" + url.PathEscape(tag) + "/version.json.sig"
	})
	if errors.Is(err, errManifestNotFound) {
		if cfg.Channel == "stable" {
			// TODO(ota-compat): older stable releases predate version.json; resolve
			// latest tag from GitHub's /releases/latest redirect (without REST API).
			return u.fetchLegacyStableFromGitHubRedirect(ctx, cfg, base)
		}
		u.logger.Printf("update: no dev release metadata found for repo %s", cfg.Repo)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateManifestForChannel(manifest, cfg.Channel); err != nil {
		return nil, err
	}
	if cfg.Channel == "stable" {
		downloadTag = manifest.Tag
	}

	assetBase := base + "/download/" + url.PathEscape(downloadTag) + "/"
	return u.releaseFromManifest(manifest, cfg.Channel, assetBase, "")
}

// TODO(ota-compat): remove once all active stable releases ship version.json.
func (u *Updater) fetchLegacyStableFromGitHubRedirect(ctx context.Context, cfg Config, releasesBase string) (*releaseInfo, error) {
	latestURL := releasesBase + "/latest"
	u.logger.Printf("update: version.json returned 404; falling back to legacy release redirect %s", latestURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "easy-proxies-ota")

	client, err := u.httpClient(cfg)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return nil, fmt.Errorf("legacy latest release lookup returned status %d", resp.StatusCode)
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return nil, fmt.Errorf("legacy latest release redirect missing Location header")
	}
	locURL, err := url.Parse(loc)
	if err != nil {
		return nil, fmt.Errorf("parse legacy release redirect: %w", err)
	}
	const marker = "/releases/tag/"
	idx := strings.Index(locURL.Path, marker)
	if idx < 0 {
		return nil, fmt.Errorf("unexpected legacy release redirect path %q", locURL.Path)
	}
	tag := strings.Trim(strings.TrimSpace(locURL.Path[idx+len(marker):]), "/")
	if _, err := sanitizePathPart(tag); err != nil {
		return nil, fmt.Errorf("invalid legacy release tag: %w", err)
	}
	if !strings.HasPrefix(tag, "v") {
		return nil, fmt.Errorf("legacy release tag %q is not a stable semver tag", tag)
	}
	if _, ok := parseSemver(strings.TrimPrefix(tag, "v")); !ok {
		return nil, fmt.Errorf("legacy release tag %q is not a valid semver tag", tag)
	}

	assetBase := releasesBase + "/download/" + url.PathEscape(tag) + "/"
	return u.legacyReleaseInfo(tag, assetBase, ""), nil
}

func (u *Updater) fetchReleaseViaProxy(ctx context.Context, cfg Config) (*releaseInfo, error) {
	if strings.TrimSpace(cfg.ProxyURL) == "" {
		return nil, fmt.Errorf("update proxy_url is required when source is proxy")
	}
	parsedProxy, err := url.Parse(cfg.ProxyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid update proxy_url: %w", err)
	}
	if err := validateHTTPURL(parsedProxy); err != nil {
		return nil, fmt.Errorf("invalid update proxy_url: %w", err)
	}

	owner, repo, err := splitRepo(cfg.Repo)
	if err != nil {
		return nil, err
	}
	lookupTag := "dev"
	if cfg.Channel == "stable" {
		lookupTag = "latest"
	}

	apiURL := cfg.ProxyURL + "/api/releases/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/" + lookupTag
	body, err := u.httpGet(ctx, cfg, apiURL, maxReleaseBodySize)
	if errors.Is(err, errReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fetch proxy release: %w", err)
	}
	var meta proxyRelease
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, fmt.Errorf("decode proxy release: %w", err)
	}

	downloadTag := "dev"
	if cfg.Channel == "stable" {
		downloadTag = strings.TrimSpace(meta.TagName)
		if _, err := sanitizePathPart(downloadTag); err != nil {
			return nil, fmt.Errorf("invalid proxy release tag: %w", err)
		}
	} else if tag := strings.TrimSpace(meta.TagName); tag != "" && tag != "dev" {
		return nil, fmt.Errorf("proxy development release tag must be dev, got %q", meta.TagName)
	}

	assetBase := cfg.ProxyURL + "/download/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/" + url.PathEscape(downloadTag) + "/"
	manifest, err := u.fetchManifest(ctx, cfg, assetBase+"version.json", func(releaseManifest) string {
		return assetBase + "version.json.sig"
	})
	if errors.Is(err, errManifestNotFound) && cfg.Channel == "stable" {
		// TODO(ota-compat): older stable releases hosted behind proxy lack version.json
		if strings.HasPrefix(downloadTag, "v") {
			if _, ok := parseSemver(strings.TrimPrefix(downloadTag, "v")); ok {
				u.logger.Printf("update: proxy version.json returned 404 for %s; falling back to legacy assets", downloadTag)
				return u.legacyReleaseInfo(downloadTag, assetBase, meta.Body), nil
			}
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if err := validateManifestForChannel(manifest, cfg.Channel); err != nil {
		return nil, err
	}
	if manifest.Tag != downloadTag {
		return nil, fmt.Errorf("manifest tag %q does not match release tag %q", manifest.Tag, downloadTag)
	}
	return u.releaseFromManifest(manifest, cfg.Channel, assetBase, meta.Body)
}

// TODO(ota-compat): remove once all active releases include version.json and SHA256SUMS.
func (u *Updater) legacyReleaseInfo(tag, assetBase, notes string) *releaseInfo {
	target := u.targetName()
	return &releaseInfo{
		TagName:              tag,
		DownloadTag:          tag,
		Prerelease:           false,
		Body:                 notes,
		BinaryURL:            assetBase + url.PathEscape(target),
		ChecksumURL:          assetBase + url.PathEscape("SHA256SUMS"),
		ChecksumSigURL:       assetBase + url.PathEscape("SHA256SUMS.sig"),
		LegacyChecksumURL:    assetBase + url.PathEscape(target+".sha256"),
		LegacyChecksumSigURL: assetBase + url.PathEscape(target+".sha256.sig"),
	}
}

func (u *Updater) releaseFromManifest(manifest releaseManifest, channel, assetBase, fallbackNotes string) (*releaseInfo, error) {
	target := u.targetName()
	var expectedHash string
	if len(manifest.Assets) > 0 {
		digest, ok := manifest.Assets[target]
		if !ok {
			return nil, fmt.Errorf("manifest does not contain target %q", target)
		}
		expectedHash = strings.ToLower(digest)
	}

	notes := fallbackNotes
	if strings.TrimSpace(manifest.ReleaseNotes) != "" {
		notes = manifest.ReleaseNotes
	}

	return &releaseInfo{
		TagName:              manifest.Version,
		DownloadTag:          manifest.Tag,
		Commit:               manifest.Commit,
		BuildTime:            manifest.BuildTime,
		Prerelease:           channel == "dev",
		Body:                 notes,
		BinaryURL:            assetBase + url.PathEscape(target),
		ChecksumURL:          assetBase + url.PathEscape("SHA256SUMS"),
		ChecksumSigURL:       assetBase + url.PathEscape("SHA256SUMS.sig"),
		LegacyChecksumURL:    assetBase + url.PathEscape(target+".sha256"),
		LegacyChecksumSigURL: assetBase + url.PathEscape(target+".sha256.sig"),
		ExpectedHash:         expectedHash,
	}, nil
}

func (u *Updater) fetchManifest(
	ctx context.Context,
	cfg Config,
	manifestURL string,
	signatureURL func(releaseManifest) string,
) (releaseManifest, error) {
	u.logger.Printf("update: checking manifest %s", manifestURL)
	body, err := u.httpGet(ctx, cfg, manifestURL, maxManifestSize)
	if err != nil {
		if errors.Is(err, errReleaseNotFound) {
			return releaseManifest{}, errManifestNotFound
		}
		return releaseManifest{}, err
	}
	var manifest releaseManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return releaseManifest{}, fmt.Errorf("decode version manifest: %w", err)
	}
	if err := validateManifest(manifest); err != nil {
		return releaseManifest{}, err
	}
	if err := u.verifyOptionalSignature(ctx, cfg, body, signatureURL(manifest)); err != nil {
		return releaseManifest{}, fmt.Errorf("verify version manifest: %w", err)
	}
	return manifest, nil
}

func validateManifest(manifest releaseManifest) error {
	if _, err := sanitizePathPart(manifest.Version); err != nil {
		return fmt.Errorf("invalid manifest version: %w", err)
	}
	if _, err := sanitizePathPart(manifest.Tag); err != nil {
		return fmt.Errorf("invalid manifest tag: %w", err)
	}
	commit := strings.TrimSpace(manifest.Commit)
	if len(manifest.Assets) > 0 {
		if (len(commit) != 40 && len(commit) != 64) || !isHexCommit(commit) {
			return fmt.Errorf("manifest commit must be a full hexadecimal Git commit")
		}
		if len(manifest.Assets) > 64 {
			return fmt.Errorf("manifest assets exceed maximum entry count")
		}
		for name, digest := range manifest.Assets {
			if _, err := sanitizePathPart(name); err != nil || !strings.HasPrefix(name, "easy-proxies-") {
				return fmt.Errorf("manifest contains invalid asset name %q", name)
			}
			if len(digest) != sha256.Size*2 {
				return fmt.Errorf("manifest asset %q has invalid sha256 digest length", name)
			}
			if _, err := hex.DecodeString(digest); err != nil {
				return fmt.Errorf("manifest asset %q has invalid sha256 digest: %w", name, err)
			}
		}
	} else {
		// TODO(ota-compat): legacy dev version.json omitted assets and used 7-char short commit
		if len(commit) < 7 || len(commit) > 64 || !isHexCommit(commit) {
			return fmt.Errorf("manifest commit must be a hexadecimal Git commit")
		}
	}
	if len(manifest.BuildTime) > 128 {
		return fmt.Errorf("manifest build time is too long")
	}
	return nil
}

func validateManifestForChannel(manifest releaseManifest, channel string) error {
	switch channel {
	case "stable":
		if manifest.Tag != manifest.Version {
			return fmt.Errorf("stable manifest version %q does not match tag %q", manifest.Version, manifest.Tag)
		}
		if !strings.HasPrefix(manifest.Version, "v") {
			return fmt.Errorf("stable manifest contains invalid semantic version %q", manifest.Version)
		}
		if _, ok := parseSemver(strings.TrimPrefix(manifest.Version, "v")); !ok {
			return fmt.Errorf("stable manifest contains invalid semantic version %q", manifest.Version)
		}
	case "dev":
		if manifest.Tag != "dev" {
			return fmt.Errorf("development manifest tag must be dev, got %q", manifest.Tag)
		}
		_, tagCommit := parseDevTag(manifest.Version)
		if tagCommit == "" {
			return fmt.Errorf("development manifest contains invalid version %q", manifest.Version)
		}
		if manifestCommit := normalizeCommit(manifest.Commit); manifestCommit == "" || manifestCommit != tagCommit {
			return fmt.Errorf("development manifest commit %q does not match version %q", manifest.Commit, manifest.Version)
		}
	default:
		return fmt.Errorf("unsupported update channel %q", channel)
	}
	return nil
}

func (u *Updater) httpGet(ctx context.Context, cfg Config, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if err := validateHTTPURL(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "easy-proxies-ota")

	client, err := u.httpClient(cfg)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, errReleaseNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned status %d", rawURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response from %s exceeds %d bytes", rawURL, limit)
	}
	return body, nil
}

// verifyOptionalSignature checks Ed25519 signatures when present and a public
// key is embedded. A missing signature (404) degrades to mandatory SHA-256;
// transport errors and invalid signatures are strictly rejected.
func (u *Updater) verifyOptionalSignature(ctx context.Context, cfg Config, message []byte, signatureURL string) error {
	encoded, err := u.httpGet(ctx, cfg, signatureURL, maxSignatureSize)
	if errors.Is(err, errReleaseNotFound) {
		u.logger.Printf("update: signature unavailable; using SHA-256 verification (%s)", signatureURL)
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetch signature: %w", err)
	}
	if strings.TrimSpace(signingPublicKeyHex) == "" {
		u.logger.Printf("update: signature found (%s) but no public key is embedded in this build; using SHA-256 verification", signatureURL)
		return nil
	}
	return verifySignature(message, encoded)
}

func verifySignature(message, encodedSignature []byte) error {
	publicKey, err := hex.DecodeString(strings.TrimSpace(signingPublicKeyHex))
	if err != nil || len(publicKey) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid embedded update signing public key")
	}
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encodedSignature)))
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}
	if len(signature) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(publicKey), message, signature) {
		return fmt.Errorf("signature verification failed")
	}
	return nil
}

func (u *Updater) isNewer(remoteVersion, remoteCommit, channel string) bool {
	current := version.Version
	if current == "dev" {
		return true
	}
	if channel == "stable" {
		return semverGreater(remoteVersion, current)
	}

	remoteRun, remoteTagSHA := parseDevTag(remoteVersion)
	localRun, localTagSHA := parseDevTag(current)
	if remoteRun > 0 && localRun > 0 {
		if remoteTagSHA == localTagSHA {
			return false
		}
		return remoteRun > localRun
	}

	remoteSHA := normalizeCommit(remoteCommit)
	localSHA := normalizeCommit(version.Commit)
	if remoteSHA != "" && localSHA != "" {
		return remoteSHA != localSHA
	}

	u.logger.Printf("update: cannot compare versions current=%s remote=%s, skipping", current, remoteVersion)
	return false
}

func normalizeCommit(commit string) string {
	commit = strings.TrimSpace(commit)
	if commit == "" || strings.EqualFold(commit, "unknown") {
		return ""
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	return strings.ToLower(commit)
}

func semverGreater(a, b string) bool {
	av, aok := parseSemver(strings.TrimPrefix(a, "v"))
	bv, bok := parseSemver(strings.TrimPrefix(b, "v"))
	if !aok || !bok {
		return false
	}
	for i := 0; i < 3; i++ {
		if av[i] != bv[i] {
			return av[i] > bv[i]
		}
	}
	return false
}

func parseSemver(value string) ([3]int, bool) {
	var result [3]int
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return result, false
	}
	for i, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return result, false
		}
		for _, char := range part {
			if char < '0' || char > '9' {
				return result, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return result, false
		}
		result[i] = n
	}
	return result, true
}

func parseDevTag(tag string) (runNumber int, sha string) {
	parts := strings.Split(tag, "-")
	if len(parts) != 4 || parts[0] != "dev" || len(parts[1]) < 4 {
		return 0, ""
	}
	for _, char := range parts[1] {
		if char < '0' || char > '9' {
			return 0, ""
		}
	}
	runNumber, err := strconv.Atoi(parts[1])
	if err != nil || runNumber <= 0 || len(parts[2]) != 8 {
		return 0, ""
	}
	if _, err := time.Parse("20060102", parts[2]); err != nil {
		return 0, ""
	}
	sha = strings.ToLower(parts[3])
	if len(sha) != 7 {
		return 0, ""
	}
	for _, char := range sha {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f')) {
			return 0, ""
		}
	}
	return runNumber, sha
}

func isHexCommit(value string) bool {
	for _, char := range value {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return value != ""
}

func (u *Updater) targetName() string {
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	target := goos + "-" + goarch
	if goos == "linux" && goarch == "arm" {
		target = "linux-armv7"
	}

	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	return "easy-proxies-" + target + ext
}

func (u *Updater) download(ctx context.Context, cfg Config, release *releaseInfo) (string, string, error) {
	u.mu.Lock()
	u.status.State = "downloading"
	u.status.Progress = progressDownloadStart
	u.status.DownloadProgress = 0
	u.mu.Unlock()

	downloadCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	target := u.targetName()
	expectedHash, err := u.fetchAndVerifyExpectedHash(downloadCtx, cfg, release, target)
	if err != nil {
		return "", "", err
	}

	updateDir := filepath.Join(u.dataDir(), "updates")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create update dir: %w", err)
	}
	safeTag, err := sanitizePathPart(release.TagName)
	if err != nil {
		return "", "", fmt.Errorf("invalid release version: %w", err)
	}
	ext := filepath.Ext(target)
	finalPath := filepath.Join(updateDir, "easy-proxies-"+safeTag+ext)

	tmp, err := os.CreateTemp(updateDir, ".easy-proxies-download-*")
	if err != nil {
		return "", "", fmt.Errorf("create update temp file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", err
	}
	defer os.Remove(tmpPath)

	actualHash, err := u.downloadFile(downloadCtx, cfg, release.BinaryURL, tmpPath)
	if err != nil {
		return "", "", fmt.Errorf("download binary: %w", err)
	}

	u.mu.Lock()
	u.status.Progress = progressVerifyStart
	u.mu.Unlock()

	if !strings.EqualFold(actualHash, expectedHash) {
		return "", "", fmt.Errorf("sha256 mismatch: expected %s, got %s", expectedHash, actualHash)
	}
	u.logger.Printf("update: SHA256 verified for %s", release.TagName)

	u.mu.Lock()
	u.status.Progress = progressVerifyDone
	u.mu.Unlock()

	if err := os.Remove(finalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("remove stale update: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return "", "", fmt.Errorf("finalize update: %w", err)
	}

	u.logger.Printf("update: downloaded %s to %s", release.TagName, finalPath)
	return finalPath, expectedHash, nil
}

func (u *Updater) fetchAndVerifyExpectedHash(ctx context.Context, cfg Config, release *releaseInfo, target string) (string, error) {
	checksumBody, err := u.httpGet(ctx, cfg, release.ChecksumURL, maxChecksumSize)
	sigURL := release.ChecksumSigURL
	if errors.Is(err, errReleaseNotFound) && release.LegacyChecksumURL != "" {
		// TODO(ota-compat): older releases ship per-file <bin>.sha256 instead of unified SHA256SUMS
		u.logger.Printf("update: SHA256SUMS returned 404; falling back to legacy checksum %s", release.LegacyChecksumURL)
		checksumBody, err = u.httpGet(ctx, cfg, release.LegacyChecksumURL, maxChecksumSize)
		sigURL = release.LegacyChecksumSigURL
	}
	if err != nil {
		return "", fmt.Errorf("fetch sha256: %w", err)
	}
	if sigURL != "" {
		if err := u.verifyOptionalSignature(ctx, cfg, checksumBody, sigURL); err != nil {
			return "", fmt.Errorf("verify checksum signature: %w", err)
		}
	}

	expectedHash, err := parseChecksumSums(checksumBody, target)
	if err != nil {
		return "", err
	}
	if release.ExpectedHash != "" && !strings.EqualFold(expectedHash, release.ExpectedHash) {
		return "", fmt.Errorf("checksum for %s does not match manifest", target)
	}
	return strings.ToLower(expectedHash), nil
}

// parseChecksumSums parses unified SHA256SUMS (or single-line legacy .sha256)
// strictly requiring 64-hex digests, exact bare filenames, and no duplicates.
func parseChecksumSums(body []byte, target string) (string, error) {
	seen := make(map[string]struct{})
	var matched string
	for lineNo, rawLine := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", fmt.Errorf("invalid sha256 line %d format", lineNo+1)
		}
		hash := strings.ToLower(fields[0])
		if len(hash) != sha256.Size*2 {
			return "", fmt.Errorf("invalid sha256 digest length on line %d", lineNo+1)
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return "", fmt.Errorf("invalid sha256 digest on line %d: %w", lineNo+1, err)
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" || strings.ContainsAny(name, `/\`) {
			return "", fmt.Errorf("invalid sha256 filename %q on line %d", name, lineNo+1)
		}
		if _, dup := seen[name]; dup {
			return "", fmt.Errorf("duplicate sha256 entry for %q", name)
		}
		seen[name] = struct{}{}
		if name == target {
			matched = hash
		}
	}
	if len(seen) == 0 {
		return "", fmt.Errorf("empty sha256 file")
	}
	if matched == "" {
		return "", fmt.Errorf("sha256 checksum file does not contain target %q", target)
	}
	return matched, nil
}

func (u *Updater) downloadFile(ctx context.Context, cfg Config, rawURL, destPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	if err := validateHTTPURL(req.URL); err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "easy-proxies-ota")

	client, err := u.httpClient(cfg)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBinarySize {
		return "", fmt.Errorf("binary exceeds maximum size of %d bytes", maxBinarySize)
	}

	f, err := os.OpenFile(destPath, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	succeeded := false
	defer func() {
		_ = f.Close()
		if !succeeded {
			_ = os.Remove(destPath)
		}
	}()

	hash := sha256.New()
	limited := &io.LimitedReader{R: resp.Body, N: maxBinarySize + 1}
	buf := make([]byte, 32*1024)
	var written int64
	var lastProgress float64
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				return "", wErr
			}
			_, _ = hash.Write(buf[:n])
			written += int64(n)
			if written > maxBinarySize {
				return "", fmt.Errorf("binary exceeds maximum size of %d bytes", maxBinarySize)
			}
			if resp.ContentLength > 0 {
				progress := float64(written) / float64(resp.ContentLength) * 100
				if progress-lastProgress >= 1 || progress >= 100 {
					u.mu.Lock()
					u.status.DownloadProgress = clampProgress(progress)
					u.status.Progress = overallDownloadProgress(progress)
					u.mu.Unlock()
					lastProgress = progress
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", readErr
		}
	}

	if resp.ContentLength >= 0 && written != resp.ContentLength {
		return "", fmt.Errorf("binary size mismatch: expected %d bytes, got %d", resp.ContentLength, written)
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	succeeded = true

	u.mu.Lock()
	u.status.DownloadProgress = progressComplete
	u.status.Progress = overallDownloadProgress(progressComplete)
	u.mu.Unlock()
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// verifyFileDigest re-hashes the staged/downloaded binary right before install
// to close the TOCTOU window between download verification and execution.
func verifyFileDigest(path, expected string) error {
	expected = strings.TrimSpace(expected)
	if len(expected) != sha256.Size*2 {
		return fmt.Errorf("missing or malformed expected digest for %s", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open binary for verification: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, maxBinarySize)); err != nil {
		return fmt.Errorf("hash binary for verification: %w", err)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("sha256 mismatch before install: expected %s, got %s", expected, actual)
	}
	return nil
}

func (u *Updater) applyUpdate(newBinaryPath, tag, expectedHash string) error {
	u.mu.Lock()
	u.status.State = "applying"
	u.status.Progress = progressApplying
	u.mu.Unlock()
	return u.replaceProcess(newBinaryPath, tag, expectedHash)
}

func normalizeConfig(cfg Config) Config {
	cfg.Channel = strings.ToLower(strings.TrimSpace(cfg.Channel))
	if cfg.Channel == "" {
		cfg.Channel = "stable"
	}
	if cfg.Channel != "stable" {
		cfg.Channel = "dev"
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = time.Hour
	}
	cfg.Source = strings.ToLower(strings.TrimSpace(cfg.Source))
	if cfg.Source == "" {
		cfg.Source = "github"
	}
	cfg.ProxyURL = strings.TrimRight(strings.TrimSpace(cfg.ProxyURL), "/")
	cfg.Repo = strings.Trim(strings.TrimSpace(cfg.Repo), "/")
	if cfg.Repo == "" {
		cfg.Repo = "lieyanc/easy-proxies"
	}
	cfg.ProxyDialerTag = strings.TrimSpace(cfg.ProxyDialerTag)
	if cfg.ProxyDialerTag == "" {
		cfg.ProxyDialerTag = "proxy-pool"
	}
	return cfg
}

func sanitizePathPart(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 || value == "." || value == ".." {
		return "", fmt.Errorf("unsafe path component %q", value)
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return "", fmt.Errorf("unsafe character in path component %q", value)
	}
	return value, nil
}

func splitRepo(repo string) (string, string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("update repo must be owner/name")
	}
	owner, err := sanitizePathPart(parts[0])
	if err != nil {
		return "", "", fmt.Errorf("invalid repository owner: %w", err)
	}
	name, err := sanitizePathPart(parts[1])
	if err != nil {
		return "", "", fmt.Errorf("invalid repository name: %w", err)
	}
	return owner, name, nil
}

func copyFileContents(source string, destination *os.File) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	if _, err := io.Copy(destination, input); err != nil {
		return err
	}
	return destination.Sync()
}
