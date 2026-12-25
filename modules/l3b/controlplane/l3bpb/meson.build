l3b_v2_protoc_gen = custom_target(
  'l3b-v2-protoc',
  output: 'l3b-v2.protoset',
  depfile: 'l3b-v2.protoset.d',
  input: meson.current_source_dir() / 'v2/l3b.proto',
  command: go_protoc + ['--dependency_out=@DEPFILE@', '@INPUT@'],
  build_by_default: true,
)
go_proto_targets += l3b_v2_protoc_gen
