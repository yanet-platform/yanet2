package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_ReadyGeneration verifies that successive changes to a neighbour
// do not starve renewal for an unchanged healthy VIP.
func Test_Process_ReadyGeneration(t *testing.T) {
	t.Run("growth timeout", func(t *testing.T) { checkReadyGeneration(t, false) })
	t.Run("policy mismatch", func(t *testing.T) { checkReadyGeneration(t, true) })
}

func checkReadyGeneration(t *testing.T, mismatch bool) {
	directory := t.TempDir()
	config := &op.Config{
		ManageParents: true, Owner: 7, Services: filepath.Join(directory, "services.yaml"), Socket: filepath.Join(directory, "out"),
		Managed: map[string]string{"192.0.2.7": "module", "192.0.2.8": "module"},
		Bindings: map[string]op.BindingIdentity{
			"192.0.2.7": {Module: "6d6f64756c65", Services: map[string]string{"vs": "7673"}},
			"192.0.2.8": {Module: "6d6f64756c65", Services: map[string]string{"other": "6f74686572"}},
		},
		Quorum:  op.QuorumPolicy{Weights: map[string]map[string]uint64{"7673": {"61": 1, "62": 1}}},
		Timeout: 15 * time.Second, Lease: time.Minute, GrowPercent: 100,
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	client := &expiryClient{blockedClient: &blockedClient{installed: true, targetClient: &targetClient{servingClient: &servingClient{t: t, target: servingFixture()}}}, freshFor: config.Lease}
	operator := op.NewProcess(config, client)
	release, err := operator.Claim()
	require.NoError(t, err)
	defer release()
	controller := op.NewRouteController("192.0.2.7/32")
	loop := operator.NewVIPLoop(netip.MustParseAddr("192.0.2.7"), "module", controller)
	id := op.WithdrawalID{"192.0.2.7/32", 7, 1}
	send := func(command op.RouteCommand) error { require.Equal(t, id, command.WithdrawalID); return nil }
	require.NoError(t, controller.Step(op.RouteInput{Now: 1, Owner: 7}, send))
	require.NoError(t, controller.Step(op.RouteInput{Now: 2, Owner: 7, Confirmed: &id}, send))
	for version := uint64(1); version <= 5; version++ {
		neighbour := ""
		if version%2 == 1 {
			neighbour = ", {vip: 192.0.2.8, module: module, virtual_services: [other]}"
		}
		body := fmt.Appendf(nil, "version: %d\nparents: [{name: service, policy_ref: {source: test, key: allow}}]\nservices: [{vip: 192.0.2.7, module: module, virtual_services: [vs]}%s]\n", version, neighbour)
		if neighbour != "" {
			body = append(body, "binding_order: {module: [other, vs]}\n"...)
		}
		source := filepath.Join(directory, "desired")
		require.NoError(t, os.WriteFile(source, body, 0600))
		require.NoError(t, op.PublishServicesSnapshot(config.Services, source, version-1, version, sha256.Sum256(body)))
		if version == 2 {
			lease := controller.LeaseUntil()
			require.Error(t, loop.Cycle(t.Context()))
			require.Equal(t, lease, controller.LeaseUntil())
			require.False(t, controller.WithdrawalPending())
		}
		client.grow = version == 2
		client.recordPolicy(config)
		if version == 1 && mismatch {
			lease := controller.LeaseUntil()
			client.fault = "different policy publication"
			require.ErrorIs(t, loop.Cycle(t.Context()), op.ErrIncomplete)
			require.Empty(t, client.fault)
			require.Equal(t, lease, controller.LeaseUntil())
		}
		if version == 1 {
			evidence, err := os.ReadFile(config.Services + ".acl")
			require.NoError(t, err)
			for _, fault := range []string{"missing readiness", "protective"} {
				client.fault = fault
				incomplete := strings.Replace(string(evidence), `"Protective":false,`, "", 1)
				if fault == "protective" {
					incomplete = strings.Replace(incomplete, `"v1"`, `"missing:1"`, 1)
				} else {
					incomplete = strings.Replace(incomplete, `"Ready":true,`, "", 1)
				}
				require.NoError(t, os.WriteFile(config.Services+".acl", []byte(incomplete), 0600))
				require.ErrorIs(t, loop.Cycle(t.Context()), op.ErrIncomplete)
				require.Zero(t, controller.LeaseUntil())
			}
			client.recordPolicy(config)
			client.fault = "missing policy worker"
			require.ErrorIs(t, loop.Cycle(t.Context()), op.ErrIncomplete)
			require.Empty(t, client.fault)
		}
		require.NoError(t, loop.Cycle(t.Context()))
		require.False(t, client.grow)
		require.NoError(t, listener.SetDeadline(time.Now().Add(250*time.Millisecond)))
		connection, err := listener.Accept()
		require.NoError(t, err, "snapshot %d skipped a healthy observation", version)
		var command op.RouteCommand
		require.NoError(t, json.NewDecoder(connection).Decode(&command))
		require.NoError(t, connection.Close())
		require.Equal(t, id, command.WithdrawalID)
		require.Equal(t, version, command.Ready)
		if version == 1 {
			require.Equal(t, "announce", command.Action)
		} else {
			require.Equal(t, "renew", command.Action)
		}
	}

	if mismatch {
		client.fault = "different policy publication"
	} else {
		// Exhaust the read budget after resize. Withdrawal still has its own deadline.
		config.Timeout = time.Second
		client.grow, client.stallAfterGrowth = true, true
		client.expired = make(chan error, 1)
	}
	done := make(chan error, 1)
	go func() { done <- loop.Cycle(t.Context()) }()
	require.NoError(t, listener.SetDeadline(time.Now().Add(4*time.Second)))
	connection, err := listener.Accept()
	require.NoError(t, err)
	defer connection.Close()
	var withdrawal op.RouteCommand
	require.NoError(t, json.NewDecoder(connection).Decode(&withdrawal))
	require.Equal(t, "withdraw", withdrawal.Action)
	require.NoError(t, json.NewEncoder(connection).Encode(withdrawal.WithdrawalID))
	require.NoError(t, connection.Close())
	if mismatch {
		require.ErrorIs(t, <-done, op.ErrIncomplete)
		require.Empty(t, client.fault)
		require.Zero(t, controller.LeaseUntil())
		return
	}
	require.ErrorIs(t, <-done, context.DeadlineExceeded)
	require.Len(t, client.expired, 1)
}
