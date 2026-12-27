package operator_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	op "github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// newTestMPLSActuator returns an MPLS actuator with the test sources,
// connected to the fake gateway at endpoint and closed when the test ends.
func newTestMPLSActuator(t *testing.T, endpoint string, options ...op.MPLSActuatorOption) *op.MPLSActuator {
	t.Helper()

	actuator, err := op.NewMPLSActuator(
		operator.GatewayConfig{Name: "gw0", Endpoint: xcfg.MustNonEmptyString(endpoint)},
		testMPLSSources,
		options...,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, actuator.Close()) })
	return actuator
}

// Test_MPLSActuator_Apply_PushesEveryTableWhole verifies that every table of
// the desired state replaces its route-mpls config whole, in name order.
func Test_MPLSActuator_Apply_PushesEveryTableWhole(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	actuator := newTestMPLSActuator(t, endpoint)

	snapshot := op.MPLSSnapshot{Tables: map[string][]*rib.Route{
		"mpls1": {testMPLSRoute("10.1.0.0/24", "198.51.100.1", 100, 0)},
		"mpls0": {
			testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0),
			testMPLSRoute("10.0.0.0/24", "198.51.100.2", 200, 0),
		},
	}}
	require.NoError(t, actuator.Apply(requestContext(t), snapshot))

	tables := gateway.receivedMPLSTables()
	require.Len(t, tables, 2)
	require.Equal(t, "mpls0", string(tables[0].Name()))
	require.Equal(t, 2, tables[0].RulesLength())
	require.Equal(t, "mpls1", string(tables[1].Name()))
	require.Equal(t, 1, tables[1].RulesLength())

	writes, _ := gateway.receivedWrites()
	require.Empty(t, writes, "the MPLS actuator must not touch the FIB")
}

// Test_MPLSActuator_Apply_EmptyTableRefused verifies that an empty table
// fails the apply and no table is published.
func Test_MPLSActuator_Apply_EmptyTableRefused(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	actuator := newTestMPLSActuator(t, endpoint)

	snapshot := op.MPLSSnapshot{Tables: map[string][]*rib.Route{
		"mpls0": {testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)},
		"mpls1": nil,
	}}
	err := actuator.Apply(requestContext(t), snapshot)
	require.ErrorContains(t, err, `MPLS table "mpls1" has no routes`)
	require.Empty(t, gateway.receivedMPLSTables(), "no table may be published beside an empty one")
}

// Test_MPLSActuator_Apply_InvalidPrefixes verifies that a table left empty
// after skipping invalid routes blocks all writes. A later valid route
// still builds a complete replacement for that table.
func Test_MPLSActuator_Apply_InvalidPrefixes(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	actuator := newTestMPLSActuator(t, endpoint)

	snapshot := op.MPLSSnapshot{Tables: map[string][]*rib.Route{
		"mpls0": {testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)},
		"mpls1": {{}},
	}}
	err := actuator.Apply(requestContext(t), snapshot)
	require.ErrorContains(t, err, `MPLS table "mpls1" has no valid rules`)
	require.Empty(t, gateway.receivedMPLSTables())

	snapshot.Tables["mpls1"] = append(snapshot.Tables["mpls1"], testMPLSRoute("10.1.0.0/24", "198.51.100.2", 200, 0))
	require.NoError(t, actuator.Apply(requestContext(t), snapshot))
	tables := gateway.receivedMPLSTables()
	require.Len(t, tables, 2)
	require.Equal(t, "mpls1", string(tables[1].Name()))
	require.Equal(t, 1, tables[1].RulesLength())
}

// Test_MPLSActuator_Apply_NoTablesPublishesNothing verifies that a snapshot
// without tables succeeds without publishing.
func Test_MPLSActuator_Apply_NoTablesPublishesNothing(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	actuator := newTestMPLSActuator(t, endpoint)

	require.NoError(t, actuator.Apply(requestContext(t), op.MPLSSnapshot{}))
	require.Empty(t, gateway.receivedMPLSTables())
}

// Test_MPLSActuator_Apply_FailureTriesEveryTable verifies that a rejected
// table fails the apply while the other tables are still attempted.
func Test_MPLSActuator_Apply_FailureTriesEveryTable(t *testing.T) {
	gateway, endpoint := startFakeGateway(t)
	gateway.failMPLSWrites(status.Error(codes.Unavailable, "route-mpls rejected"))
	actuator := newTestMPLSActuator(t, endpoint)

	snapshot := op.MPLSSnapshot{Tables: map[string][]*rib.Route{
		"mpls0": {testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)},
		"mpls1": {testMPLSRoute("10.1.0.0/24", "198.51.100.1", 100, 0)},
	}}
	err := actuator.Apply(requestContext(t), snapshot)
	require.ErrorContains(t, err, "route-mpls rejected")
	require.Len(t, gateway.receivedMPLSTables(), 2)
}

// Test_MPLSActuator_Apply_SilentRouteMPLSTimesOut verifies that an
// unanswered push fails at the default or configured deadline.
func Test_MPLSActuator_Apply_SilentRouteMPLSTimesOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []op.MPLSActuatorOption
		want    time.Duration
	}{
		{
			name: "default timeout",
			want: 10 * time.Second,
		},
		{
			name:    "configured timeout",
			options: []op.MPLSActuatorOption{op.WithMPLSActuatorPushTimeout(45 * time.Second)},
			want:    45 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				network := memnet.NewNetwork()
				gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
				hold := gateway.holdMPLSWrites()
				t.Cleanup(func() { close(hold) })
				options := append(
					[]op.MPLSActuatorOption{op.WithMPLSActuatorDialOptions(grpc.WithContextDialer(network.Dial))},
					tc.options...,
				)
				actuator := newTestMPLSActuator(t, gatewayConfig.Endpoint.Unwrap(), options...)

				snapshot := op.MPLSSnapshot{Tables: map[string][]*rib.Route{
					"mpls0": {testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)},
				}}
				start := time.Now()
				err := actuator.Apply(t.Context(), snapshot)
				require.Equal(t, codes.DeadlineExceeded, status.Code(err))
				require.Equal(t, tc.want, time.Since(start))
			})
		})
	}
}

// Test_MPLSActuator_New_RequiresSources verifies that an MPLS actuator
// without tunnel sources is refused.
func Test_MPLSActuator_New_RequiresSources(t *testing.T) {
	_, endpoint := startFakeGateway(t)
	actuator, err := op.NewMPLSActuator(
		operator.GatewayConfig{Name: "gw0", Endpoint: xcfg.MustNonEmptyString(endpoint)},
		op.MPLSConfig{},
	)
	require.ErrorContains(t, err, "tunnel sources are required")
	require.Nil(t, actuator)
}
