# Traffic generator device

## Control plane

The control plane builds trafgen devices in shared memory without cgo.
`controlplane/trafgenshm` writes what the dataplane reads
(`dataplane/config.h`): the device header, the rate, the frames it replays
with their lengths and offsets and a pacing state per worker. The service
attaches its agent natively and rebuilds the device with the frames, rate
and pipelines kept across calls, publishes and deletes devices through the
native control plane and frees a replaced device once no generation holds
it.

A refused write reports its status:

| Request | Status |
| --- | --- |
| A frame past 65,535 bytes, frames past the 32-bit offset range, a device or pipeline name its field cannot hold whole, or a weight past the bound | InvalidArgument |
| A pipeline the dataplane does not publish | FailedPrecondition |
| Agent memory exhausted | ResourceExhausted |
