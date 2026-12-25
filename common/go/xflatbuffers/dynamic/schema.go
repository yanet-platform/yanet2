// Package dynamic builds unary requests from binary FlatBuffers schemas.
package dynamic

import (
	"fmt"
	"strings"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

// Schema owns the compiler output and the verifier tables shared by its RPCs.
type Schema struct {
	root    *reflection.Schema
	indices map[string]int
	tables  []xflatbuffers.Table
}

// Parse takes ownership of an immutable binary schema. The caller must
// not modify the bytes after this call.
func Parse(data []byte) (*Schema, error) {
	if len(data) < 8 || !reflection.SchemaBufferHasIdentifier(data) || !verifySchema(data) {
		return nil, fmt.Errorf("invalid FlatBuffers binary schema")
	}
	root := reflection.GetRootAsSchema(data, 0)
	layout, indices, err := root.Layout()
	if err != nil {
		return nil, err
	}
	// Wire references only after allocating every table, including cycles.
	tables := make([]xflatbuffers.Table, len(layout))
	for idx, fields := range layout {
		for _, field := range fields {
			entry := xflatbuffers.Field{
				Slot: field.Slot, Required: field.Required, Vector: field.Vector,
				Size: field.Size, Align: field.Align, String: field.String,
			}
			if field.Table != nil {
				entry.Table = &tables[*field.Table]
			}
			if field.Union != nil {
				entry.Union = map[byte]*xflatbuffers.Table{}
				for tag, index := range field.Union {
					entry.Union[byte(tag)] = &tables[index]
				}
			}
			tables[idx] = append(tables[idx], entry)
		}
	}
	return &Schema{root: root, indices: indices, tables: tables}, nil
}

// Method binds one unary request table to its response verifier.
type Method struct {
	schema   *reflection.Schema
	request  reflection.Object
	response xflatbuffers.Table
}

// Lookup resolves a method by its wire path. An absent service lets the
// caller try another linked schema. A present service must own the method.
func (m *Schema) Lookup(path string) (*Method, error) {
	name, method, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok || name == "" || method == "" || strings.Contains(method, "/") {
		return nil, fmt.Errorf("method %q must be spelled as package.Service/Method", path)
	}
	var service reflection.Service
	if !m.root.ServicesByKey(&service, name) {
		return nil, nil
	}
	for idx := range service.CallsLength() {
		var call reflection.RPCCall
		service.Calls(&call, idx)
		if string(call.Name()) != method {
			continue
		}
		var attribute reflection.KeyValue
		if call.AttributesByKey(&attribute, "streaming") {
			return nil, fmt.Errorf("method %q is streaming, a module config needs a unary one", path)
		}
		request, found := m.indices[string(call.Request(nil).Name())]
		response, exists := m.indices[string(call.Response(nil).Name())]
		if !found || !exists {
			return nil, fmt.Errorf("method %q references a missing table", path)
		}
		var input reflection.Object
		m.root.Objects(&input, request)
		return &Method{schema: m.root, request: input, response: m.tables[response]}, nil
	}
	return nil, fmt.Errorf("service %q has no method %q", name, method)
}

// HasString reports whether the request declares a singular string field.
func (m *Method) HasString(name string) bool {
	var field reflection.Field
	return m.request.FieldsByKey(&field, name) && !field.Deprecated() && field.Type(nil).BaseType() == reflection.BaseTypeString
}

// InitFlatBuffer checks the reply in the gRPC decoder. A write-only client
// discards the reply without retaining any per-call state.
func (m *Method) InitFlatBuffer(data []byte) bool {
	return xflatbuffers.Verify(data, m.response)
}
