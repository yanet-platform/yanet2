# Replace ICMP Heartbeat with kni0 Operstate Check

## Problem
The ICMP heartbeat (`waitForDatapathReady`) is broken on Linux KVM:
- kni0 stays `state DOWN` after some snapshot restores, even after `restartDataplane()`
- Dataplane IS running (90% CPU busy-poll) but kni0 never comes UP
- Heartbeat wastes time retrying (up to 30s) only to fail anyway
- ICMP adds socket overhead per attempt (Connect, drain, SendPacket)

Diagnostic log shows:
```
kni0: <BROADCAST,MULTICAST> mtu 1500 qdisc noop state DOWN
```
No IPs, no neighbors, no routes on kni0.

## Solution
Replace `waitForDatapathReady` with direct kni0 operstate check:

1. `cat /sys/class/net/kni0/operstate` -> if `up`, proceed
2. If `down`, run `ip link set kni0 up`
3. Recheck operstate
4. If still `down`, fail immediately (no restart, no long retries)

This is:
- **Faster**: one serial command (~100ms) vs ICMP roundtrip (~1s best case)
- **More accurate**: directly checks what's failing (kni0 UP/DOWN state)
- **Honest**: fails fast if kni0 won't come up

## Changes

### 1. Replace `waitForDatapathReady` with `waitForKni0Ready`
In `framework.go`, remove ICMP heartbeat entirely and replace with:
- `cat /sys/class/net/kni0/operstate` check
- If "up" -> done
- If "down" or "unknown" -> `ip link set kni0 up` + retry with 200ms backoff
- If "MISSING" -> retry with 200ms backoff
- 5 second total timeout (not 30s)
- No dataplane restart
- No gopacket packet building
- No socket SendPacketAndCapture

### 2. Replace `runHeartbeatDiagnostic` with `runKni0Diagnostic`
Rename, simplify to check kni0 state and YANET processes only.

### 3. Remove `restartDataplane` function
Dead code - dataplane restart doesn't fix kni0 DOWN on Linux KVM.

### 4. Remove `runPostRestoreDiagnostics` function
Dead code - already unused after previous optimization.

### 5. Simplify `RestoreAndReconnect`
Remove parallel goroutine (Mount9P + heartbeat). Sequential is fine since kni0 check takes ~100ms.

### 6. Remove `formatMACHex` function
Dead code - only used in removed heartbeat packet logging.

### 7. Remove `indentLines` function
If only used by `runHeartbeatDiagnostic`, remove.

## Files Modified
- `tests/functional/framework/framework.go`:
  - Replace `waitForDatapathReady` -> `waitForKni0Ready`
  - Replace `runHeartbeatDiagnostic` -> `runKni0Diagnostic`
  - Remove `restartDataplane`
  - Remove `runPostRestoreDiagnostics`
  - Simplify `RestoreAndReconnect` (remove parallel goroutine)
  - Remove `formatMACHex`
  - Check `indentLines` usage

## Expected Results
- Per-restore overhead: ~2.5s (loadvm 1.35s + kni0 check ~100ms + 9P mount ~1s)
- Total overhead (14): ~35s (vs ~74s before)
- Pool=3 total: ~85-90s (vs 103s before, main is 80s)
- Pool=1 total: ~110-115s (vs 170s before)
- No more 30s timeouts on stuck kni0
