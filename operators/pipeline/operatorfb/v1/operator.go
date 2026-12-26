package operatorfb

import "google.golang.org/grpc"

// RegisterPipelineOperatorServiceServer advertises the operator in the gateway.
//
// The FlatBuffers compiler requires at least one method per service.
// Pipeline management currently runs entirely from YAML.
func RegisterPipelineOperatorServiceServer(server *grpc.Server) string {
	const name = "operators.pipeline.operatorfb.v1.PipelineOperatorService"
	server.RegisterService(&grpc.ServiceDesc{ServiceName: name}, nil)
	return name
}
