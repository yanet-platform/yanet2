#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
bird=(timeout 5s birdc -s /run/bird-ha.ctl)
failed=0
case $1 in
    announce)
        echo "Manual BIRD announce"
        if "${bird[@]}" "enable vip4" && "${bird[@]}" "enable vip6"; then
            exit 0
        fi
        echo "Announcement failed; withdrawing both VIP protocols" >&2
        failed=1
        ;;
    withdraw) echo "Manual BIRD withdraw" ;;
    *) exit 2 ;;
esac
for protocol in vip4 vip6; do
    "${bird[@]}" "disable $protocol" || failed=1
done
for query in "protocol vip4" "protocol vip6" "export client4" "export client6"; do
    if ! "${bird[@]}" "show route $query count" | grep '^0 of '; then
        echo "Cannot verify local withdrawal: $query" >&2
        failed=1
    fi
done
exit "$failed"
