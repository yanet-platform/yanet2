#!/usr/bin/env bash
# Live investor-style tour of the L3B five-real scenario.
set -euo pipefail

DEMO=$(dirname "$0")/demo.py
TRAFFIC=$(dirname "$0")/traffic.py
VIP4=198.51.100.10
VIP4_PORT=18080
VIP6_HASH=2001:db8:10::10
VIP6_WRR=2001:db8:10::11
ROUNDS=${ROUNDS:-10000}
TRAFFIC_CONCURRENCY=${TRAFFIC_CONCURRENCY:-16}
if [[ ! $ROUNDS =~ ^[1-9][0-9]*$ || ! $TRAFFIC_CONCURRENCY =~ ^[1-9][0-9]*$ ]]; then
    echo "ROUNDS and TRAFFIC_CONCURRENCY must be positive integers" >&2
    exit 1
fi
EQUAL=(1 1 1 1 1)
WEIGHTED=(10 5 3 1 1)
WEIGHTED_SERVICES=(l3b-demo l3b-demo-v6-wrr)
SERVICES=(l3b-demo l3b-demo-v6-hash l3b-demo-v6-wrr)
REALS=(192.0.2.11 192.0.2.12 192.0.2.13 192.0.2.14 192.0.2.15)

if [[ -t 1 && -z ${NO_COLOR:-} ]]; then
    BOLD=$'\e[1m'
    DIM=$'\e[2m'
    RESET=$'\e[0m'
    GREEN=$'\e[32m'
    RED=$'\e[31m'
    CYAN=$'\e[36m'
    YELLOW=$'\e[33m'
    MAGENTA=$'\e[35m'
    BLUE=$'\e[34m'
else
    BOLD= DIM= RESET= GREEN= RED= CYAN= YELLOW= MAGENTA= BLUE=
fi
REAL_COLORS=("$CYAN" "$GREEN" "$YELLOW" "$MAGENTA" "$BLUE")

LAST_COUNTS=()
LAST_TOTAL=0
DRAINED_SERVICE=""
DRAINED_IP=""
WEIGHTS_DIRTY=0
RECORD_NAMES=()
RECORD_COUNTS=()

apply_weights() {
    local service=$1
    shift
    local values=("$@")
    local args=()
    for i in "${!REALS[@]}"; do
        args+=("${REALS[$i]}=${values[$i]}")
    done
    python3 "$DEMO" weights "$service" "${args[@]}"
}

reset_weights() {
    local service
    for service in "${SERVICES[@]}"; do
        apply_weights "$service" "${EQUAL[@]}"
        wait_snapshot "$service" '.enabled == [true, true, true, true, true] and .weights == [1, 1, 1, 1, 1] and .selector_weights == [1, 1, 1, 1, 1]'
    done
}

cleanup() {
    if [[ -n $DRAINED_SERVICE && -n $DRAINED_IP ]]; then
        python3 "$DEMO" enable "$DRAINED_SERVICE" "$DRAINED_IP" >/dev/null ||
            echo "warning: cleanup failed to enable $DRAINED_IP on $DRAINED_SERVICE" >&2
    fi
    if (( WEIGHTS_DIRTY )); then
        local service
        for service in "${SERVICES[@]}"; do
            apply_weights "$service" "${EQUAL[@]}" >/dev/null ||
                echo "warning: cleanup failed to restore weights on $service" >&2
        done
    fi
}
trap cleanup EXIT

banner() {
    local width=68
    local line
    line=$(printf '═%.0s' $(seq 1 "$width"))
    printf '\n%s╔%s╗%s\n' "$CYAN" "$line" "$RESET"
    printf '%s║%s %-66s %s║%s\n' "$CYAN" "$RESET$BOLD" "$1" "$CYAN" "$RESET"
    printf '%s╚%s╝%s\n\n' "$CYAN" "$line" "$RESET"
}

section() {
    printf '\n%s[%s] %s%s\n' "$BOLD" "$1" "$2" "$RESET"
    printf '%s%s%s\n' "$DIM" "$(printf -- '-%.0s' $(seq 1 68))" "$RESET"
}

snapshot() {
    python3 "$DEMO" snapshot "$1"
}

counter() {
    jq -r --arg ip "$2" '.counters[$ip] // 0' <<<"$1"
}

enabled_state() {
    jq -r --argjson i "$2" '.enabled[$i] | if . then "LIVE" else "OFF" end' <<<"$1"
}

weight_at() {
    jq -r --argjson i "$2" '.weights[$i]' <<<"$1"
}

selector_weight_at() {
    jq -r --argjson i "$2" '.selector_weights[$i]' <<<"$1"
}

wait_snapshot() {
    local service=$1 predicate=$2 snap attempt
    for attempt in $(seq 1 50); do
        snap=$(snapshot "$service")
        if jq -e "$predicate" >/dev/null <<<"$snap"; then
            sleep 0.4
            return 0
        fi
        sleep 0.2
    done
    printf 'timed out waiting for %s on %s\n' "$predicate" "$service" >&2
    return 1
}

ensure_all_live() {
    local service=$1 snap i
    snap=$(snapshot "$service")
    for i in "${!REALS[@]}"; do
        if [[ $(enabled_state "$snap" "$i") == OFF ]]; then
            python3 "$DEMO" enable "$service" "${REALS[$i]}"
        fi
    done
}

show_reals() {
    local service=$1 snap i ip state weight selector count
    snap=$(snapshot "$service")
    printf '  %-7s %-15s %-6s %8s %8s %10s\n' REAL ADDRESS STATE WEIGHT SELECTOR FORWARDED
    printf '  %s\n' "------------------------------------------------------------------------"
    for i in "${!REALS[@]}"; do
        ip=${REALS[$i]}
        state=$(enabled_state "$snap" "$i")
        weight=$(weight_at "$snap" "$i")
        selector=$(selector_weight_at "$snap" "$i")
        count=$(counter "$snap" "$ip")
        printf '  %s%-7s%s %-15s %-6s %8s %8s %10s\n' \
            "${REAL_COLORS[$i]}" "real-$((i + 1))" "$RESET" "$ip" \
            "$state" "$weight" "$selector" "$count"
    done
}

print_bars() {
    local heading=$1
    shift
    local -a counts=("$@")
    local total=0 max=0 count i j len bar pct10
    for count in "${counts[@]}"; do
        total=$((total + count))
        if (( count > max )); then max=$count; fi
    done
    if (( max == 0 )); then max=1; fi
    printf '\n  %s%s%s\n' "$BOLD" "$heading" "$RESET"
    for ((i = 0; i < 5; i++)); do
        count=${counts[$i]}
        len=0
        pct10=0
        if (( total > 0 )); then
            len=$((count * 30 / max))
            pct10=$((count * 1000 / total))
        fi
        if (( count > 0 && len == 0 )); then len=1; fi
        bar=""
        for ((j = 0; j < len; j++)); do bar+="█"; done
        printf '    %s%-6s%s %s%s%s%*s %6d  %3d.%d%%\n' \
            "${REAL_COLORS[$i]}" "real-$((i + 1))" "$RESET" \
            "${REAL_COLORS[$i]}" "$bar" "$RESET" "$((30 - len))" "" \
            "$count" "$((pct10 / 10))" "$((pct10 % 10))"
    done
}

run_burst() {
    local vip=$1 rounds=$2 label=$3
    local result elapsed
    printf '  %s%s%s\n' "$DIM" "$label" "$RESET"
    result=$(python3 "$TRAFFIC" "$vip" "$VIP4_PORT" "$rounds" "$TRAFFIC_CONCURRENCY" 5)
    if ! jq -se --argjson rounds "$rounds" '
        length == 1 and (.[0] | .errors == 0 and .total == $rounds and
        (.elapsed | type == "number" and . >= 0) and
        (.counts | type == "array" and length == 5 and
         all(.[]; type == "number" and . >= 0 and . == floor) and add == $rounds))
    ' >/dev/null <<<"$result"; then
        printf 'Expected %d successful connections, got %s\n' "$rounds" "$result" >&2
        return 1
    fi
    elapsed=$(jq -r '.elapsed' <<<"$result")
    mapfile -t LAST_COUNTS < <(jq -r '.counts[]' <<<"$result")
    LAST_TOTAL=$(jq -r '.total' <<<"$result")
    LC_ALL=C printf '  %s%d fresh connections in %.2fs — 0 failed%s\n' \
        "$BOLD" "$rounds" "$elapsed" "$RESET"
}

max_error() {
    local total=$1
    shift
    local -a counts=("$@")
    local sumw=0 value expected diff maxdiff=0 i
    for value in "${WEIGHTED[@]}"; do sumw=$((sumw + value)); done
    for ((i = 0; i < 5; i++)); do
        expected=$((total * WEIGHTED[i]))
        diff=$((counts[i] * sumw - expected))
        if (( diff < 0 )); then diff=$((-diff)); fi
        if (( diff > maxdiff )); then maxdiff=$diff; fi
    done
    printf '%d.%02d' "$((maxdiff / sumw))" "$((maxdiff % sumw * 100 / sumw))"
}

record() {
    RECORD_NAMES+=("$1")
    RECORD_COUNTS+=("$2 $3 $4 $5 $6")
}

banner "YANET L3B | 5 reals | 3 VIPs | $ROUNDS connections per phase"

for service in "${SERVICES[@]}"; do
    python3 "$DEMO" health "$service"
done
for service in "${SERVICES[@]}"; do
    ensure_all_live "$service"
done
WEIGHTS_DIRTY=1
reset_weights

section "1/6" "LIVE SERVICE & WEIGHTS — tune IPv4 HASH and IPv6 WRR to 10:5:3:1:1"
printf '  %sIPv4 HASH%s  198.51.100.10:18080     service l3b-demo\n' "$BOLD" "$RESET"
printf '  %sIPv6 HASH%s  [2001:db8:10::10]:18080  service l3b-demo-v6-hash\n' "$BOLD" "$RESET"
printf '  %sIPv6 WRR%s   [2001:db8:10::11]:18080  service l3b-demo-v6-wrr\n' "$BOLD" "$RESET"
printf '  Starting weights: 1 1 1 1 1 (all services)\n'
for service in "${WEIGHTED_SERVICES[@]}"; do
    apply_weights "$service" "${WEIGHTED[@]}"
    wait_snapshot "$service" '.enabled == [true, true, true, true, true] and .weights == [10, 5, 3, 1, 1] and .selector_weights == [10, 5, 3, 1, 1]'
done
printf '\n  %sIPv6 WRR after tuning (IPv4 HASH got the same weights):%s\n' "$BOLD" "$RESET"
show_reals l3b-demo-v6-wrr

section "2/6" "IPv4 HASH — weights 10:5:3:1:1 (hash scatters flows)"
run_burst "$VIP4" "$ROUNDS" "New connections through 198.51.100.10:18080:"
HASH_COUNTS=("${LAST_COUNTS[@]}")
HASH_TOTAL=$LAST_TOTAL
print_bars "IPv4 HASH · weights 10:5:3:1:1" "${HASH_COUNTS[@]}"
printf '  %sExpected share 50%% / 25%% / 15%% / 5%% / 5%% — per-flow hash adds noise.%s\n' "$DIM" "$RESET"
record "IPv4 HASH, 10:5:3:1:1" "${HASH_COUNTS[@]}"

section "3/6" "IPv6 WRR — same weights 10:5:3:1:1 (round-robin ring)"
run_burst "$VIP6_WRR" "$ROUNDS" "New connections through [2001:db8:10::11]:18080:"
WRR_COUNTS=("${LAST_COUNTS[@]}")
WRR_TOTAL=$LAST_TOTAL
print_bars "IPv6 WRR · weights 10:5:3:1:1" "${WRR_COUNTS[@]}"
record "IPv6 WRR, 10:5:3:1:1" "${WRR_COUNTS[@]}"
printf '\n  %-12s %8s %8s %8s %8s %8s %8s\n' \
    SCHEDULER real-1 real-2 real-3 real-4 real-5 "MAX ERR"
printf '  %s\n' "------------------------------------------------------------------------"
printf '  %-12s %8s %8s %8s %8s %8s %8s\n' \
    "IPv4 HASH" "${HASH_COUNTS[0]}" "${HASH_COUNTS[1]}" "${HASH_COUNTS[2]}" \
    "${HASH_COUNTS[3]}" "${HASH_COUNTS[4]}" "$(max_error "$HASH_TOTAL" "${HASH_COUNTS[@]}")"
printf '  %-12s %8s %8s %8s %8s %8s %8s\n' \
    "IPv6 WRR" "${WRR_COUNTS[0]}" "${WRR_COUNTS[1]}" "${WRR_COUNTS[2]}" \
    "${WRR_COUNTS[3]}" "${WRR_COUNTS[4]}" "$(max_error "$WRR_TOTAL" "${WRR_COUNTS[@]}")"
printf '  %sMAX ERR = largest count difference from the weight-implied expectation.%s\n' "$DIM" "$RESET"

section "4/6" "DISABLE — take real-1 (weight 10) out of rotation"
DRAINED_SERVICE=l3b-demo-v6-wrr
DRAINED_IP=192.0.2.11
python3 "$DEMO" disable "$DRAINED_SERVICE" "$DRAINED_IP"
wait_snapshot "$DRAINED_SERVICE" '.enabled == [false, true, true, true, true] and .weights == [10, 5, 3, 1, 1] and .selector_weights == [0, 5, 3, 1, 1]'
printf '  %sreal-1 (192.0.2.11) is OFF — configured weight stays 10, ring weight becomes 0%s\n' \
    "$RED" "$RESET"
show_reals "$DRAINED_SERVICE"
snap_before_drain=$(snapshot "$DRAINED_SERVICE")
run_burst "$VIP6_WRR" "$ROUNDS" "New connections through [2001:db8:10::11]:18080 while real-1 is disabled:"
DRAIN_COUNTS=("${LAST_COUNTS[@]}")
if (( DRAIN_COUNTS[0] != 0 )); then
    echo "real-1 answered ${DRAIN_COUNTS[0]} connections while disabled" >&2
    exit 1
fi
DRAIN_TOTAL=$LAST_TOTAL
print_bars "IPv6 WRR · real-1 OFF (remaining weights 5:3:1:1)" "${DRAIN_COUNTS[@]}"
snap_after_drain=$(snapshot "$DRAINED_SERVICE")
deltas=()
for i in "${!REALS[@]}"; do
    ip=${REALS[$i]}
    deltas+=("real-$((i + 1))=$(( $(counter "$snap_after_drain" "$ip") - $(counter "$snap_before_drain" "$ip") ))")
done
printf '  %sForwarded packet delta during drain:%s real-1=%s real-2=%s real-3=%s real-4=%s real-5=%s\n' \
    "$BOLD" "$RESET" "${deltas[0]#*=}" "${deltas[1]#*=}" "${deltas[2]#*=}" "${deltas[3]#*=}" "${deltas[4]#*=}"
DRAIN_REAL1_DELTA=${deltas[0]#*=}
record "IPv6 WRR, real-1 OFF" "${DRAIN_COUNTS[@]}"

section "5/6" "ENABLE — real-1 returns, then restore equal weights"
python3 "$DEMO" enable "$DRAINED_SERVICE" "$DRAINED_IP"
wait_snapshot "$DRAINED_SERVICE" '.enabled == [true, true, true, true, true] and .weights == [10, 5, 3, 1, 1] and .selector_weights == [10, 5, 3, 1, 1]'
DRAINED_SERVICE=""
DRAINED_IP=""
printf '  %sreal-1 (192.0.2.11) is LIVE again with weight 10%s\n' "$GREEN" "$RESET"
run_burst "$VIP6_WRR" "$ROUNDS" "New connections through [2001:db8:10::11]:18080 after re-enabling real-1:"
RECOVERY_COUNTS=("${LAST_COUNTS[@]}")
RECOVERY_TOTAL=$LAST_TOTAL
if (( RECOVERY_TOTAL >= 20 && RECOVERY_COUNTS[0] == 0 )); then
    echo "real-1 did not answer after re-enable" >&2
    exit 1
fi
print_bars "IPv6 WRR · real-1 back ON (weights 10:5:3:1:1)" "${RECOVERY_COUNTS[@]}"
record "IPv6 WRR, real-1 back ON" "${RECOVERY_COUNTS[@]}"
reset_weights
WEIGHTS_DIRTY=0
printf '  %sWeights restored to 1:1:1:1:1 — all five reals LIVE%s\n' "$GREEN" "$RESET"

section "6/6" "RESULT FOR THE ROOM"
printf '  %-32s %7s %8s %8s %8s %8s %8s\n' \
    PHASE total real-1 real-2 real-3 real-4 real-5
printf '  %s\n' "-------------------------------------------------------------------------------"
for idx in "${!RECORD_NAMES[@]}"; do
    read -r -a counts <<<"${RECORD_COUNTS[$idx]}"
    total=0
    for value in "${counts[@]}"; do total=$((total + value)); done
    printf '  %-32s %7d %8d %8d %8d %8d %8d\n' \
        "${RECORD_NAMES[$idx]}" "$total" \
        "${counts[0]}" "${counts[1]}" "${counts[2]}" "${counts[3]}" "${counts[4]}"
done

total=$((HASH_TOTAL + WRR_TOTAL + DRAIN_TOTAL + RECOVERY_TOTAL))
printf '\n  %sSummary:%s\n' "$BOLD" "$RESET"
printf '    • %d fresh connections served through the VIPs, 0 failed\n' "$total"
printf '    • weights 10:5:3:1:1 on IPv6 WRR: observed %d / %d / %d / %d / %d (expected 50%% / 25%% / 15%% / 5%% / 5%%)\n' \
    "${WRR_COUNTS[0]}" "${WRR_COUNTS[1]}" "${WRR_COUNTS[2]}" \
    "${WRR_COUNTS[3]}" "${WRR_COUNTS[4]}"
printf '    • same weights: IPv4 HASH max deviation %s vs IPv6 WRR max deviation %s from expected shares\n' \
    "$(max_error "$HASH_TOTAL" "${HASH_COUNTS[@]}")" "$(max_error "$WRR_TOTAL" "${WRR_COUNTS[@]}")"
printf '    • disable real-1: %d/%d connections hit it, forwarded packet delta = %d; service kept serving\n' \
    "${DRAIN_COUNTS[0]}" "$DRAIN_TOTAL" "$DRAIN_REAL1_DELTA"
printf '    • re-enable real-1: observed %d/%d connections; weights reset to 1:1:1:1:1\n' \
    "${RECOVERY_COUNTS[0]}" "$RECOVERY_TOTAL"
printf '\n  %sAll five reals are LIVE, weights are equal, and the service stayed up through the drain.%s\n\n' \
    "$GREEN$BOLD" "$RESET"
