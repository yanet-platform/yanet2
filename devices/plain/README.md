# Plain device

## Control plane

The control plane builds plain devices in shared memory without cgo: a
device header naming the pipelines its input and output run, built by the
native control plane. The service attaches its agent natively, publishes
and deletes devices through the native control plane and frees a replaced
device once no generation holds it. `ShowDevice` reads the device from one
pinned generation.

A refused update reports its status:

| Request | Status |
| --- | --- |
| A device or pipeline name its field cannot hold whole, or a weight past the bound | InvalidArgument |
| A pipeline the dataplane does not publish | FailedPrecondition |
| Agent memory exhausted | ResourceExhausted |
