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

## Run a pipeline before weighted selection

To terminate VXLAN before choosing a pipeline by inner flow hash, create
a pipeline named `terminate` containing the VXLAN termination module.
Bind it first, followed by the existing weighted pipelines. The update
replaces both directions, so include the output bindings too.

```sh
yanet-cli device plain update -n port0 -i terminate:before -i blue:1 -i green:1 -o send:1
```

The equivalent input bindings in the pipeline operator are

```yaml
input:
  - name: terminate
    before_selection: true
    weight: 0
  - name: blue
    weight: 1
  - name: green
    weight: 1
```

Each direction can have one such binding. It must come first and have
weight zero. A zero weight alone still excludes a pipeline from selection.
The device handler runs first. The marked pipeline runs once per invocation,
including idle wakeups, before the remaining pipelines receive packets.
Packets that reach the split without any positive weight are dropped.

For paced replay, replace `terminate` with a pipeline containing the
traffic generator. For VLAN rewriting before output classification,
place the rewrite pipeline first with `-o tag:before -o send:1`.

This requires shared-memory layout `0x0021`. Upgrade both planes and the
clients that write bindings together, stop old processes and recreate
shared memory. Older clients can lose the flag on replacement.
