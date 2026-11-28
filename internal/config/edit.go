package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"gopkg.in/yaml.v3"

	"ori/internal/jsonutil"
)

// DefaultConfigPath returns the default user config file path.
func DefaultConfigPath(home string) string {
	return filepath.Join(home, ".ori", "config.json")
}

// DefaultWorkspace returns the workspace used when none is configured.
func DefaultWorkspace(home string) string {
	return filepath.Join(home, ".ori", "workspace")
}

// DefaultMCPConfigPath returns the default user MCP config file path.
func DefaultMCPConfigPath(home string) string {
	return filepath.Join(home, ".ori", "mcp.json")
}

// PatchJSONFile merges patch into a JSON object file and writes it atomically.
// Unknown fields already present in the file are preserved.
func PatchJSONFile(path string, patch map[string]any) error {
	return patchFile(path, patch, false)
}

// PatchConfigFile updates settings in the source format while preserving unrelated fields.
func PatchConfigFile(path string, patch map[string]any) error {
	return PatchConfigFileChecked(path, patch, nil)
}

// PatchConfigFileChecked validates the latest config and merges the patch under
// one interprocess lock. A failed check leaves the source file untouched.
func PatchConfigFileChecked(path string, patch map[string]any, check func(*Config) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	// Lock a stable sibling: atomic replacement changes the config's inode.
	lock := flock.New(path+".lock", flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Close()
	if check != nil {
		current, err := readConfig(path)
		if err != nil {
			return err
		}
		if err := check(current); err != nil {
			return err
		}
	}
	return patchFile(path, patch, true)
}

// ValidateEditablePath checks the formats supported by the configuration editor.
func ValidateEditablePath(path string) error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json", ".yaml", ".yml", "":
		return nil
	default:
		return fmt.Errorf("configuration editing supports JSON and YAML: %s", path)
	}
}

func patchFile(path string, patch map[string]any, isConfig bool) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if isConfig {
		if err := ValidateEditablePath(path); err != nil {
			return err
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".yaml", ".yml":
			data, err = patchYAML(data, patch)
			if err != nil {
				return err
			}
			return writeFileAtomic(path, data)
		}
	}
	root := map[string]any{}
	if len(data) > 0 {
		if err := jsonutil.Unmarshal(data, &root); err != nil {
			return err
		}
		if root == nil {
			return fmt.Errorf("expected a JSON object in %s", path)
		}
	}
	mergeJSONObjects(root, patch, isConfig)
	data, err = json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

func patchYAML(data []byte, patch map[string]any) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return yaml.Marshal(patch)
	}
	// Index references before editing. An alias can live outside the connection
	// being edited, including inside a merge key in another connection.
	refs := make(yamlReferences)
	refs.index(&doc)
	if err := refs.merge(doc.Content[0], patch); err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, err
	}
	var verified map[string]any
	if err := yaml.Unmarshal(out, &verified); err != nil {
		return nil, fmt.Errorf("validate updated YAML: %w", err)
	}
	return out, nil
}

type yamlReferences map[*yaml.Node][]*yaml.Node

func (refs yamlReferences) index(node *yaml.Node) {
	if node.Kind == yaml.AliasNode {
		refs[node.Alias] = append(refs[node.Alias], node)
	}
	for _, child := range node.Content {
		refs.index(child)
	}
}

// Freeze the effective value of each dependent before changing its anchor.
// Replacing an entire field can also remove anchors nested inside it.
func (refs yamlReferences) detach(node *yaml.Node, subtree bool) error {
	for _, alias := range refs[node] {
		if alias.Kind != yaml.AliasNode || alias.Alias != node {
			continue
		}
		var value any
		if err := alias.Decode(&value); err != nil {
			return err
		}
		if err := alias.Encode(value); err != nil {
			return err
		}
	}
	delete(refs, node)
	if subtree {
		for _, child := range node.Content {
			if err := refs.detach(child, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (refs yamlReferences) merge(node *yaml.Node, patch map[string]any) error {
	if err := refs.detach(node, false); err != nil {
		return err
	}
	if node.Kind == yaml.AliasNode {
		var value map[string]any
		if err := node.Decode(&value); err != nil {
			return err
		}
		if err := node.Encode(value); err != nil {
			return err
		}
	}
	if node.Kind != yaml.MappingNode {
		if node.Kind != 0 && node.ShortTag() != "!!null" {
			return fmt.Errorf("expected a YAML mapping at line %d", node.Line)
		}
		*node = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	for key, value := range patch {
		var field *yaml.Node
		for i := 0; i < len(node.Content); i += 2 {
			if strings.EqualFold(node.Content[i].Value, key) {
				field = node.Content[i+1]
				break
			}
		}
		if field == nil {
			field = &yaml.Node{}
			// A nested mapping can be inherited through a YAML merge key.
			if _, nested := value.(map[string]any); nested {
				var effective map[string]any
				if err := node.Decode(&effective); err != nil {
					return err
				}
				if inherited, exists := effective[key]; exists {
					if err := field.Encode(inherited); err != nil {
						return err
					}
				}
			}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, field)
		}
		if nested, ok := value.(map[string]any); ok {
			if err := refs.merge(field, nested); err != nil {
				return err
			}
		} else {
			if err := refs.detach(field, true); err != nil {
				return err
			}
			if err := field.Encode(value); err != nil {
				return err
			}
		}
	}
	return nil
}

// PatchMCPServerEnabled persists an MCP server enabled override.
func PatchMCPServerEnabled(path, serverName string, enabled bool) error {
	return PatchJSONFile(path, map[string]any{
		"mcpServers": map[string]any{
			serverName: map[string]any{
				"enabled": enabled,
			},
		},
	})
}

func mergeJSONObjects(dst, patch map[string]any, foldCase bool) {
	for key, value := range patch {
		if _, exists := dst[key]; !exists && foldCase {
			for existing := range dst {
				if strings.EqualFold(existing, key) {
					key = existing
					break
				}
			}
		}
		patchMap, patchIsMap := value.(map[string]any)
		dstMap, dstIsMap := dst[key].(map[string]any)
		if patchIsMap && dstIsMap {
			mergeJSONObjects(dstMap, patchMap, foldCase)
			continue
		}
		dst[key] = value
	}
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
