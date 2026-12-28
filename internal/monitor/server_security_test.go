package monitor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"easy-proxies/internal/config"
)

func newTestSettingsServer(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := `mode: pool
external_ip: 203.0.113.5
listener:
  address: 0.0.0.0
  port: 2323
  username: pooluser
  password: super-secret-listener-pass
multi_port:
  address: 0.0.0.0
  base_port: 24000
  username: mpuser
  password: super-secret-multiport-pass
management:
  enabled: true
  listen: 127.0.0.1:9091
  probe_target: www.apple.com:80
  password: super-secret-mgmt-pass
update:
  enabled: false
  channel: stable
  check_interval: 1h
  source: github
  proxy_url: ""
  repo: lieyanc/easy-proxies
  use_fastest_node: true
nodes:
  - name: node-a
    uri: "vless://secret-uuid@example.com:443?security=reality&pbk=secret-pbk#node-a"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	srv := &Server{
		cfgSrc: cfg,
		logger: log.New(io.Discard, "", 0),
	}
	srv.SetConfig(cfg)
	return srv, cfg
}

func TestGetSettingsNeverReturnsPlaintextPasswords(t *testing.T) {
	srv, _ := newTestSettingsServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	resp := httptest.NewRecorder()
	srv.handleSettings(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	bodyStr := resp.Body.String()
	for _, secret := range []string{
		"super-secret-listener-pass",
		"super-secret-multiport-pass",
		"super-secret-mgmt-pass",
		"proxy_base_url",
	} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("GET /api/settings leaked forbidden field/secret %q in %s", secret, bodyStr)
		}
	}

	var payload map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"has_listener_password", "has_multi_port_password", "has_management_password"} {
		if payload[flag] != true {
			t.Fatalf("expected %s=true, got %v", flag, payload[flag])
		}
	}
	for _, section := range []string{"listener", "multi_port", "management"} {
		sec, ok := payload[section].(map[string]any)
		if !ok {
			t.Fatalf("missing section %s", section)
		}
		if _, leaked := sec["password"]; leaked {
			t.Fatalf("section %s must not contain plaintext password key", section)
		}
		if sec["has_password"] != true {
			t.Fatalf("section %s expected has_password=true, got %v", section, sec["has_password"])
		}
	}

	upd, ok := payload["update"].(map[string]any)
	if !ok {
		t.Fatal("missing update section")
	}
	if upd["source"] != "github" || upd["proxy_url"] != "" || upd["use_fastest_node"] != true {
		t.Fatalf("unexpected update settings: %v", upd)
	}
}

func TestPutSettingsPreservesBlankPasswordsAndSupportsExplicitClearAndPartialUpdate(t *testing.T) {
	srv, cfg := newTestSettingsServer(t)

	// 1. Partial update touching only OTA settings must preserve external_ip and all passwords.
	req := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{
		"update": {
			"enabled": true,
			"channel": "dev",
			"check_interval": "30m",
			"source": "proxy",
			"proxy_url": "https://mirror.example.com/",
			"repo": "owner/repo",
			"use_fastest_node": true
		}
	}`))
	resp := httptest.NewRecorder()
	srv.handleSettings(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("partial OTA update failed: status=%d body=%s", resp.Code, resp.Body.String())
	}
	if cfg.ExternalIP != "203.0.113.5" {
		t.Fatalf("partial update wiped external_ip: %q", cfg.ExternalIP)
	}
	if cfg.Listener.Password != "super-secret-listener-pass" ||
		cfg.MultiPort.Password != "super-secret-multiport-pass" ||
		cfg.Management.Password != "super-secret-mgmt-pass" {
		t.Fatal("partial update modified existing passwords")
	}
	if cfg.Update.Source != "proxy" || cfg.Update.ProxyURL != "https://mirror.example.com" {
		t.Fatalf("unexpected updated OTA config: %+v", cfg.Update)
	}

	// 2. Empty password fields keep existing passwords; clear_password explicitly clears.
	req = httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{
		"listener": {"address":"0.0.0.0","port":2323,"username":"pooluser","password":""},
		"multi_port": {"address":"0.0.0.0","base_port":24000,"username":"mpuser","clear_password":true},
		"management": {"listen":"127.0.0.1:9091","password":"new-mgmt-password"}
	}`))
	resp = httptest.NewRecorder()
	srv.handleSettings(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("password update failed: status=%d body=%s", resp.Code, resp.Body.String())
	}
	if cfg.Listener.Password != "super-secret-listener-pass" {
		t.Fatalf("blank listener password should preserve existing secret, got %q", cfg.Listener.Password)
	}
	if cfg.MultiPort.Password != "" {
		t.Fatalf("clear_password should empty multi_port password, got %q", cfg.MultiPort.Password)
	}
	if cfg.Management.Password != "new-mgmt-password" {
		t.Fatalf("management password not updated, got %q", cfg.Management.Password)
	}

	// 3. Invalid proxy source without proxy_url must be rejected with 400.
	req = httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{
		"update": {"source": "proxy", "proxy_url": ""}
	}`))
	resp = httptest.NewRecorder()
	srv.handleSettings(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for proxy source without proxy_url, got %d: %s", resp.Code, resp.Body.String())
	}
}

type memoryNodeManager struct {
	nodes []config.NodeConfig
}

func (m *memoryNodeManager) ListConfigNodes(context.Context) ([]config.NodeConfig, error) {
	out := make([]config.NodeConfig, len(m.nodes))
	copy(out, m.nodes)
	return out, nil
}

func (m *memoryNodeManager) CreateNode(_ context.Context, node config.NodeConfig) (config.NodeConfig, error) {
	m.nodes = append(m.nodes, node)
	return node, nil
}

func (m *memoryNodeManager) UpdateNode(_ context.Context, name string, node config.NodeConfig) (config.NodeConfig, error) {
	for i := range m.nodes {
		if m.nodes[i].Name == name {
			m.nodes[i] = node
			return node, nil
		}
	}
	return config.NodeConfig{}, ErrNodeNotFound
}

func (m *memoryNodeManager) DeleteNode(context.Context, string) error { return nil }
func (m *memoryNodeManager) TriggerReload(context.Context) error       { return nil }

func TestConfigNodesSanitizeCredentialsAndPreserveOnEdit(t *testing.T) {
	vmessJSON := `{"v":"2","ps":"vm-node","add":"vm.example.com","port":"443","id":"secret-vmess-uuid"}`
	vmessURI := "vmess://" + base64.StdEncoding.EncodeToString([]byte(vmessJSON))

	nm := &memoryNodeManager{
		nodes: []config.NodeConfig{
			{
				Name:     "node-1",
				URI:      "hysteria2://hy2-secret-pass@hy2.example.com:443?obfs=salamander&obfs-password=obfs-secret#node-1",
				Port:     24001,
				Username: "mpuser",
				Password: "node-secret-password",
				Source:   config.NodeSourceInline,
			},
			{
				Name:   "vm-node",
				URI:    vmessURI,
				Source: config.NodeSourceFile,
			},
		},
	}
	srv := &Server{
		nodeMgr: nm,
		logger:  log.New(io.Discard, "", 0),
	}

	// GET must mask URI secrets and omit plaintext node password.
	req := httptest.NewRequest(http.MethodGet, "/api/nodes/config", nil)
	resp := httptest.NewRecorder()
	srv.handleConfigNodes(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	for _, secret := range []string{"hy2-secret-pass", "obfs-secret", "node-secret-password", "secret-vmess-uuid"} {
		if strings.Contains(body, secret) {
			t.Fatalf("GET /api/nodes/config leaked secret %q in %s", secret, body)
		}
	}
	if !strings.Contains(body, `"has_password":true`) {
		t.Fatalf("expected has_password:true in %s", body)
	}
	if !strings.Contains(body, "vmess://***@vm.example.com:443#vm-node") {
		t.Fatalf("expected masked vmess URI in %s", body)
	}

	// PUT with blank URI and blank password preserves original credentials.
	req = httptest.NewRequest(http.MethodPut, "/api/nodes/config/node-1", bytes.NewBufferString(`{
		"name": "node-1",
		"uri": "",
		"port": 24010,
		"username": "mpuser",
		"password": ""
	}`))
	resp = httptest.NewRecorder()
	srv.handleConfigNodeItem(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", resp.Code, resp.Body.String())
	}
	if nm.nodes[0].Port != 24010 ||
		nm.nodes[0].Password != "node-secret-password" ||
		!strings.Contains(nm.nodes[0].URI, "hy2-secret-pass") {
		t.Fatalf("PUT failed to preserve existing URI/password: %+v", nm.nodes[0])
	}

	// PUT with clear_password=true clears password.
	req = httptest.NewRequest(http.MethodPut, "/api/nodes/config/node-1", bytes.NewBufferString(`{
		"name": "node-1",
		"port": 24010,
		"username": "mpuser",
		"clear_password": true
	}`))
	resp = httptest.NewRecorder()
	srv.handleConfigNodeItem(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("PUT clear_password status=%d body=%s", resp.Code, resp.Body.String())
	}
	if nm.nodes[0].Password != "" {
		t.Fatalf("expected cleared password, got %q", nm.nodes[0].Password)
	}
}
