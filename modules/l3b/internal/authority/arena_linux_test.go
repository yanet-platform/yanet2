package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_ArenaRecordResolver_ExactSubrecord verifies that only a guarded record
// in its permanently claimed slot-0 role arena is exposed.
func Test_ArenaRecordResolver_ExactSubrecord(t *testing.T) {
	require.True(t, testutils.ArenaRecordResolves(testutils.ArenaValid))
	require.True(t, testutils.ArenaRecordResolves(testutils.ArenaBootstrap))

	mutations := []struct {
		name     string
		mutation uint32
	}{
		{"block 7 exception", testutils.ArenaBlockSeven},
		{"wrong arena role", testutils.ArenaWrongRole},
		{"wrong slot-0 claim cell", testutils.ArenaWrongCell},
		{"unclaimed arena", testutils.ArenaUnclaimed},
		{"wrong arena identity", testutils.ArenaWrongIdentity},
		{"wrong arena format", testutils.ArenaWrongFormat},
		{"wrong arena bytes", testutils.ArenaWrongBytes},
		{"incoherent arena frontiers", testutils.ArenaBadFrontiers},
		{"wrong guard offset", testutils.ArenaWrongGuard},
		{"wrong record offset", testutils.ArenaWrongRecordOffset},
		{"misaligned record", testutils.ArenaMisalignedRecord},
		{"record outside sealed append range", testutils.ArenaRecordOutOfBounds},
		{"wrong record identity", testutils.ArenaWrongRecordIdentity},
		{"wrong record format", testutils.ArenaWrongRecordFormat},
		{"wrong record bytes", testutils.ArenaWrongRecordBytes},
		{"wrong record operation", testutils.ArenaWrongRecordOperation},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, testutils.ArenaRecordResolves(tc.mutation))
		})
	}
}
