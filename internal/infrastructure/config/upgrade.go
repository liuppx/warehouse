package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
	"gopkg.in/yaml.v3"
)

// UpgradeConfig validates the target configuration before shutdown. Only the
// copy-config phase supplies a destination. The running release stays intact.
func UpgradeConfig(source, target string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	data, err = removePublicURL(data)
	if err != nil {
		return err
	}
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return errors.New("invalid Warehouse config.yaml")
	}
	if err := NewLoader().validateIntegrations(cfg); err != nil {
		return err
	}
	if target == "" {
		return nil
	}
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return err
	}
	if targetInfo, err := os.Stat(target); err == nil && os.SameFile(sourceInfo, targetInfo) {
		return errors.New("source and target configuration must be different")
	}
	return atomicfile.WriteAll(target, bytes.NewReader(data), sourceInfo.Mode().Perm())
}

// Remove the retired per-feature public URL. Browser origins now come from the
// trusted reverse proxy headers. Work on the YAML tree to preserve other values.
func removePublicURL(data []byte) ([]byte, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("expected a YAML mapping in config.yaml")
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		return nil, errors.New("expected a single document in config.yaml")
	}
	var values map[string]any
	if err := doc.Decode(&values); err != nil {
		return nil, errors.New("invalid or duplicate fields in config.yaml")
	}
	root := doc.Content[0]
	changed := false
	for _, section := range []string{"integrations", "server"} {
		node := mappingValue(root, section)
		if node == nil {
			continue
		}
		if node.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("expected %s to be a YAML mapping", section)
		}
		index := mappingIndex(node, "public_url")
		if index < 0 {
			continue
		}
		node.Content = append(node.Content[:index], node.Content[index+2:]...)
		changed = true
	}
	if !changed {
		return data, nil
	}
	return yaml.Marshal(&doc)
}

func mappingIndex(node *yaml.Node, key string) int {
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return i
		}
	}
	return -1
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if i := mappingIndex(node, key); i >= 0 {
		return node.Content[i+1]
	}
	return nil
}
