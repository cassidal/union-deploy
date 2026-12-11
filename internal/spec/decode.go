package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"go.yaml.in/yaml/v3"

	"uniondeploy/internal/wire"
)

// Decode accepts exactly one JSON or YAML resource. YAML aliases, custom tags,
// merge keys and non-string mapping keys are intentionally unsupported.
func Decode(r io.Reader) (Resource, error) {
	b, err := wire.Read(r)
	if err != nil {
		return nil, err
	}
	if json.Valid(b) {
		return DecodeJSON(b)
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	var root yaml.Node
	if err := d.Decode(&root); err != nil || len(root.Content) != 1 {
		return nil, errors.New("invalid YAML document")
	}
	var extra yaml.Node
	if err := d.Decode(&extra); err != io.EOF {
		return nil, errors.New("expected exactly one YAML document")
	}
	v, err := yamlValue(root.Content[0], 0)
	if err != nil {
		return nil, err
	}
	b, err = json.Marshal(v)
	if err != nil {
		return nil, errors.New("YAML contains a value not representable in JSON")
	}
	return DecodeJSON(b)
}

func DecodeJSON(b []byte) (Resource, error) {
	var envelope Document[json.RawMessage]
	if err := wire.DecodeJSON(b, &envelope); err != nil {
		return nil, err
	}
	if envelope.APIVersion != APIVersion {
		return nil, errors.New("unsupported resource apiVersion")
	}
	if err := ValidateID(envelope.Metadata.ID); err != nil {
		return nil, errors.New("metadata.id: invalid identifier")
	}
	switch envelope.Kind {
	case KindNepod:
		var r Nepod
		if err := wire.DecodeJSON(b, &r); err != nil {
			return nil, err
		}
		return &r, validateNepod(r.Spec)
	case KindBackupRepository:
		var r BackupRepository
		if err := wire.DecodeJSON(b, &r); err != nil {
			return nil, err
		}
		if err := ValidateRepositoryID(r.Metadata.ID); err != nil {
			return nil, err
		}
		return &r, validateRepository(r.Spec)
	case KindBackupDestination:
		var r BackupDestination
		if err := wire.DecodeJSON(b, &r); err != nil {
			return nil, err
		}
		return &r, validateDestination(r.Spec)
	default:
		return nil, errors.New("unsupported resource kind")
	}
}

func yamlValue(n *yaml.Node, depth int) (any, error) {
	if depth > wire.MaxDepth {
		return nil, errors.New("maximum nesting depth exceeded")
	}
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		return nil, errors.New("YAML anchors and aliases are not supported")
	}
	switch n.Kind {
	case yaml.MappingNode:
		if n.Tag != "!!map" {
			return nil, errors.New("custom YAML tags are not supported")
		}
		m := make(map[string]any)
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || k.Anchor != "" {
				return nil, errors.New("YAML keys must be strings; merge keys are not supported")
			}
			if _, exists := m[k.Value]; exists {
				return nil, errors.New("duplicate YAML field")
			}
			v, err := yamlValue(n.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			m[k.Value] = v
		}
		return m, nil
	case yaml.SequenceNode:
		if n.Tag != "!!seq" {
			return nil, errors.New("custom YAML tags are not supported")
		}
		a := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := yamlValue(item, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		return a, nil
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!str", "!!null", "!!bool", "!!int", "!!float":
			var v any
			if err := n.Decode(&v); err != nil {
				return nil, errors.New("invalid YAML scalar")
			}
			return v, nil
		}
	}
	return nil, errors.New("unsupported YAML value")
}
