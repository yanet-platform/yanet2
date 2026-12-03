# Functional shared-image branch

Branch `fix/functional-shared-image` (worktree `.agent-state/worktrees/shared-qemu-image`) is PR #2905 \"fix(functional)!: honor shared image selection\", base `main`, head 01df2eea842696b0014a8656e463ddcf6eeeafcc; commit dd5f0c726 added the shared-image Makefile support and the large sandbox, 01df2eea trimmed it.
At head 01df2eea the `build-asan-test` job fails (run 40688561429, job 122817184215) and the CI Gate fails with it; the functional and lab jobs pass. `make test-asan-only` (root Makefile:334-347) excludes only `tests/functional/main` from Go tests, so `tests/functional/` changes cannot affect that job.
