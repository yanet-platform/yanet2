#!/usr/bin/env bash
set -euo pipefail

if [[ ${1:-} == live ]]; then
    cd /tmp/yanet/l3b-demo
    python3 - <<'PY'
import fcntl
import json
import signal
import subprocess

import adapter
import demo
import live

lock = open(live.__file__)
fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
signal.signal(signal.SIGTERM, signal.default_int_handler)
signal.signal(signal.SIGHUP, signal.default_int_handler)
if live.TERMINAL_FENCE.exists():
    live.release_terminal()

for name, (vip, scheduler, _) in demo.ALL_VIPS.items():
    mode = adapter.status(name)['vs_state']['wlc']['mode']
    if mode != {'wrr': 1, 'hash': 2, 'wlc': 3}[scheduler]:
        raise RuntimeError(f'{name}: expected {scheduler}, got scheduler {mode}')
    adapter.wait(name, lambda rows: all(r.get('effective_enabled') and
                                        int(r.get('deadline_ms', 0)) > demo.now() + 1000 for r in rows))
    print('ready', name, demo.now(), flush=True)
    batch = live.sample(vip)
    print(name, json.dumps(batch), flush=True)
    if batch['errors'] or sum(c > 0 for c in batch['counts']) < 2:
        raise RuntimeError(f'{name}: expected multiple HTTP responders')

def measure(label, first):
    batch = live.sample()
    print(label, json.dumps(batch), flush=True)
    if batch['errors'] or bool(batch['counts'][0]) != first:
        raise RuntimeError(f'{label}: unexpected WRR responses')
    return batch['counts']


try:
    live.set_weights(live.WEIGHTED)
    for name in demo.ALL_VIPS:
        if name != live.SERVICE:
            adapter.wait(name, lambda rows: all(row.get('configured_weight') == 1 and
                                                row.get('effective_enabled') for row in rows))
    counts = measure('weighted', True)
    if any(not count or abs(count - 2 * weight) > max(1, weight // 3)
           for count, weight in zip(counts, live.WEIGHTED, strict=True)):
        raise RuntimeError('expected 10:5:3:1:1 WRR shares')
    adapter.state(live.SERVICE, demo.REALS[0], False)
    live.observed(live.SERVICE, 1, True)
    measure('drained', False)
    adapter.state(live.SERVICE, demo.REALS[0], True)
    measure('enabled', True)
    if live.fence('-C'):
        raise RuntimeError('unexpected pre-existing probe rule')
    try:
        live.TERMINAL_FENCE.touch()
        live.fence('-I')
        live.observed(live.SERVICE, 1, False)
        measure('probe down', False)
    finally:
        live.release_terminal()
    live.observed(live.SERVICE, 1, True)
    measure('probe restored', True)
finally:
    try:
        adapter.state(live.SERVICE, demo.REALS[0], True)
    finally:
        live.set_weights(live.EQUAL)


def check(up):
    for name, (vip, _, _) in demo.ALL_VIPS.items():
        adapter.wait(name, lambda rows: all(row.get('health_eligible') is up and
                                           row.get('effective_enabled') is up and
                                           (not up or int(row.get('deadline_ms', 0)) > demo.now() + 1000)
                                           for row in rows), fresh=up)
        batch = live.sample(vip)
        print('checker traffic', up, name, json.dumps(batch), flush=True)
        if (batch['invalid_http'] or batch['connect_timeouts'] != (0 if up else live.BATCH)
                or batch['errors'] != (0 if up else live.BATCH)
                or sum(batch['counts']) != (live.BATCH if up else 0)):
            raise RuntimeError(f'{name}: unexpected traffic after checker transition')
    print('checker eligible:', up, flush=True)

try:
    subprocess.run(['systemctl', 'stop', 'l3b-live-checker'], check=True)
    check(False)
finally:
    subprocess.run(['systemctl', 'start', 'l3b-live-checker'], check=True)
check(True)
print(json.dumps(adapter.current()))
PY
    exit
fi

cli=/tmp/yanet/cli
service=l3b-demo
demo=/tmp/yanet/l3b-demo/demo.py
change_state() {
    local action=disable
    if [[ ${2:-} == --enabled ]]; then action=enable; fi
    python3 "$demo" "$action" "$service" "192.0.2.$((11 + $1))"
}
request() {
    curl --noproxy '*' -fsS --max-time 5 "$@" http://198.51.100.10:18080/
}
matches_real() {
    local response=$1 limit=$2
    [[ "$response" =~ ^real-([1-5])\  ]] || return 1
    local real=${BASH_REMATCH[1]}
    (( real <= limit )) && [[ "$response" == "real-$real (127.0.0.1:$((18080 + real)))" ]]
}
show_service() {
    python3 "$demo" snapshot "$service"
}
checked_request() {
    local response
    if ! response=$(request); then
        printf 'VIP connection failed %s.\n' "$1" >&2
        show_service >&2
        return 1
    fi
    printf '%s\n' "$response"
}
counters() {
    show_service | jq -e '.counters'
}

for index in {0..4}; do
    change_state "$index" --enabled
    expected="real-$((index + 1)) (127.0.0.1:$((18081 + index)))"
    if ! response=$(request); then
        printf 'VIP connection failed with only %s enabled.\n' "$expected" >&2
        journalctl -u "yanet-l3b-demo-$((index + 1))" -n 5 --no-pager >&2
        exit 1
    fi
    if [[ "$response" != "$expected" ]]; then
        printf 'VIP returned %q, expected %q\n' "$response" "$expected" >&2
        exit 1
    fi
    printf 'VIP -> %s\n' "$response"
    change_state "$index"
done

# An empty ring cannot pass the disable check by hashing to another real.
show_service | jq -e '.enabled == [false, false, false, false, false]' >/dev/null
before=$(counters | jq -er .ring_empty)
status=0
request --connect-timeout 1 2>/dev/null || status=$?
after=$(counters | jq -er .ring_empty)
if (( status != 28 || after <= before )); then
    printf 'Expected a timeout and an L3B empty-ring drop, got curl=%d, ring_empty=%d -> %d.\n' "$status" "$before" "$after" >&2
    exit 1
fi
printf 'Disabled the last enabled real. L3B dropped the new connection.\n'

for index in {0..4}; do
    change_state "$index" --enabled
done
change_state 4
show_service | jq -e '.enabled == [true, true, true, true, false]' >/dev/null
before=$(counters)
response=$(checked_request 'with real-5 disabled')
if ! matches_real "$response" 4; then
    printf 'New connection with real-5 disabled returned %q\n' "$response" >&2
    exit 1
fi
real=${response#real-}
real=${real%% *}
after=$(counters)
jq -en --argjson before "$before" --argjson after "$after" --arg name "192.0.2.$((real + 10))" '
    ([$before[$name], $after[$name], $before["192.0.2.15"], $after["192.0.2.15"]] | all(.[]; type == "number"))
    and ($after[$name] > $before[$name] and $after["192.0.2.15"] == $before["192.0.2.15"])
    or error("expected the answering real counter to advance, not the disabled real counter")
' >/dev/null
printf 'With real-5 disabled, new connection -> %s (counters verified)\n' "$response"

restore_reals() {
    local status=$? index
    for index in {0..3}; do
        if ! change_state "$index" --enabled; then
            printf 'Failed to restore real-%d.\n' "$((index + 1))" >&2
            if (( status == 0 )); then status=1; fi
        fi
    done
    exit "$status"
}

# Isolate real-5 so the new connection cannot hash to another real.
change_state 4 --enabled
(
    trap restore_reals EXIT
    for index in {0..3}; do
        change_state "$index"
    done
    show_service | jq -e '.enabled == [false, false, false, false, true]' >/dev/null
    before=$(counters | jq -er '.["192.0.2.15"] | numbers')
    port=$(python3 "$demo" recovery-port "$service")
    response=$(request --local-port "$port")
    after=$(counters | jq -er '.["192.0.2.15"] | numbers')
    if [[ "$response" != 'real-5 (127.0.0.1:18085)' ]] || (( after <= before )); then
        printf 'Expected restored real-5, got %q, packets %d -> %d.\n' "$response" "$before" "$after" >&2
        exit 1
    fi
    printf 'Restored real-5 -> %s (counter verified)\n' "$response"
)
response=$(checked_request 'after re-enabling real-5')
if ! matches_real "$response" 5; then
    printf 'Unexpected response with all reals enabled: %q\n' "$response" >&2
    exit 1
fi
printf 'New connection with all reals enabled -> %s\n' "$response"

show_service | jq -e '.enabled == [true, true, true, true, true]' >/dev/null
"$cli/yanet-cli-l3b" v2 vs list-sessions --name "$service" --format json |
    jq -se '([.[].real] | unique | length == 5) or error("expected sessions for five reals")' >/dev/null
counters | jq -e '[to_entries[] | select(.key | startswith("192.0.2.")) | .value] |
    length == 5 and all(.[]; . > 0)' >/dev/null
printf 'All five reals enabled. Sessions and counters observed for all five.\n'

request6() {
    curl --noproxy '*' -gfsS --max-time 5 "http://[$1]:18080/"
}

check_ipv6() {
    local service=$1 vip=$2 listener="[$3]" slot=$4 min_reals=$5
    local index expected response real before after
    local -A answers=()

    show_service | jq -e '.enabled == [false, false, false, false, false]' >/dev/null
    for index in {0..4}; do
        change_state "$index" --enabled
        expected="real-$((index + 1)) ($listener:$((18081 + index)))"
        if ! response=$(request6 "$vip") || [[ "$response" != "$expected" ]]; then
            printf '%s with only %s enabled returned %q\n' "$service" "$expected" "$response" >&2
            journalctl -u "yanet-l3b-demo-$((index + 1))-v6-$slot" -n 5 --no-pager >&2
            return 1
        fi
        printf '%s (only real %d enabled) -> %s\n' "$service" "$((index + 1))" "$response"
        change_state "$index"
    done

    for index in {0..4}; do
        change_state "$index" --enabled
    done
    show_service | jq -e '.enabled == [true, true, true, true, true]' >/dev/null
    before=$(counters)
    # Each curl opens a new connection. Count responders, not their order.
    for index in {1..20}; do
        response=$(request6 "$vip")
        if [[ ! "$response" =~ ^real-([1-5])\  ]] ||
            [[ "$response" != "real-${BASH_REMATCH[1]} ($listener:$((18080 + BASH_REMATCH[1])))" ]]; then
            printf '%s returned an unexpected response: %q\n' "$service" "$response" >&2
            return 1
        fi
        real=192.0.2.$((BASH_REMATCH[1] + 10))
        answers[$real]=1
        printf '%s -> %s\n' "$service" "$response"
    done
    if (( ${#answers[@]} < min_reals )); then
        printf '%s selected %d reals, expected at least %d.\n' "$service" "${#answers[@]}" "$min_reals" >&2
        return 1
    fi

    after=$(counters)
    jq -en --argjson before "$before" --argjson after "$after" --args '
        all(("incoming", $ARGS.positional[]); . as $name |
            ($before[$name] | type) == "number" and ($after[$name] | type) == "number"
            and $after[$name] > $before[$name])
        or error("expected incoming and answering real packet counters to advance")
    ' "${!answers[@]}" >/dev/null
    printf '%s: %d distinct reals (counters verified)\n' "$service" "${#answers[@]}"
}

check_ipv6 l3b-demo-v6-hash 2001:db8:10::10 2001:db8:20::1 0 2
check_ipv6 l3b-demo-v6-wrr 2001:db8:10::11 2001:db8:20::2 1 2
