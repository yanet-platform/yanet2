package main

import (
	"fmt"
	"go/token"
	"strings"
	"text/template"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

var serviceTemplate = template.Must(template.New("service").Parse(serviceSource))

type service struct {
	Name     string
	FullName string
	Methods  []method
}

type method struct {
	Name         string
	Request      string
	Response     string
	ClientStream bool
	ServerStream bool
	StreamIndex  int
}

func shortName(name string) string {
	return name[strings.LastIndexByte(name, '.')+1:]
}

// readService separates stream indices from the indices of unary methods
// in the service description. Only the wire path uses the full namespace.
func readService(input *reflection.Service, roots map[string]string) (service, error) {
	name := string(input.Name())
	output := service{Name: shortName(name), FullName: name}
	streamIndex := 0
	for idx := range input.CallsLength() {
		var call reflection.RPCCall
		input.Calls(&call, idx)
		methodName := string(call.Name())
		if !token.IsIdentifier(methodName) || !token.IsExported(methodName) {
			return service{}, fmt.Errorf(
				"%s.%s: RPC method name %q must be an exported Go identifier",
				name,
				methodName,
				methodName,
			)
		}
		request := string(call.Request(nil).Name())
		response := string(call.Response(nil).Name())
		for _, root := range []string{request, response} {
			short := shortName(root)
			if other, ok := roots[short]; ok && other != root {
				return service{}, fmt.Errorf("ambiguous root types %s and %s", root, other)
			}
			roots[short] = root
		}
		entry := method{
			Name:     methodName,
			Request:  shortName(request),
			Response: shortName(response),
		}
		var attribute reflection.KeyValue
		if call.AttributesByKey(&attribute, "streaming") {
			switch string(attribute.Value()) {
			case "client":
				entry.ClientStream = true
			case "server":
				entry.ServerStream = true
			case "bidi":
				entry.ClientStream, entry.ServerStream = true, true
			default:
				return service{}, fmt.Errorf("%s.%s: unknown streaming mode %q", name, entry.Name, attribute.Value())
			}
			entry.StreamIndex = streamIndex
			streamIndex++
		}
		output.Methods = append(output.Methods, entry)
	}
	return output, nil
}

const serviceSource = `
{{- range .Methods }}
const {{$.Name}}_{{.Name}}_FullMethodName = "/{{$.FullName}}/{{.Name}}"
{{end}}

type {{.Name}}Client struct {
	connection grpc.ClientConnInterface
}

func New{{.Name}}Client(connection grpc.ClientConnInterface) *{{.Name}}Client {
	return &{{.Name}}Client{connection: connection}
}

{{range .Methods}}
func (m *{{$.Name}}Client) {{.Name}}(ctx context.Context,
	{{- if not .ClientStream}}
	request *xgrpc.FlatBuffer[{{.Request}}],{{end}}
	options ...grpc.CallOption,
) (
	{{- if and .ClientStream .ServerStream}}grpc.BidiStreamingClient[xgrpc.FlatBuffer[{{.Request}}], {{.Response}}]
	{{- else if .ClientStream}}grpc.ClientStreamingClient[xgrpc.FlatBuffer[{{.Request}}], {{.Response}}]
	{{- else if .ServerStream}}grpc.ServerStreamingClient[{{.Response}}]
	{{- else}}*{{.Response}}{{end}}, error) {
	options = append(slices.Clip(options), grpc.StaticMethod(), grpc.CallContentSubtype(xgrpc.FlatBuffersName))
	{{- if or .ClientStream .ServerStream}}
	stream, err := m.connection.NewStream(ctx, &{{$.Name}}_ServiceDesc.Streams[{{.StreamIndex}}],
		{{$.Name}}_{{.Name}}_FullMethodName, options...)
	if err != nil { return nil, err }
	{{- if not .ClientStream}}
	if err := stream.SendMsg(request); err != nil { return nil, err }
	if err := stream.CloseSend(); err != nil { return nil, err }
	{{- end}}
	return &grpc.GenericClientStream[xgrpc.FlatBuffer[{{.Request}}], {{.Response}}]{ClientStream: stream}, nil
	{{- else}}
	response := new({{.Response}})
	if err := m.connection.Invoke(ctx, {{$.Name}}_{{.Name}}_FullMethodName, request, response, options...); err != nil {
		return nil, err
	}
	return response, nil
	{{- end}}
}
{{end}}

{{define "serverMethod"}}{{.Name}}(
		{{if and .ClientStream .ServerStream}}grpc.BidiStreamingServer[{{.Request}}, xgrpc.FlatBuffer[{{.Response}}]]
		{{- else if .ClientStream}}grpc.ClientStreamingServer[{{.Request}}, xgrpc.FlatBuffer[{{.Response}}]]
		{{- else if .ServerStream}}*{{.Request}}, grpc.ServerStreamingServer[xgrpc.FlatBuffer[{{.Response}}]]
		{{- else}}context.Context, *{{.Request}}{{end}},
	) {{if or .ClientStream .ServerStream}}error{{else}}(*xgrpc.FlatBuffer[{{.Response}}], error){{end}}
{{- end}}

type {{.Name}}Server interface {
	{{- range .Methods}}
	{{template "serverMethod" .}}
	{{- end}}
}

// Unimplemented{{.Name}}Server rejects any methods a partial server omits.
type Unimplemented{{.Name}}Server struct{}

{{range .Methods}}
func (Unimplemented{{$.Name}}Server) {{template "serverMethod" .}} {
	return {{if not (or .ClientStream .ServerStream)}}nil, {{end}}status.Error(codes.Unimplemented, "method {{.Name}} not implemented")
}
{{end}}

func Register{{.Name}}Server(registrar grpc.ServiceRegistrar, server {{.Name}}Server) {
	registrar.RegisterService(&{{.Name}}_ServiceDesc, server)
}

var {{.Name}}_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "{{.FullName}}",
	HandlerType: (*{{.Name}}Server)(nil),
	Methods: []grpc.MethodDesc{
		{{- range .Methods}}{{if not (or .ClientStream .ServerStream)}}
		{MethodName: "{{.Name}}", Handler: handle{{$.Name}}_{{.Name}}},
		{{- end}}{{end}}
	},
	Streams: []grpc.StreamDesc{
		{{- range .Methods}}{{if or .ClientStream .ServerStream}}
		{StreamName: "{{.Name}}", Handler: handle{{$.Name}}_{{.Name}},
			ClientStreams: {{.ClientStream}}, ServerStreams: {{.ServerStream}}},
		{{- end}}{{end}}
	},
}

{{range .Methods}}
	{{- if or .ClientStream .ServerStream}}
func handle{{$.Name}}_{{.Name}}(server any, stream grpc.ServerStream) error {
	if err := xgrpc.CheckFlatBuffersSubtype(stream.Context()); err != nil { return err }
	{{- if not .ClientStream}}
	request := new({{.Request}})
	if err := stream.RecvMsg(request); err != nil { return err }
	{{- end}}
	return server.({{$.Name}}Server).{{.Name}}({{if not .ClientStream}}request,{{end}}
		&grpc.GenericServerStream[{{.Request}}, xgrpc.FlatBuffer[{{.Response}}]]{ServerStream: stream},
	)
}
{{else}}
func handle{{$.Name}}_{{.Name}}(server any, ctx context.Context, decode func(any) error,
	interceptor grpc.UnaryServerInterceptor,
) (any, error) {
	if err := xgrpc.CheckFlatBuffersSubtype(ctx); err != nil { return nil, err }
	request := new({{.Request}})
	if err := decode(request); err != nil { return nil, err }
	method := server.({{$.Name}}Server).{{.Name}}
	if interceptor == nil { return method(ctx, request) }
	// Operators can register the same handler under an instance-specific name.
	fullMethod, ok := grpc.Method(ctx)
	if !ok { fullMethod = {{$.Name}}_{{.Name}}_FullMethodName }
	info := &grpc.UnaryServerInfo{Server: server, FullMethod: fullMethod}
	return interceptor(ctx, request, info, func(ctx context.Context, value any) (any, error) {
		return method(ctx, value.(*{{.Request}}))
	})
}
{{end}}{{end}}
`
