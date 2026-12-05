# L3B ring operation-ordering model

The model checks server selection under three mutations: ring growth,
shrink and clearing. A reader accepts a result only when both even
versions match; the length and the selected entry must belong to that
version.

The writer performs release stores of the version, the entries and the
length. The reader performs acquire loads of the version, the length,
the selected entry and the version again. Reading a new entry or a new
length carries the odd version into that final check, so a reader
cannot accept data of a newer mutation under an older version. The
version check also covers an empty ring.

Writers run sequentially and fail rather than wrap the version number.
Once versions are exhausted, the virtual service must be replaced; the
replacement keeps the session table. If a writer dies with an odd
version published, the ring requires a virtual service replacement;
there is no automatic recovery.

## Reproducing

Run the commands from the repository root. Keep the full output and the
exit code of every variant. The image ships GenMC 0.20.0 and LLVM
19.1.7.

```bash
image=genmc/genmc@sha256:a01682f5a7ec385efc4415f536b0afcafc47523a987af036dae62169c04fa709
docker run --rm --network none --read-only --tmpfs /tmp:rw,size=256m \
  -v "$PWD/modules/l3b/tests/ring:/proof:ro" -w /proof "$image" \
  genmc --ra --disable-mm-detector --disable-estimation --print-error-trace -- real_ring.c
```

Run the same command with extra compiler flags after `--`, before
`real_ring.c`:

| Variant | Flags | Expected code |
|---|---|---:|
| Fixed C | none | 0 |
| Relaxed entry ops | `-DENTRY_STORE=memory_order_relaxed -DENTRY_LOAD=memory_order_relaxed` | 42 |
| Weak entry load | `-DENTRY_LOAD=memory_order_relaxed` | 42 |
| Weak count load | `-DCOUNT_LOAD=memory_order_relaxed` | 42 |
| SC stores | `-DENTRY_STORE=memory_order_seq_cst -DCOUNT_STORE=memory_order_seq_cst -DSEQUENCE_STORE=memory_order_seq_cst` | 0 |
| SC stores, weak entry load | The three SC flags plus `-DENTRY_LOAD=memory_order_relaxed` | 42 |

Negative variants must produce a counterexample, not a compile or
runtime error. Without the negative variants a passing result proves
nothing.

The `.github/workflows/l3b-ring-model.yml` workflow runs the same six
variants on every change to the model, to a writer or to the reader. A
variant passes when the model checker exits with the expected code, and
a negative variant must also report an assertion violation.

## Scope

The model uses one writer thread, one reader thread, three mutations
and a constant scheduler value. It checks a single selection attempt;
a failed attempt says nothing about packet processing success. Any
completed run requires at least one accepted outcome.

The SC variant uses C atomics and never executes Go. The model does not
check actual AArch64 instructions, alignment, counters or shared-memory
reclamation. Go/C execution on hardware ARM64 and machine-instruction
validation need separate evidence; a successful finite model does not
replace them.
