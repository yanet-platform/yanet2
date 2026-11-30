# VLAN device

## Control plane

The control plane builds vlan devices in shared memory without cgo.
`controlplane/vlanshm` writes what the dataplane reads
(`dataplane/config.h`): the device header and the vlan its output tags
packets with, 0 leaving them untagged. The service attaches its agent
natively, publishes and deletes devices through the native control plane
and frees a replaced device once no generation holds it. `ShowDevice`
reads the vlan and the pipelines from one pinned generation.

A refused update reports its status:

| Request | Status |
| --- | --- |
| A device or pipeline name its field cannot hold whole, or a weight past the bound | InvalidArgument |
| A pipeline the dataplane does not publish | FailedPrecondition |
| Agent memory exhausted | ResourceExhausted |
