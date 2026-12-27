route_operator_protoc_gen = custom_target(
  'route-operator-protoc',
  output: 'route-operator.protoset',
  depfile: 'route-operator.protoset.d',
  input: meson.current_source_dir() / 'v1/route.proto',
  command: go_protoc + ['--dependency_out=@DEPFILE@', '@INPUT@'],
  build_by_default: true,
)
go_proto_targets += route_operator_protoc_gen
