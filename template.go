package easyproxies

import _ "embed"

// DefaultConfigTemplate embeds the canonical config.example.yaml template
// so the binary can self-release on first boot and auto-complete missing keys.
//
//go:embed config.example.yaml
var DefaultConfigTemplate string
