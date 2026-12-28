package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"

	easyproxies "easy-proxies"

	"gopkg.in/yaml.v3"
)

// EnsureConfig creates path from the embedded config.example.yaml template on
// first boot if path does not already exist. Weak placeholder passwords from
// the template are replaced with cryptographically random values and the file
// is written atomically with 0600 permissions.
func EnsureConfig(path string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, errors.New("config path is empty")
	}
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat config: %w", err)
	}

	rendered, err := renderInitialConfig()
	if err != nil {
		return false, fmt.Errorf("render default config template: %w", err)
	}
	if err := WriteFileAtomic(path, rendered, DefaultFilePerm); err != nil {
		return false, fmt.Errorf("write default config: %w", err)
	}
	log.Printf("config: released default template to %s (mode 0600) with randomized initial proxy passwords", path)
	return true, nil
}

func renderInitialConfig() ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(easyproxies.DefaultConfigTemplate), &doc); err != nil {
		return nil, fmt.Errorf("parse embedded config template: %w", err)
	}
	root := mappingRoot(&doc)
	if root == nil {
		return nil, errors.New("embedded config template is not a YAML mapping")
	}

	if err := randomizePlaceholderPassword(root, "listener", "password", true); err != nil {
		return nil, err
	}
	if err := randomizePlaceholderPassword(root, "multi_port", "password", true); err != nil {
		return nil, err
	}
	// Management password is required for non-loopback listen addresses; if the
	// template ever listens publicly or holds a weak placeholder, randomize it.
	mgmtPublic := !isLoopbackListen(mappingScalarValue(root, "management", "listen"))
	if err := randomizePlaceholderPassword(root, "management", "password", mgmtPublic); err != nil {
		return nil, err
	}

	return encodeYAMLDocument(&doc)
}

func randomizePlaceholderPassword(root *yaml.Node, section, key string, requireNonEmpty bool) error {
	secNode := findMappingValue(root, section)
	if secNode == nil || secNode.Kind != yaml.MappingNode {
		return nil
	}
	valNode := findMappingValue(secNode, key)
	if valNode == nil || valNode.Kind != yaml.ScalarNode {
		return nil
	}
	current := strings.TrimSpace(valNode.Value)
	shouldReplace := isWeakPlaceholderPassword(current) || (requireNonEmpty && current == "")
	if !shouldReplace {
		return nil
	}
	token, err := generateRandomPassword(16)
	if err != nil {
		return fmt.Errorf("generate initial %s.%s: %w", section, key, err)
	}
	valNode.SetString(token)
	return nil
}

func isWeakPlaceholderPassword(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "password", "mppass", "changeme", "change-me", "please-change-me", "admin", "123456":
		return true
	default:
		return false
	}
}

func generateRandomPassword(numBytes int) (string, error) {
	raw := make([]byte, numBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func isLoopbackListen(listen string) bool {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return true
	}
	host := listen
	if h, _, err := net.SplitHostPort(listen); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// completeMissingKeys merges keys present in the embedded config.example.yaml
// template that are absent from raw, while strictly preserving all user-defined
// keys/values and avoiding injection of dummy nodes or weak credentials.
func completeMissingKeys(raw []byte) ([]byte, []string, error) {
	var tmplDoc yaml.Node
	if err := yaml.Unmarshal([]byte(easyproxies.DefaultConfigTemplate), &tmplDoc); err != nil {
		return nil, nil, fmt.Errorf("parse embedded config template: %w", err)
	}
	var userDoc yaml.Node
	if err := yaml.Unmarshal(raw, &userDoc); err != nil {
		// Let Load's normal yaml.Unmarshal report the syntax error cleanly.
		return raw, nil, nil
	}

	tmplRoot := mappingRoot(&tmplDoc)
	userRoot := mappingRoot(&userDoc)
	if tmplRoot == nil || userRoot == nil {
		return raw, nil, nil
	}

	skipTopLevel := map[string]bool{
		"nodes":         true,
		"nodes_file":    true,
		"subscriptions": true,
		"dns":           true,
	}

	var added []string
	for i := 0; i+1 < len(tmplRoot.Content); i += 2 {
		keyNode := tmplRoot.Content[i]
		valNode := tmplRoot.Content[i+1]
		key := keyNode.Value
		if skipTopLevel[key] {
			continue
		}

		existingVal := findMappingValue(userRoot, key)
		if existingVal == nil {
			clonedKey := cloneYAMLNode(keyNode)
			clonedVal := cloneYAMLNode(valNode)
			sanitizeCompletedSection(key, clonedVal)
			userRoot.Content = append(userRoot.Content, clonedKey, clonedVal)
			added = append(added, key)
			continue
		}

		if valNode.Kind == yaml.MappingNode && existingVal.Kind == yaml.MappingNode {
			mergeMappingMissingKeys(key, existingVal, valNode, &added)
		}
	}

	if len(added) == 0 {
		return raw, nil, nil
	}

	encoded, err := encodeYAMLDocument(&userDoc)
	if err != nil {
		return nil, nil, err
	}
	return encoded, added, nil
}

func mergeMappingMissingKeys(prefix string, userMap, tmplMap *yaml.Node, added *[]string) {
	for i := 0; i+1 < len(tmplMap.Content); i += 2 {
		keyNode := tmplMap.Content[i]
		valNode := tmplMap.Content[i+1]
		key := keyNode.Value
		fullKey := prefix + "." + key

		existingVal := findMappingValue(userMap, key)
		if existingVal == nil {
			clonedKey := cloneYAMLNode(keyNode)
			clonedVal := cloneYAMLNode(valNode)
			sanitizeCompletedLeaf(fullKey, clonedVal)
			userMap.Content = append(userMap.Content, clonedKey, clonedVal)
			*added = append(*added, fullKey)
			continue
		}

		if valNode.Kind == yaml.MappingNode && existingVal.Kind == yaml.MappingNode {
			mergeMappingMissingKeys(fullKey, existingVal, valNode, added)
		}
	}
}

// sanitizeCompletedSection adjusts newly-injected whole sections for an
// existing config so we never silently enable heavy opt-in features or inject
// weak default credentials.
func sanitizeCompletedSection(section string, node *yaml.Node) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	switch section {
	case "geoip":
		setMappingBool(node, "enabled", false)
		setMappingBool(node, "auto_update_enabled", false)
	case "listener", "multi_port":
		setMappingEmptyString(node, "username")
		setMappingEmptyString(node, "password")
	case "management":
		setMappingEmptyString(node, "password")
	}
}

func sanitizeCompletedLeaf(fullKey string, node *yaml.Node) {
	switch fullKey {
	case "listener.username", "listener.password",
		"multi_port.username", "multi_port.password",
		"management.password":
		if node != nil && node.Kind == yaml.ScalarNode {
			node.SetString("")
		}
	}
}

func setMappingBool(m *yaml.Node, key string, value bool) {
	if v := findMappingValue(m, key); v != nil && v.Kind == yaml.ScalarNode {
		if value {
			v.Tag = "!!bool"
			v.Value = "true"
		} else {
			v.Tag = "!!bool"
			v.Value = "false"
		}
	}
}

func setMappingEmptyString(m *yaml.Node, key string) {
	if v := findMappingValue(m, key); v != nil && v.Kind == yaml.ScalarNode {
		v.SetString("")
	}
}

func mappingRoot(doc *yaml.Node) *yaml.Node {
	if doc == nil {
		return nil
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		doc = doc.Content[0]
	}
	if doc.Kind == yaml.MappingNode {
		return doc
	}
	return nil
}

func findMappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mappingScalarValue(root *yaml.Node, section, key string) string {
	sec := findMappingValue(root, section)
	val := findMappingValue(sec, key)
	if val == nil || val.Kind != yaml.ScalarNode {
		return ""
	}
	return val.Value
}

func cloneYAMLNode(src *yaml.Node) *yaml.Node {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(src.Content))
		for i, child := range src.Content {
			cp.Content[i] = cloneYAMLNode(child)
		}
	}
	return &cp
}

func encodeYAMLDocument(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("encode yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close yaml encoder: %w", err)
	}
	return buf.Bytes(), nil
}
