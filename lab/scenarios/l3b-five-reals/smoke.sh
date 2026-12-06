#!/usr/bin/env bash
set -euo pipefail

cli=/tmp/yanet/cli
service=l3b-demo
change_state() {
    "$cli/yanet-cli-l3b" update-real-server-state --name "$service" --index "$@"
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
    "$cli/yanet-cli-l3b" show-service --name "$service" --format json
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
    "$cli/yanet-cli-counters" --kind object --format json "$@" |
        jq -e --arg service "$service" '
            reduce (.groups[] | select(any(.tags[]; .key == "object_type" and .value == "l3b_virtual_service"))
                | select(any(.tags[]; .key == "object_name" and .value == $service))
                | .counters[]) as $counter ({};
                .[$counter.name] += ([$counter.instances[].values[0]] | add))
        '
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
show_service | jq -e '[.real_servers[].enabled] == [false, false, false, false, false]' >/dev/null
before=$(counters ring_empty | jq -er .ring_empty)
status=0
request --connect-timeout 1 2>/dev/null || status=$?
after=$(counters ring_empty | jq -er .ring_empty)
if (( status != 28 || after <= before )); then
    printf 'Expected a timeout and an L3B empty-ring drop, got curl=%d, ring_empty=%d -> %d.\n' "$status" "$before" "$after" >&2
    exit 1
fi
printf 'Disabled the last enabled real. L3B dropped the new connection.\n'

for index in {0..4}; do
    change_state "$index" --enabled
done
change_state 4
show_service | jq -e '[.real_servers[].enabled] == [true, true, true, true, false]' >/dev/null
before=$(counters real/{0..4})
response=$(checked_request 'with real-5 disabled')
if ! matches_real "$response" 4; then
    printf 'New connection with real-5 disabled returned %q\n' "$response" >&2
    exit 1
fi
real=${response#real-}
real=${real%% *}
after=$(counters real/{0..4})
jq -en --argjson before "$before" --argjson after "$after" --arg name "real/$((real - 1))" '
    ([$before[$name], $after[$name], $before["real/4"], $after["real/4"]] | all(.[]; type == "number"))
    and ($after[$name] > $before[$name] and $after["real/4"] == $before["real/4"])
    or error("expected the answering real counter to advance, not the disabled real counter")
' >/dev/null
printf 'With real-5 disabled, new connection -> %s (counters verified)\n' "$response"
change_state 4 --enabled
response=$(checked_request 'after re-enabling real-5')
if ! matches_real "$response" 5; then
    printf 'Unexpected response with all reals enabled: %q\n' "$response" >&2
    exit 1
fi
printf 'New connection with all reals enabled -> %s\n' "$response"

show_service |
    jq -e '
        (.hash_mask == 4294967295 and .index_mask == 4294967295
         and (.real_servers | length == 5 and all(.[]; .enabled)))
        or error("expected five enabled reals and both scheduling masks set")
    ' >/dev/null
"$cli/yanet-cli-l3b" list-sessions --name "$service" --format json |
    jq -e '([.sessions[].real_address] | unique | length == 5) or error("expected sessions for five reals")' >/dev/null
counters real/{0..4} |
    jq -e '(length == 5 and all(.[]; . > 0)) or error("expected packets counted for five reals")' >/dev/null
printf 'All five reals enabled. Sessions and counters observed for all five.\n'
