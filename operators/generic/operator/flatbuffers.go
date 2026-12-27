package operator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/dynamic"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func flatBuffersMethod(config ModuleConfig, linked []*dynamic.Schema) (*dynamic.Method, error) {
	path := config.Descriptors
	method := config.Method.Unwrap()
	if path != "" {
		if filepath.Ext(path) != ".bfbs" {
			return nil, fmt.Errorf("schema %q must have a .bfbs extension", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read schema %q: %w", path, err)
		}
		schema, err := dynamic.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("schema %q: %w", path, err)
		}
		found, err := schema.Lookup(method)
		if err == nil && found == nil {
			return nil, fmt.Errorf("method %q is not in schema %q", method, path)
		}
		return found, err
	}
	for _, schema := range linked {
		found, err := schema.Lookup(method)
		if err != nil || found != nil {
			return found, err
		}
	}
	return nil, fmt.Errorf("method %q is not linked into this binary", method)
}

// buildCall binds the configured name before serialization. The comparison
// slice and the outgoing message share the same immutable buffer.
func buildCall(method *dynamic.Method, config ModuleConfig, data []byte) (operator.StaticCall, []byte, error) {
	tree, err := xcfg.DecodeDocument(data)
	if err != nil {
		return nil, nil, err
	}
	fields, ok := tree.(map[string]any)
	if tree == nil {
		fields = map[string]any{}
	} else if !ok {
		return nil, nil, fmt.Errorf("expected a mapping")
	}
	for _, key := range []string{"name", "module_name", "config_name"} {
		if !method.HasString(key) {
			continue
		}
		name := config.Name.Unwrap()
		switch got := fields[key]; got {
		case nil, "", name:
			fields[key] = name
		default:
			return nil, nil, fmt.Errorf("names config %q, but the entry is named %q", got, name)
		}
		break
	}
	builder, err := method.Build(fields)
	if err != nil {
		return nil, nil, err
	}
	payload := builder.FinishedBytes()
	request := xgrpc.TakeFlatBuffer[dynamic.Method](builder)
	path := "/" + strings.TrimPrefix(config.Method.Unwrap(), "/")
	call := func(ctx context.Context, conn grpc.ClientConnInterface) error {
		return conn.Invoke(ctx, path, request, method, grpc.CallContentSubtype(xgrpc.FlatBuffersName))
	}
	return call, payload, nil
}
