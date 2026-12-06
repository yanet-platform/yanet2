#!/usr/bin/env bash
set -euo pipefail

for tool in ip sysctl iptables python3 curl jq systemd-run; do
    if ! command -v "$tool" >/dev/null; then
        printf 'The L3B lab guest requires %s.\n' "$tool" >&2
        exit 1
    fi
done

namespace=l3b-reals
vip=198.51.100.10
ip netns add "$namespace"
ip link set kni1 netns "$namespace"
ip -n "$namespace" link set lo up
ip -n "$namespace" link set kni1 address 02:00:00:00:00:b1 up
ip -n "$namespace" addr add 192.0.2.11/24 dev kni1
ip -n "$namespace" neigh replace 192.0.2.1 lladdr 02:00:00:00:00:f1 nud permanent dev kni1
ip -n "$namespace" route add 203.0.113.14/32 via 192.0.2.1 dev kni1
ip route replace "$vip/32" via 203.0.113.1 dev kni0 src 203.0.113.14

# Only this isolated namespace accepts the loopback destination after DNAT.
ip netns exec "$namespace" sysctl -qw net.ipv4.conf.all.rp_filter=0 \
    net.ipv4.conf.kni1.rp_filter=0 net.ipv4.conf.kni1.route_localnet=1
ip netns exec "$namespace" iptables -w 2 -t raw -A PREROUTING -i kni1 -d 127.0.0.0/8 -j DROP

for index in {1..5}; do
    address=192.0.2.$((10 + index))
    port=$((18080 + index))
    tunnel=real-$index
    if (( index != 1 )); then
        ip -n "$namespace" addr add "$address/32" dev kni1
    fi
    ip -n "$namespace" link add "$tunnel" type ipip local "$address" remote 192.0.2.1 dev kni1
    ip -n "$namespace" link set "$tunnel" up
    ip netns exec "$namespace" sysctl -qw "net.ipv4.conf.$tunnel.rp_filter=0" \
        "net.ipv4.conf.$tunnel.route_localnet=1"
    ip netns exec "$namespace" iptables -w 2 -t nat -A PREROUTING -i "$tunnel" \
        -s 203.0.113.14 -d "$vip" -p tcp --dport 18080 -j DNAT --to-destination "127.0.0.1:$port"
    systemd-run --quiet --unit="yanet-l3b-demo-$index" --property=Type=exec -- \
        ip netns exec "$namespace" python3 /tmp/yanet/l3b-demo/real.py "$index" "$port"
    ready=false
    for attempt in {1..20}; do
        if response=$(ip netns exec "$namespace" curl --noproxy '*' -fs --max-time 1 "http://127.0.0.1:$port/") &&
            [[ "$response" == "real-$index (127.0.0.1:$port)" ]]; then
            ready=true
            break
        fi
        sleep 0.1
    done
    if ! "$ready"; then
        journalctl -u "yanet-l3b-demo-$index" -n 10 --no-pager >&2
        exit 1
    fi
done
