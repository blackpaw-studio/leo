package config

import (
	"bytes"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// SaveNewDelegation persists cfg after a write that created the delegation
// block, appending only that block to the file's existing bytes so comments,
// unknown keys and layout elsewhere survive untouched. It falls back to Save
// whenever appending is not provably safe: the file is not a plain top-level
// mapping, already names a delegation key (even an empty one), or cfg is a
// follower's layered view.
func SaveNewDelegation(path string, cfg *Config) error {
	if cfg.Delegation == nil || cfg.follow != nil {
		return Save(path, cfg)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- the daemon's own config path
	if err != nil {
		return Save(path, cfg)
	}
	out, ok := appendDelegationBlock(data, cfg.Delegation)
	if !ok {
		return Save(path, cfg)
	}
	if err := cfg.CheckLeadOwnership(); err != nil {
		return err
	}
	if err := writeConfigFile(path, out, false); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	return nil
}

// appendDelegationBlock returns data with a top-level delegation block added,
// or false when data cannot take one without risking invalid or lossy YAML.
func appendDelegationBlock(data []byte, d *DelegationConfig) ([]byte, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	if len(bytes.TrimSpace(data)) > 0 {
		root := doc.Content
		if doc.Kind != yaml.DocumentNode || len(root) != 1 || root[0].Kind != yaml.MappingNode {
			return nil, false
		}
		for i := 0; i+1 < len(root[0].Content); i += 2 {
			if root[0].Content[i].Value == "delegation" {
				return nil, false
			}
		}
	}
	block, err := yaml.Marshal(struct {
		Delegation *DelegationConfig `yaml:"delegation"`
	}{d})
	if err != nil {
		return nil, false
	}
	out := append([]byte{}, data...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, block...)
	var check Config
	if err := yaml.Unmarshal(out, &check); err != nil || check.Delegation == nil {
		return nil, false
	}
	return out, true
}
