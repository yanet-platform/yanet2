#!/usr/bin/env bash
set -euo pipefail

for tool in ip sysctl iptables ip6tables python3 curl jq systemd-run; do
    if ! command -v "$tool" >/dev/null; then
        printf 'The L3B lab guest requires %s.\n' "$tool" >&2
        exit 1
    fi
done

namespace=l3b-reals
vip=198.51.100.10
vips6=(2001:db8:10::10 2001:db8:10::11)
listeners6=(2001:db8:20::1 2001:db8:20::2)
if [[ ${1:-} == live ]]; then
    vips6+=(2001:db8:10::12)
    listeners6+=(2001:db8:20::3)
fi
client6=2001:db8:1::14
ip netns add "$namespace"
sysctl -qw net.ipv4.tcp_tw_reuse=1
sysctl -qw net.ipv4.ip_local_port_range="10240 65535"
ip link set kni1 netns "$namespace"
ip -n "$namespace" link set lo up
ip -n "$namespace" link set kni1 address 02:00:00:00:00:b1 up
ip -n "$namespace" addr add 192.0.2.11/24 dev kni1
ip -n "$namespace" neigh replace 192.0.2.1 lladdr 02:00:00:00:00:f1 nud permanent dev kni1
ip -n "$namespace" route add 203.0.113.14/32 via 192.0.2.1 dev kni1
if [[ ${1:-} != bgp ]]; then
    ip route replace "$vip/32" via 203.0.113.1 dev kni0 src 203.0.113.14
    ip -6 addr add "$client6/128" dev kni0 nodad
    for vip6 in "${vips6[@]}"; do
        ip -6 route replace "$vip6/128" via fe80::1 dev kni0 src "$client6"
    done
fi
ip -n "$namespace" -6 route add "$client6/128" dev kni1
ip -n "$namespace" -6 neigh replace "$client6" lladdr 02:00:00:00:00:f1 nud permanent dev kni1

# Only this isolated namespace accepts the loopback destination after DNAT.
ip netns exec "$namespace" sysctl -qw net.ipv4.conf.all.rp_filter=0 \
    net.ipv4.conf.kni1.rp_filter=0 net.ipv4.conf.kni1.route_localnet=1
ip netns exec "$namespace" iptables -w 2 -t raw -A PREROUTING -i kni1 -d 127.0.0.0/8 -j DROP
# Give each VIP a distinct post-DNAT tuple even if the client reuses a port.
for listener6 in "${listeners6[@]}"; do
    ip -n "$namespace" -6 addr add "$listener6/128" dev lo nodad
    ip netns exec "$namespace" ip6tables -w 2 -t raw -A PREROUTING -i kni1 -d "$listener6" -j DROP
done

start_listener() {
    local index=$1 port=$2 address=$3 endpoint=$4 unit=$5 response attempt
    systemd-run --quiet --unit="$unit" --property=Type=exec -- \
        ip netns exec "$namespace" python3 /tmp/yanet/l3b-demo/real.py "$index" "$port" "$address"
    for attempt in {1..20}; do
        if response=$(ip netns exec "$namespace" curl --noproxy '*' -gfs --max-time 1 "http://$endpoint/") &&
            [[ "$response" == "real-$index ($endpoint)" ]]; then
            return 0
        fi
        sleep 0.1
    done
    journalctl -u "$unit" -n 10 --no-pager >&2
    return 1
}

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
    sit=sit-real-$index
    ip -n "$namespace" link add "$sit" type sit local "$address" remote 192.0.2.1 dev kni1
    ip -n "$namespace" link set "$sit" up
    start_listener "$index" "$port" 127.0.0.1 "127.0.0.1:$port" "yanet-l3b-demo-$index"
    for slot in "${!vips6[@]}"; do
        listener6=${listeners6[$slot]}
        ip netns exec "$namespace" ip6tables -w 2 -t nat -A PREROUTING -i "$sit" \
            -s "$client6" -d "${vips6[$slot]}" -p tcp --dport 18080 -j DNAT --to-destination "[$listener6]:$port"
        start_listener "$index" "$port" "$listener6" "[$listener6]:$port" "yanet-l3b-demo-$index-v6-$slot"
    done
done

# DNAT and server TIME_WAIT entries can outlive several 10k bursts.
if [[ $(sysctl -n net.netfilter.nf_conntrack_max) -lt 65536 ]]; then
    sysctl -qw net.netfilter.nf_conntrack_max=65536
fi
if [[ $(ip netns exec "$namespace" sysctl -n net.ipv4.tcp_max_tw_buckets) -lt 65536 ]]; then
    ip netns exec "$namespace" sysctl -qw net.ipv4.tcp_max_tw_buckets=65536
fi

if [[ ${1:-} == live ]]; then
    cd /run/l3b
    for tool in yanet-l3b-operator yanet-l3b-healthchecker yanet-acl-operator acl-submit l3b-lab; do
        install -m 700 "/mnt/yanet2/build/l3b-live/$tool" "$tool"
    done
    install -m 600 /mnt/yanet2/build/l3b-live/acl.yaml acl.yaml
    ip link add probe-host type veth peer name probe-real netns "$namespace"
    ip addr add 169.254.90.1/30 dev probe-host
    ip link set probe-host up
    ip -n "$namespace" addr add 169.254.90.2/30 dev probe-real
    ip -n "$namespace" link set probe-real up
    echo 'server: {endpoint: "169.254.90.2:8098"}' > checker.yaml
    cat > operator.yaml <<'YAML'
checker: "169.254.90.2:8098"
delivery_allowance: 4s
controlplane:
  gateway: {name: local, endpoint: "[::1]:8080"}
  module: l3b-demo
YAML
    cat > /run/systemd/system/l3b-live-checker.service <<'UNIT'
[Service]
Type=exec
NetworkNamespacePath=/run/netns/l3b-reals
ExecStart=/run/l3b/yanet-l3b-healthchecker --config /run/l3b/checker.yaml
UNIT
    systemctl daemon-reload
    systemctl start l3b-live-checker
    systemd-run --unit=l3b-live-acl --property=Type=exec -- \
        /run/l3b/yanet-acl-operator --config /run/l3b/acl.yaml
    systemd-run --unit=l3b-live-operator --property=Type=exec -- \
        /run/l3b/yanet-l3b-operator --config /run/l3b/operator.yaml
    systemd-run --unit=l3b-live-cleanup --on-active=10s --on-unit-active=10s --timer-property=AccuracySec=1s -- \
        python3 /tmp/yanet/l3b-demo/web.py cleanup
    systemctl show -p Id -p MainPID -p ExecStart l3b-live-{checker,operator,acl}
fi
