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

## Forwarding cost

`BenchmarkPlainForward` sends 32 identical 60-byte ICMPv4 frames per
burst through the native worker. Both cases check delivery before timing.
The second path adds a `forward IN` redirect and a second pipeline traversal
before `forward OUT`.

| Path | Baseline 2f9b55f6b | Plain devices only |
| --- | ---: | ---: |
| Direct OUT | 87.71 Mpps | 86.31 Mpps |
| IN then OUT | 55.64 Mpps | 56.12 Mpps |

These are medians from four ABBA cycles on one pinned Ryzen 9 7950X core
with release builds. Both changes fell within the spread of six baseline
runs. The extra hop cost a paired median of 6.32 ns per packet. The
harness excludes NIC I/O. CPU frequency and sibling load were uncontrolled.

```sh
go test -run '^$' -bench '^BenchmarkPlainForward$' -benchtime=400000x -count=8 -cpu=1 ./modules/forward/tests/functional
```
