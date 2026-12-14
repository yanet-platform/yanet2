package l3boperator_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_ReadyGeneration verifies that successive changes to a neighbour
// do not starve renewal for an unchanged healthy VIP.
func Test_Process_ReadyGeneration(t *testing.T) {
	directory := t.TempDir()
	config := &op.Config{
		Owner: 7, Services: filepath.Join(directory, "services.yaml"), Socket: filepath.Join(directory, "out"),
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
	operator := op.ProcessFixture{Config: config, Client: client, Log: zap.NewNop()}.New()
	lock, err := operator.Claim()
	require.NoError(t, err)
	defer lock.Close()
	defer operator.CloseWitness()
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
		body := fmt.Appendf(nil, "version: %d\nservices: [{vip: 192.0.2.7, module: module, virtual_services: [vs]}%s]\n", version, neighbour)
		source := filepath.Join(directory, "desired")
		require.NoError(t, os.WriteFile(source, body, 0600))
		require.NoError(t, op.PublishServicesSnapshot(config.Services, source, version-1, version, sha256.Sum256(body)))
		require.NoError(t, loop.Cycle(t.Context()))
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
}
