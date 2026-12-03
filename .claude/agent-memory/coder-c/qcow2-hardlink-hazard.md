# qcow2 hardlink hazard

Never `cp -al` `tests/functional/*.qcow2` into a second checkout sharing a container: `make -C tests/functional prepare-vm` recreates `yanet-test.qcow2` via qemu-img truncate-in-place, so the write lands on the shared inode and silently destroys the other checkout's image and breaks its `booted-v3`/baseline backing chains (garbage file contents after `-loadvm`, e.g. corrupt guest `argparse.py`, "DPDK setup failed" at devbind). Copy or re-prepare images per checkout instead.
