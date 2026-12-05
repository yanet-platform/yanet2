# The object's layout, its worker accessor for the dataplane and its type
# constructor; the control plane builds rings natively.
ring_dependencies = [
  lib_common_dep,
]

sources = files(
  'ring_object.c',
)

lib_ring_objects = static_library(
  'ring_objects',
  sources,
  dependencies: ring_dependencies,
  install: false,
)

lib_ring_objects_dep = declare_dependency(
  link_with: [lib_ring_objects],
  link_args: [
    '-Wl,--require-defined=new_object_ring',
    '-Wl,--export-dynamic-symbol=new_object_ring',
  ],
  dependencies: ring_dependencies,
)

dataplane_object_deps += lib_ring_objects_dep
