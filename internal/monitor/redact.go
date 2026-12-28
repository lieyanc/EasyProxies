package monitor

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"easy-proxies/internal/config"
)

// configNodeResponse is the sanitized HTTP representation of config.NodeConfig.
// Plaintext node passwords and embedded URI credentials/keys are never returned.
type configNodeResponse struct {
	Name        string            `json:"name"`
	URI         string            `json:"uri"`
	Port        uint16            `json:"port,omitempty"`
	Username    string            `json:"username,omitempty"`
	HasPassword bool              `json:"has_password"`
	Source      config.NodeSource `json:"source,omitempty"`
}

func sanitizeConfigNode(node config.NodeConfig) configNodeResponse {
	return configNodeResponse{
		Name:        node.Name,
		URI:         maskProxyURI(node.URI),
		Port:        node.Port,
		Username:    node.Username,
		HasPassword: node.Password != "",
		Source:      node.Source,
	}
}

func sanitizeConfigNodes(nodes []config.NodeConfig) []configNodeResponse {
	out := make([]configNodeResponse, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, sanitizeConfigNode(node))
	}
	return out
}

var sensitiveURIQueryKeys = map[string]struct{}{
	"password":      {},
	"obfs-password": {},
	"pbk":           {},
	"sid":           {},
	"private_key":   {},
	"private-key":   {},
	"key":           {},
	"secret":        {},
	"token":         {},
	"auth":          {},
	"pwd":           {},
	"uuid":          {},
}

// maskProxyURI redacts credentials, private keys, and sensitive query parameters
// from a proxy URI while keeping scheme, host, port, and fragment recognizable.
func maskProxyURI(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)

	// VMess stores UUID and connection fields inside a base64 JSON payload.
	if strings.HasPrefix(lower, "vmess://") {
		return maskVMessURI(trimmed)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" {
		return maskOpaqueURI(trimmed)
	}

	// Shadowsocks compact format: ss://<base64(method:pass@host:port)>#name
	if strings.EqualFold(parsed.Scheme, "ss") && parsed.User == nil && !strings.Contains(parsed.Host, ":") {
		if parsed.Fragment != "" {
			return "ss://***#" + parsed.Fragment
		}
		return "ss://***"
	}

	if parsed.User != nil {
		parsed.User = url.User("***")
	}

	if parsed.RawQuery != "" {
		query := parsed.Query()
		changed := false
		for key := range query {
			if _, sensitive := sensitiveURIQueryKeys[strings.ToLower(strings.TrimSpace(key))]; sensitive {
				query.Set(key, "***")
				changed = true
			}
		}
		if changed {
			parsed.RawQuery = query.Encode()
		}
	}

	// Keep "***" unescaped in userinfo for readability.
	return strings.Replace(parsed.String(), "://%2A%2A%2A@", "://***@", 1)
}

func maskVMessURI(raw string) string {
	payload := raw[len("vmess://"):]
	fragment := ""
	if idx := strings.Index(payload, "#"); idx != -1 {
		fragment = payload[idx:]
		payload = payload[:idx]
	}
	payload = strings.TrimSpace(payload)
	var decoded []byte
	var err error
	decoded, err = base64.StdEncoding.DecodeString(payload)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(payload)
	}
	if err == nil {
		var obj struct {
			Add  string `json:"add"`
			Port any    `json:"port"`
			PS   string `json:"ps"`
		}
		if json.Unmarshal(decoded, &obj) == nil && strings.TrimSpace(obj.Add) != "" {
			host := strings.TrimSpace(obj.Add)
			portStr := strings.TrimSpace(fmt.Sprint(obj.Port))
			if portStr != "" && portStr != "<nil>" && portStr != "0" {
				host = host + ":" + portStr
			}
			frag := fragment
			if frag == "" && strings.TrimSpace(obj.PS) != "" {
				frag = "#" + strings.TrimSpace(obj.PS)
			}
			return "vmess://***@" + host + frag
		}
	}
	return "vmess://***" + fragment
}

func maskOpaqueURI(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return "***"
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		return scheme + "://***@" + rest[at+1:]
	}
	if hash := strings.Index(rest, "#"); hash >= 0 {
		return scheme + "://***" + rest[hash:]
	}
	return scheme + "://***"
}
