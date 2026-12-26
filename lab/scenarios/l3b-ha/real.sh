#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
if [[ $1 == restore-all ]]; then
    for i in {1..5}; do "$0" start "$i"; done
    exit
fi
[[ $2 =~ ^[1-5]$ ]] || exit 2
i=$2
fault=/run/l3b/fault-$i
unit=yanet-l3b-demo-$i
case $1 in
    stop) systemctl stop "$unit" "$unit-v6-0" "$unit-v6-1" ;;
    start)
        rm -f "$fault"
        for suffix in '' -v6-0 -v6-1; do
            case $suffix in
                '') addr=127.0.0.1 ;;
                -v6-0) addr=2001:db8:20::1 ;;
                -v6-1) addr=2001:db8:20::2 ;;
            esac
            if ! systemctl is-active --quiet "$unit$suffix"; then
                systemd-run --quiet --collect --unit="$unit$suffix" --property=Type=exec -- \
                    ip netns exec l3b-reals python3 /tmp/yanet/l3b-demo/real.py "$i" "$((18080+i))" "$addr"
            fi
        done ;;
    delay|error)
        if [[ $1 == delay ]]; then
            [[ $3 =~ ^[1-9][0-9]{0,4}$ ]] || exit 2
        else
            [[ $3 =~ ^[45][0-9]{2}$ ]] || exit 2
        fi
        echo "$1 $3" > "$fault.$$"
        mv "$fault.$$" "$fault" ;;
    *) exit 2 ;;
esac
