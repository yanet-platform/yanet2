#!/bin/bash
set -euo pipefail
cd /tmp/yanet/l3b-ha
chmod +x ./*.sh
base=/mnt/yanet2/lab/scenarios/l3b-five-reals
cp "$base"/{demo.py,routes.yaml} ../l3b-demo/
bash "$base/setup.sh" bgp

command -v bird birdc
ip netns add client
ip link add ha0 type veth peer name bgp0 netns client
ip link set ha0 up
ip addr add 10.77.0.1/30 dev ha0
ip addr add fd77::1/64 dev ha0 nodad
ip link set kni0 netns client
ip -n client link set lo up
ip -n client link set bgp0 up
ip -n client addr add 10.77.0.2/30 dev bgp0
ip -n client addr add fd77::2/64 dev bgp0 nodad
ip -n client link set kni0 up
ip -n client addr replace 203.0.113.14/24 dev kni0
ip -n client addr replace 2001:db8:1::14/64 dev kni0 nodad
for gw in 203.0.113.1 2001:db8:1::1; do
    ip -n client neigh replace "$gw" lladdr 52:54:00:6b:ff:a1 nud permanent dev kni0
done
for role in bird peer; do
    ns=()
    if [[ $role == peer ]]; then ns=(ip netns exec client); fi
    "${ns[@]}" "$(command -v bird)" -c "$PWD/$role.conf" -s "/run/$role-ha.ctl" -P "/run/$role-ha.pid"
done
