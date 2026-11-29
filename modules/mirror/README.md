# Mirror

## Control plane

The control plane builds mirror configurations in shared memory without
cgo. `controlplane/mirrorshm` compiles a ruleset into what the dataplane
reads (`dataplane/config.h`): the module header, one target per rule with
its device, mode and counter, the device links, and the l2, IPv4 and IPv6
classifiers and filters packets are matched through. The service attaches
its agent natively, publishes and deletes configurations through the native
control plane and frees a replaced one once no generation holds it.

A refused update reports its status; the first two refusals come before
anything is allocated:

| Request | Status |
| --- | --- |
| No rules, or an unknown mode | InvalidArgument |
| A module, target, counter or device name its field cannot hold whole | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
