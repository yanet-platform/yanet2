package operator

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/dynamic"
)

// fileSource keeps the last fully decoded snapshot and its file fingerprints.
//
// One worker reloads it; published messages are never mutated.
type fileSource struct {
	configs []ModuleConfig
	targets []operator.StaticTarget
	files   []configFile
}

type configFile struct {
	Method  *dynamic.Method
	Hash    [sha256.Size]byte
	Payload []byte
}

// newFileSource resolves schemas once and fixes the functions for this run.
func newFileSource(cfg *Config, schemas []string) (*fileSource, error) {
	var linked []*dynamic.Schema
	for _, binary := range schemas {
		schema, err := dynamic.Parse([]byte(binary))
		if err != nil {
			return nil, fmt.Errorf("linked schema: %w", err)
		}
		linked = append(linked, schema)
	}
	sources := make([]configFile, len(cfg.Configs))
	targets := make([]operator.StaticTarget, 0, len(cfg.Configs)+len(cfg.Functions))
	for idx, config := range cfg.Configs {
		method, err := flatBuffersMethod(config, linked)
		if err != nil {
			return nil, fmt.Errorf("configs[%d]: %w", idx, err)
		}
		if method != nil {
			sources[idx].Method = method
			targets = append(targets, operator.StaticTarget{Name: config.Name.Unwrap()})
			continue
		}
		var files *protoregistry.Files
		if config.Descriptors != "" {
			loaded, err := operator.LoadDescriptorSet(config.Descriptors)
			if err != nil {
				return nil, fmt.Errorf("configs[%d]: %w", idx, err)
			}
			files = loaded
		}
		targets = append(targets, operator.StaticTarget{
			Name:        config.Name.Unwrap(),
			Method:      config.Method.Unwrap(),
			Descriptors: files,
		})
	}
	for _, function := range cfg.Functions {
		targets = append(targets, operator.StaticTarget{
			Name:        function.Name.Unwrap(),
			Function:    function.AsFunction(),
			IgnorePdump: function.IgnorePdump,
		})
	}
	return &fileSource{
		configs: slices.Clone(cfg.Configs),
		targets: targets,
		files:   sources,
	}, nil
}

// Reload returns a new snapshot only when the decoded requests change.
//
// Every file is read, so replacements with unchanged metadata are detected.
// A read, decode or name-binding failure leaves the entire snapshot intact.
func (m *fileSource) Reload() ([]operator.StaticTarget, error) {
	targets := slices.Clone(m.targets)
	files := slices.Clone(m.files)
	changed := false
	for idx, config := range m.configs {
		path := config.File.Unwrap()
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("configs[%d]: failed to read module config %q: %w", idx, path, err)
		}
		files[idx].Hash = sha256.Sum256(data)
		target := targets[idx]
		if (target.Request != nil || target.Call != nil) && files[idx].Hash == m.files[idx].Hash {
			continue
		}
		if method := files[idx].Method; method != nil {
			call, payload, err := buildCall(method, config, data)
			if err != nil {
				return nil, fmt.Errorf("configs[%d]: module config %q: %w", idx, path, err)
			}
			if !bytes.Equal(files[idx].Payload, payload) {
				files[idx].Payload = payload
				targets[idx].Call = call
				changed = true
			}
			continue
		}
		request, err := decodeRequest(target.Method, path, data, target.Descriptors)
		if err != nil {
			return nil, fmt.Errorf("configs[%d]: %w", idx, err)
		}
		if err := bindRequestName(request, config); err != nil {
			return nil, fmt.Errorf("configs[%d]: %w", idx, err)
		}
		if !proto.Equal(target.Request, request) {
			targets[idx].Request = request
			changed = true
		}
	}
	m.files = files
	if !changed {
		return nil, nil
	}
	m.targets = targets
	return targets, nil
}
