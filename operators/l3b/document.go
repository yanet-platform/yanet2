package l3boperator

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ReadServicesDocument checks framing only. Use the complete publisher size.
func ReadServicesDocument(r io.Reader, size, limit int64) (*yaml.Node, error) {
	if r == nil || size <= 0 || size > limit || size == 1<<63-1 {
		return nil, errors.New("services.yaml: invalid snapshot size")
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return nil, fmt.Errorf("services.yaml: read: %w", err)
	}
	if int64(len(data)) != size || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("services.yaml: incomplete or invalid snapshot")
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	if err := d.Decode(&doc); err != nil {
		return nil, fmt.Errorf("services.yaml: %w", err)
	}
	if len(doc.Content) != 1 || d.Decode(&extra) != io.EOF {
		return nil, errors.New("services.yaml: expected exactly one complete document")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode && root.Kind != yaml.SequenceNode {
		return nil, errors.New("services.yaml: expected a collection")
	}
	if err := checkNode(root, false); err != nil {
		return nil, err
	}
	return root, nil
}

func checkNode(n *yaml.Node, allowNull bool) error {
	if n.Anchor != "" || n.Kind == yaml.AliasNode || n.Style&yaml.TaggedStyle != 0 || (n.Tag == "!!null" && !allowNull) {
		return fmt.Errorf("services.yaml:%d: unexpected tag, anchor, alias or null", n.Line)
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for idx := 0; idx < len(n.Content); idx += 2 {
			key := n.Content[idx]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Value == "" || seen[key.Value] {
				return fmt.Errorf("services.yaml:%d: invalid or duplicate key", key.Line)
			}
			seen[key.Value] = true
		}
	}
	for idx, child := range n.Content {
		metadata := n.Kind == yaml.MappingNode && idx%2 == 1 && n.Content[idx-1].Value == "metadata"
		if err := checkNode(child, metadata); err != nil {
			return err
		}
	}
	return nil
}
