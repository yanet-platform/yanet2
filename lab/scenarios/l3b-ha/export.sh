#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
case $1 in
    announce) action=enable ;;
    withdraw) action=disable ;;
    *) exit 2 ;;
esac
echo "Manual BIRD $1"
birdc -s /run/bird-ha.ctl "$action \"vip*\""
