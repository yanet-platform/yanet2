# VXLAN device

## Control plane

The control plane builds vxlan devices in shared memory without cgo.
`controlplane/vxlanshm` writes what the dataplane reads
(`dataplane/config.h`): the device header and the tunnel its output
encapsulates packets into, with the VNI, the destination port, the MACs and
the IPv4 addresses. The service attaches its agent natively, publishes and
deletes devices through the native control plane and frees a replaced
device once no generation holds it.

A refused update reports its status:

| Request | Status |
| --- | --- |
| Tunnel settings the device cannot carry, a device or pipeline name its field cannot hold whole, or a weight past the bound | InvalidArgument |
| A pipeline the dataplane does not publish | FailedPrecondition |
| Agent memory exhausted | ResourceExhausted |
