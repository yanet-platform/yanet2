# worker-snapshot

Samples workers' counters straight from the dataplane shared memory and
prints them on `SIGINT`, one worker after another: the first line of each as
absolute values, every following line as the delta from the previous one.
Samples that saw the same iteration as the previous sample of their worker
are dropped.

```
make -C scripts/worker-snapshot
scripts/worker-snapshot/worker-snapshot [--storage path] [--interval us] [--window ms] <instance> <worker>...
```

The storage defaults to `/dev/hugepages/yanet`. Without `--interval` the tool
spins on the counters and keeps one snapshot per observed iteration; an
interval in microseconds paces the sampling instead.

Output is a space-aligned table, each numeric column as wide as its widest
value: the wall-clock `time` of the sample (UTC
`YYYY-MM-DDTHH:MM:SS.nnnnnnnnn`, absolute on every line), `tsc`,
`iterations`, `gen`, `rx` (packets read), `tx` (packets the worker's own
device transmit bursts accepted; packets handed to other workers are not
included), `oob`, `series32`, `series30` and
`rx_bursts`, the burst-size histogram listed as `bucket:count` for the
non-zero buckets.

`series32` is the length of the run of full-size bursts (32 packets) a line
ends or breaks, and `series30` the run of bursts of 30 packets or more: a
series grows while every burst in the line is that large, stays when the
line holds no burst, and drops to zero when a smaller burst appears, as the
counters do not record the order of bursts within a line. An empty poll
counts as a burst of its own, so a run does not reach across an idle line.
The first line is counted from zero, and a counter that went backwards, as
after a dataplane restart, ends a run.

`oob` adds up, over the devices a worker polls, the port statistic
`rx_out_of_buffer` where the port carries it (mlx5) and its
`rx_missed_errors` otherwise: packets the NIC dropped for lack of receive
buffers. The statistic belongs to the whole port, so the same increase shows
on every captured worker polling that device. The dataplane refreshes port
statistics every 10 ms, so an increase shows on the first line sampled after
the refresh carrying it: `oob` places a burst of drops within about a 10 ms
window of lines, not on the rounds that dropped the packets.

For that reason only the lines within 20 ms before and after a line where
`oob` grew are printed; `--window ms` (short `-w`) changes the half-width, and
`--window 0` prints every line. The series columns are still followed over
the whole capture, so a kept line shows the run it belongs to. The first
line of a worker carries absolute values and is usually outside every
window, so a printed `oob` is a delta.

Several workers, comma-separated or as separate arguments, are sampled in the
same loop and printed one after another, each under its own `# worker` title.
At most 256 workers can be named, each once.
