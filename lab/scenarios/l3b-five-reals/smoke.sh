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
    local kind=$1
    shift
    "$cli/yanet-cli-counters" --kind "$kind" --format json "$@" |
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
before=$(counters object ring_empty | jq -er .ring_empty)
status=0
request --connect-timeout 1 2>/dev/null || status=$?
after=$(counters object ring_empty | jq -er .ring_empty)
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
before=$(counters object real/{0..4})
response=$(checked_request 'with real-5 disabled')
if ! matches_real "$response" 4; then
    printf 'New connection with real-5 disabled returned %q\n' "$response" >&2
    exit 1
fi
real=${response#real-}
real=${real%% *}
after=$(counters object real/{0..4})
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
counters object real/{0..4} |
    jq -e '(length == 5 and all(.[]; . > 0)) or error("expected packets counted for five reals")' >/dev/null
printf 'All five reals enabled. Sessions and counters observed for all five.\n'

request6() {
    curl --noproxy '*' -gfsS --max-time 5 "http://[$1]:18080/"
}

check_ipv6() {
    local service=$1 vip=$2 listener="[$3]" slot=$4 min_reals=$5
    local index expected response real before after link_before link_after
    local -A answers=()

    show_service | jq -e '[.real_servers[].enabled] == [false, false, false, false, false]' >/dev/null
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
    show_service | jq -e '
        (.hash_mask == 0 and .index_mask == 15 and [.real_servers[].enabled] == [true, true, true, true, true])
        or error("expected five enabled reals and a zero hash mask with counter bits available")
    ' >/dev/null

    before=$(counters object incoming real/{0..4})
    link_before=$(counters module_object_link packets | jq -er .packets)
    # Each curl opens a new connection. Count responders, not their order.
    for index in {1..20}; do
        response=$(request6 "$vip")
        if [[ ! "$response" =~ ^real-([1-5])\  ]] ||
            [[ "$response" != "real-${BASH_REMATCH[1]} ($listener:$((18080 + BASH_REMATCH[1])))" ]]; then
            printf '%s returned an unexpected response: %q\n' "$service" "$response" >&2
            return 1
        fi
        real=real/$((BASH_REMATCH[1] - 1))
        if [[ "$service" == l3b-demo-v6-hash && "$real" != real/0 ]]; then
            printf '%s returned %q instead of selecting the first real.\n' "$service" "$response" >&2
            return 1
        fi
        answers[$real]=1
        printf '%s -> %s\n' "$service" "$response"
    done
    if (( ${#answers[@]} < min_reals )); then
        printf '%s selected %d reals, expected at least %d.\n' "$service" "${#answers[@]}" "$min_reals" >&2
        return 1
    fi

    after=$(counters object incoming real/{0..4})
    link_after=$(counters module_object_link packets | jq -er .packets)
    jq -en --argjson before "$before" --argjson after "$after" --args '
        all(("incoming", $ARGS.positional[]); . as $name |
            ($before[$name] | type) == "number" and ($after[$name] | type) == "number"
            and $after[$name] > $before[$name])
        or error("expected incoming and answering real packet counters to advance")
    ' "${!answers[@]}" >/dev/null
    if (( link_after <= link_before )); then
        printf '%s link packets did not advance: %d -> %d.\n' "$service" "$link_before" "$link_after" >&2
        return 1
    fi
    printf '%s: %d distinct reals, link packets %d -> %d (object counters verified)\n' \
        "$service" "${#answers[@]}" "$link_before" "$link_after"
}

check_ipv6 l3b-demo-v6-hash 2001:db8:10::10 2001:db8:20::1 0 1
check_ipv6 l3b-demo-v6-counter 2001:db8:10::11 2001:db8:20::2 1 2
