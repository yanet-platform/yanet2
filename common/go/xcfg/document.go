package xcfg

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// DecodeDocument reads a single YAML value for schema-driven requests.
// Reject null list entries and non-string keys before type conversion.
func DecodeDocument(data []byte) (any, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var tree any
	if err := decoder.Decode(&tree); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	for {
		var extra yaml.Node
		err := decoder.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !isEmptyDocument(&extra) {
			return nil, errors.New("the stream holds more than one document")
		}
	}

	if err := rejectInvalidEntries(tree, ""); err != nil {
		return nil, err
	}
	return tree, nil
}

// isEmptyDocument tells a bare separator, which the parser reports as an
// unstyled null, from a document that spells a value.
func isEmptyDocument(node *yaml.Node) bool {
	if node.Kind != yaml.DocumentNode || len(node.Content) != 1 {
		return len(node.Content) == 0
	}
	content := node.Content[0]
	return content.Kind == yaml.ScalarNode && content.Tag == "!!null" &&
		content.Value == "" && content.Style == 0
}

// rejectInvalidEntries fails on a null list entry or a non-string mapping key.
//
// A null entry would otherwise land as an empty value far from the file that
// caused it. JSON has no non-string keys, and since Go 1.27 its encoder turns
// a numeric key into a string instead of failing, so a key such as 443 must
// be refused before encoding.
func rejectInvalidEntries(node any, path string) error {
	switch value := node.(type) {
	case []any:
		for idx, entry := range value {
			entryPath := fmt.Sprintf("%s[%d]", path, idx)
			if entry == nil {
				return fmt.Errorf("%s is null", entryPath)
			}
			if err := rejectInvalidEntries(entry, entryPath); err != nil {
				return err
			}
		}
	case map[any]any:
		if path == "" {
			return errors.New("the document has a non-string mapping key")
		}
		return fmt.Errorf("%s has a non-string mapping key", path)
	case map[string]any:
		for key, entry := range value {
			entryPath := key
			if path != "" {
				entryPath = path + "." + key
			}
			if err := rejectInvalidEntries(entry, entryPath); err != nil {
				return err
			}
		}
	}
	return nil
}
