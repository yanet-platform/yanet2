ynpb_gen = custom_target(
  'ynpb-protoc',
  output: 'ynpb.protoset',
  input: meson.current_source_dir() / 'v1/device.proto',
  command: go_protoc + ['@INPUT@'],
  depends: [common_protoc_gen],
  build_by_default: true,
)
go_proto_targets += ynpb_gen
