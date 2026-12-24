package functional

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

const operatorBinary = "/run/yanet-l3b-operator"

func startInventoryOperator(t *testing.T, machine *framework.TestFramework, dir string, owner uint64) {
	t.Helper()
	config := fmt.Sprintf(`gateway:
  name: guest
  endpoint: 127.0.0.1:8443
  tls:
    ca_file: /mnt/config/ca.pem
    key_pairs:
      - type: file
        config:
          cert_file: /mnt/config/client.pem
          key_file: /mnt/config/client.key
owner: %[1]d
services: %[2]s/services.yaml
socket: %[2]s/route.sock
manage_parents: true
manage_inventory: true
managed: {"198.51.100.10": l3b_0, "2001:db8:1::10": l3b_0}
quorum: {threshold: 1, hysteresis: 0}
interval: 250ms
timeout: 7s
lease: 10s
grow_percent: 100
`, owner, dir)
	file := fmt.Sprintf("m09-operator-%d.yaml", owner)
	require.NoError(t, machine.CreateConfigFile(file, config))
	// Each connection must carry a command, so probe the socket path only.
	require.Eventually(t, func() bool {
		_, err := machine.ExecuteCommandWithTimeout("test -S "+dir+"/route.sock", time.Second)
		return err == nil
	}, 10*time.Second, 100*time.Millisecond)
	require.NoError(t, machine.StartGuestService("m09-operator", operatorBinary, "--config", "/mnt/config/"+file))
}

func publishInventory(t *testing.T, machine *framework.TestFramework, dir string, version int, include bool) {
	t.Helper()
	scheduler, entries, parents := "hash", "", "{name: l3b-svc, policy_ref: {source: guest, key: allow}}"
	if version > 1 || include {
		entries = "{vip: '2001:db8:1::10', module: l3b_0, virtual_services: [tcp6]}"
		if include {
			entries += fmt.Sprintf(", {vip: %s, module: %s, virtual_services: [%s]}", l3bVirtualIP, l3bModuleName, l3bServiceName)
		}
	}
	if version > 1 {
		scheduler = "wlc"
		if version < 5 {
			parents += ", {name: owned-parent, policy_ref: {source: guest, key: allow}}, {name: external-parent, policy_ref: {source: guest, key: allow}}"
		}
	}
	snapshot := fmt.Sprintf(`version: %d
parents: [%s]
binding_order: {l3b_0: [l3b-svc, tcp6]}
services: [%s]
modules: {l3b_0: {}}
virtual_services:
  l3b-svc:
    parent: l3b-svc
    vip: 198.51.100.10
    protocol: udp
    port: 53
    scheduler: %s
    source_base_ipv4: 10.0.0.100
    initial_session_slots: 64
    max_session_slots: 1024
    session_timeouts: {udp: 300000, other: 240000}
    reals:
      - {address: 192.0.2.1, weight: 1, enabled: true, quorum_source: {assignment: local, revision: v2, checker: probe}}
  tcp6:
    parent: l3b-svc
    vip: '2001:db8:1::10'
    protocol: tcp
    port: 443
    scheduler: hash
    encapsulation: gre
    source_base_ipv4: 10.0.0.100
    source_override_ipv4: 10.0.0.101
    initial_session_slots: 64
    max_session_slots: 1024
    session_timeouts: {tcp_syn: 300000}
    reals:
      - {address: 192.0.2.1, weight: 1, enabled: true, quorum_weight: 1}
`, version, parents, entries, scheduler)
	name := fmt.Sprintf("m09-services-%d.yaml", version)
	require.NoError(t, machine.CreateConfigFile(name, snapshot))
	command := fmt.Sprintf("/run/yanet-l3b-adapter -source /mnt/config/%s -output %s/services.yaml -previous %d -version %d -sha256 %x", name, dir, version-1, version, sha256.Sum256([]byte(snapshot)))
	out, err := machine.ExecuteCommandWithTimeout(command, 10*time.Second)
	require.NoError(t, err, "%s", out)
}

// Let the first owner create the objects before attaching the packet fixture.
func bootstrapInventory(t *testing.T, machine *framework.TestFramework, attach func()) string {
	t.Helper()
	_, err := machine.ExecuteCommand("install -m 700 /mnt/build/operators/l3b/yanet-l3b-operator " + operatorBinary)
	require.NoError(t, err)
	_, err = machine.ExecuteCommand("install -m 700 /mnt/build/operators/l3b/yanet-l3b-adapter /run/yanet-l3b-adapter")
	require.NoError(t, err)
	output, err := machine.ExecuteCommand("mktemp -d /run/m09.XXXXXXXX")
	require.NoError(t, err)
	dir := strings.TrimSpace(output)
	require.Regexp(t, `^/run/m09\.[A-Za-z0-9]{8}$`, dir)
	publishInventory(t, machine, dir, 1, true)
	require.NoError(t, machine.CreateConfigFile("rules.json", `{"complete":true,"policies":[{"policyRef":{"source":"guest","key":"allow"},"revision":"1","rules":[{"kind":"RULE_KIND_L2","actions":[{"kind":"ACTION_KIND_PASS"}]}]}]}`))
	require.NoError(t, machine.CreateConfigFile("acl.yaml", fmt.Sprintf(`gateway:
  name: guest
  endpoint: 127.0.0.1:8443
  tls:
    ca_file: /mnt/config/ca.pem
    key_pairs:
      - type: file
        config:
          cert_file: /mnt/config/acl.pem
          key_file: /mnt/config/acl.key
services: %s/services.yaml
rules: /mnt/config/rules.json
interval: 250ms
timeout: 3s
`, dir)))
	require.NoError(t, machine.StartGuestService("m09-acl", "/mnt/build/operators/acl/yanet-acl-operator", "--config", "/mnt/config/acl.yaml"))
	require.NoError(t, machine.StartGuestService("m09-bootstrap", "/usr/bin/env", "L3B_RECEIVER_DIR="+dir, "/run/traffic", "-test.run=^TestRouteReceiver$", "-test.v", "-test.timeout=2m"))
	defer func() { require.NoError(t, machine.StopGuestService("m09-bootstrap")) }()
	startInventoryOperator(t, machine, dir, 1)
	defer func() { require.NoError(t, machine.StopGuestService("m09-operator")) }()
	defer func() {
		if t.Failed() {
			t.Log(machine.GuestServiceFailure("bootstrap", fmt.Errorf("inventory"), "m09-operator", "m09-bootstrap"))
		}
	}()
	trafficStep(t, machine, "bootstrap")
	attach()
	checkInventoryOwners(t, machine, dir, "m09-bootstrap", []uint64{1})
	return dir
}

func coldAdmission(t *testing.T, machine *framework.TestFramework, dir string) {
	t.Helper()
	require.Eventually(t, func() bool {
		log, err := machine.ExecuteCommand("cat " + dir + "/commands.jsonl")
		return err == nil && strings.Count(log, "withdraw") == 2 && !strings.Contains(log, "announce")
	}, 10*time.Second, 100*time.Millisecond)
	trafficStep(t, machine, "cold-tcp6")
	trafficStep(t, machine, "cold-udp")
}

func checkL3BOperatorProcess(t *testing.T, machine *framework.TestFramework, dir string) {
	t.Helper()
	_, err := machine.ExecuteCommand("mv " + dir + "/commands.jsonl " + dir + "/bootstrap.jsonl")
	require.NoError(t, err)
	defer func() {
		if t.Failed() {
			output, err := machine.ExecuteCommandWithTimeout("tail -n 100 "+dir+"/commands.jsonl", 3*time.Second)
			t.Logf("guest route journal (%v):\n%s", err, output)
			output, err = machine.ExecuteCommandWithTimeout("tail -c +33 "+dir+"/services.yaml.state", 3*time.Second)
			t.Logf("operator checkpoint (%v):\n%s", err, output)
			return
		}
		require.NoError(t, machine.StopGuestService("m09-acl"))
		const files = "services.yaml.acl services.yaml.acl.lock commands.jsonl bootstrap.jsonl services.yaml services.yaml.lock services.yaml.owner services.yaml.state /run/l3b-quorum-ids"
		if _, err := machine.ExecuteCommand("cd " + dir + " && rm -f -- " + files + " && rmdir -- " + dir); err != nil {
			t.Errorf("clean up route receiver: %v", err)
		}
	}()
	trafficStep(t, machine, "parents-before")
	publishInventory(t, machine, dir, 2, true)
	const receiver = "m09-receiver"
	const operator = "m09-operator"
	require.NoError(t, machine.StartGuestService(receiver, "/usr/bin/env", "L3B_RECEIVER_DIR="+dir,
		"/run/traffic", "-test.run=^TestRouteReceiver$", "-test.v", "-test.timeout=6m"))
	defer func() {
		if err := machine.StopGuestService(receiver); err != nil {
			t.Errorf("stop receiver: %v", err)
		}
	}()
	checkInventoryOwners(t, machine, dir, receiver, []uint64{2, 3})
}

func checkInventoryOwners(t *testing.T, machine *framework.TestFramework, dir, receiver string, owners []uint64) {
	t.Helper()
	const operator = "m09-operator"
	type WithdrawalID struct {
		VIP    string
		Owner  uint64
		Serial uint64
	}
	type RouteCommand struct {
		WithdrawalID
		Action string
		Ready  uint64
		Until  time.Duration
	}

	journal := func() ([]RouteCommand, error) {
		text, err := machine.ExecuteCommandWithTimeout("cat "+dir+"/commands.jsonl", 2*time.Second)
		if err != nil {
			return nil, err
		}
		var commands []RouteCommand
		for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
			if line == "" {
				continue
			}
			var cmd RouteCommand
			if err := json.Unmarshal([]byte(line), &cmd); err != nil {
				return nil, err
			}
			commands = append(commands, cmd)
		}
		return commands, nil
	}
	waitFor := func(id WithdrawalID, action string, timeout time.Duration) {
		t.Helper()
		require.Eventually(t, func() bool {
			all, err := journal()
			if err != nil || len(all) == 0 {
				return false
			}
			for _, cmd := range slices.Backward(all) {
				if cmd.VIP == id.VIP {
					return cmd.WithdrawalID == id && cmd.Action == action
				}
			}
			return false
		}, timeout, 100*time.Millisecond, "waiting for %s %+v", action, id)
	}
	var before []RouteCommand
	for _, owner := range owners {
		id := WithdrawalID{VIP: l3bVirtualIP + "/32", Owner: owner, Serial: 1}
		other := WithdrawalID{VIP: "2001:db8:1::10/128", Owner: owner, Serial: 1}
		if owner == 3 {
			publishInventory(t, machine, dir, 5, true)
		}
		func() {
			t.Helper()
			if owner == 1 {
				coldAdmission(t, machine, dir)
			} else {
				startInventoryOperator(t, machine, dir, owner)
				defer func() { require.NoError(t, machine.StopGuestService(operator)) }()
			}
			defer func() {
				if t.Failed() {
					t.Log(machine.GuestServiceFailure("route sequence", fmt.Errorf("owner %d", owner), operator, receiver))
				}
			}()
			waitFor(id, "renew", 20*time.Second)
			waitFor(other, "renew", 20*time.Second)
			if owner == 1 {
				trafficStep(t, machine, "cold-bound")
			} else if owner == 2 {
				trafficStep(t, machine, "parents-created")
				publishInventory(t, machine, dir, 3, false)
				second := id
				second.Serial++
				waitFor(second, "withdraw", 5*time.Second)
				trafficStep(t, machine, "operator-blocked")
				publishInventory(t, machine, dir, 4, true)
				waitFor(second, "renew", 20*time.Second)
				trafficStep(t, machine, "weight-zero")
				third := second
				third.Serial++
				waitFor(third, "withdraw", 5*time.Second)
				trafficStep(t, machine, "weight-up")
				waitFor(third, "renew", 20*time.Second)
			} else {
				trafficStep(t, machine, "parents-removed")
			}
			// With RemainAfterExit=yes an exited process can still be active.
			state, err := machine.ExecuteCommandWithTimeout("systemctl show -p SubState --value yanet-test-"+operator+".service", 2*time.Second)
			require.NoError(t, err)
			require.Equal(t, "running", strings.TrimSpace(state), "owner %d stopped before shutdown", owner)
			signal, result, code := "TERM", "success", "0"
			if owner == 3 {
				signal, result, code = "INT", "exit-code", "1"
			}
			unit := "yanet-test-" + operator + ".service"
			_, err = machine.ExecuteCommand("systemctl kill --kill-whom=main --signal=" + signal + " " + unit)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				state, err = machine.ExecuteCommand("systemctl show -p Result -p ExecMainCode -p ExecMainStatus -p SubState " + unit)
				return err == nil && (strings.Contains(state, "SubState=exited") || strings.Contains(state, "SubState=failed"))
			}, 10*time.Second, 200*time.Millisecond)
			t.Logf("owner %d SIG%s: %s", owner, signal, state)
			output, err := machine.ExecuteCommandWithTimeout("tail -n 40 /tmp/yanet/logs/m09-operator.log", 3*time.Second)
			t.Logf("owner %d diagnostics (%v):\n%s", owner, err, output)
			fields := strings.Fields(state)
			require.Contains(t, fields, "ExecMainCode=1")
			require.Contains(t, fields, "ExecMainStatus="+code)
			require.Contains(t, fields, "Result="+result)
		}()
		// The receiver syncs the journal before replying to the shutdown withdrawal.
		all, err := journal()
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(all), len(before)+4)
		if len(before) > 0 {
			require.Equal(t, before, all[:len(before)])
		}
		if owner == 2 {
			require.ElementsMatch(t, []RouteCommand{
				{WithdrawalID: id, Action: "withdraw"},
				{WithdrawalID: id, Action: "withdraw"},
				{WithdrawalID: other, Action: "withdraw"},
			}, all[len(before):len(before)+3], "both VIPs must wait for the startup retry")
		}
		for _, current := range []WithdrawalID{id, other} {
			var log []RouteCommand
			for _, command := range all[len(before):] {
				require.Equal(t, owner, command.Owner)
				require.Contains(t, []string{id.VIP, other.VIP}, command.VIP)
				if command.VIP == current.VIP {
					log = append(log, command)
				}
			}
			cycles := 1
			if owner == 2 && current == id {
				cycles = 3
			}
			var sequence uint64
			for range cycles {
				require.GreaterOrEqual(t, len(log), 4)
				require.Equal(t, RouteCommand{WithdrawalID: current, Action: "withdraw"}, log[0])
				if cycles == 3 && current.Serial <= 2 {
					require.Equal(t, log[0], log[1], "missing or foreign ACK must retry the same withdrawal")
					log = log[1:]
				}
				log = log[1:]
				want := "announce"
				count := 0
				for len(log) > 0 && log[0].Action != "withdraw" {
					cmd := log[0]
					require.Equal(t, want, cmd.Action)
					require.Equal(t, current, cmd.WithdrawalID)
					require.Greater(t, cmd.Ready, sequence)
					require.Positive(t, cmd.Until)
					sequence = cmd.Ready
					log = log[1:]
					want = "renew"
					count++
				}
				require.GreaterOrEqual(t, count, 2, "expected announce followed by renew for %+v", current)
				current.Serial++
			}
			require.Equal(t, []RouteCommand{{WithdrawalID: current, Action: "withdraw"}}, log)
		}
		before = all
	}
}
