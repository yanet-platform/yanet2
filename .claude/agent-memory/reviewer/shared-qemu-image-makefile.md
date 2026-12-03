# Shared-image functional Makefile

`tests/functional/Makefile` cleans in two modes: local (Makefile:170-185) and shared, taken when `YANET_QEMU_IMAGE` is non-empty (Makefile:43-52, 88-161). The shared branch is one `define clean_shared` blob whose guards use the non-POSIX `test -ef` operator (Makefile:104,110,118,126,137,140,152).
`tests/functional/framework/harness.go:333` resolves the image path; the written contract is `tests/functional/README.md:36-86`.
`tests/functional/test-makefile.sh` copies the Makefile into a temp sandbox, rewrites the literal `/tmp/yanet-test-vm` path in it and stubs every tool on PATH; it needs a non-root user for its chmod-000 input case.
