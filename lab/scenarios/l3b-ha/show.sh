#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
exec python3 -u monitor.py "$@"
