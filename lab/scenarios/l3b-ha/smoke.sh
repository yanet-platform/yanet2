#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
./real.sh restore-all
for service in l3b-demo l3b-demo-v6-hash l3b-demo-v6-wrr; do
    python3 ../l3b-demo/demo.py health "$service"
done
./export.sh announce
./show.sh up
./show.sh > traffic.log 2>&1 &
pid=$!
trap 'kill "$pid" || true; ./real.sh restore-all; ./export.sh announce' EXIT
./real.sh stop 1
./real.sh delay 3 2000
./real.sh error 4 500
vips=(198.51.100.10 2001:db8:10::10 2001:db8:10::11)
check_faults() {
    local vip
    for vip in "${vips[@]}"; do
        awk -v vip="$vip" '$2 == vip && /HTTP-500/ && /Connection refused/ && /timed out/ {
            print; found=1; exit
        } END {exit !found}' traffic.log || return 1
    done
}
for attempt in {1..30}; do
    if check_faults >/dev/null; then
        break
    fi
    sleep 1
done
check_faults
./real.sh restore-all
for address in 127.0.0.1 '[2001:db8:20::1]' '[2001:db8:20::2]'; do
    for i in {1..5}; do
        endpoint="$address:$((18080+i))"
        reply=$(ip netns exec l3b-reals curl --noproxy '*' -gfsS --max-time 1 \
            --retry 4 --retry-delay 1 --retry-all-errors "http://$endpoint/")
        [[ $reply == "real-$i ($endpoint)" ]] || exit 1
    done
done
./show.sh up
./export.sh withdraw
./show.sh down
sleep 4
./export.sh announce
./show.sh up
sleep 4
kill -0 "$pid"
tail -3 traffic.log
for vip in "${vips[@]}"; do
    awk -v vip="$vip" '$2 == vip && $3 == "peer=False" && /Network is unreachable/ {print; found=1; exit} END {exit !found}' traffic.log
    grep -F "$vip HTTP recovery" traffic.log
done
