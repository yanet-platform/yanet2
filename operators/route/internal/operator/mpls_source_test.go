package operator_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// mplsRIBs is a fixed set of MPLS RIBs by config name, read as the MPLS
// RIB store lists them.
type mplsRIBs map[string]*rib.MPLSRIB

// Snapshot returns a copy of the set, as the store does.
func (m mplsRIBs) Snapshot() map[string]*rib.MPLSRIB {
	return maps.Clone(map[string]*rib.MPLSRIB(m))
}

// Test_MPLSSource_BuildAndChanged verifies that the built MPLS state leaves
// out an MPLS RIB that never held a route, carries the best routes of one
// that did, and that a route written after the build is a change.
func Test_MPLSSource_BuildAndChanged(t *testing.T) {
	ribRef := rib.NewMPLSRIB()
	source := op.NewMPLSSource(mplsRIBs{"route0": ribRef})
	session := ribRef.NewSession()

	snapshot := source.Build()
	require.NotContains(t, snapshot.Tables, "route0")
	require.False(t, source.Changed())

	require.True(t, ribRef.Update(session, testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)))
	require.True(t, source.Changed())

	snapshot = source.Build()
	require.Len(t, snapshot.Tables["route0"], 1)
	require.False(t, source.Changed())
}

// Test_MPLSSource_ReusesBestUntilChange verifies that a build reuses the
// best routes of the previous one while the MPLS RIB stays as it was, and
// selects them again once it changes.
func Test_MPLSSource_ReusesBestUntilChange(t *testing.T) {
	ribRef := rib.NewMPLSRIB()
	source := op.NewMPLSSource(mplsRIBs{"route0": ribRef})
	session := ribRef.NewSession()

	route := testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)
	require.True(t, ribRef.Update(session, route))
	first := source.Build().Tables["route0"]
	require.Len(t, first, 1)

	second := source.Build().Tables["route0"]
	require.Same(t, &first[0], &second[0], "an unchanged MPLS RIB must not select its routes again")

	route.MplsLabelStack = []uint32{200}
	require.True(t, ribRef.Update(session, route))
	third := source.Build().Tables["route0"]
	require.Len(t, third, 1)
	require.Equal(t, []uint32{200}, third[0].MplsLabelStack)
	require.NotSame(t, &first[0], &third[0])
}

// Test_MPLSSource_EmptiedRIBStaysAsEmptyTable verifies that an MPLS RIB that
// lost its last route stays in the built state as an empty table, so the
// withdrawn tunnels leave the dataplane.
func Test_MPLSSource_EmptiedRIBStaysAsEmptyTable(t *testing.T) {
	ribRef := rib.NewMPLSRIB()
	source := op.NewMPLSSource(mplsRIBs{"route0": ribRef})
	session := ribRef.NewSession()

	route := testMPLSRoute("10.0.0.0/24", "198.51.100.1", 100, 0)
	require.True(t, ribRef.Update(session, route))
	require.Len(t, source.Build().Tables["route0"], 1)

	route.ToRemove = true
	require.True(t, ribRef.Update(session, route))
	snapshot := source.Build()
	require.Contains(t, snapshot.Tables, "route0")
	require.Empty(t, snapshot.Tables["route0"])
}
