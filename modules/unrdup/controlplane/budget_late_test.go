//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Test_Unrdup_BudgetLate checks the unchanged neighbour at each cutover boundary.
func Test_Unrdup_BudgetLate(t *testing.T) {
	var old []layout.UnrdupService
	var phases [5]bool
	both := func(locked, active uint32) bool {
		for idx := range old {
			if atomic.LoadUint32(&old[idx].Locked) != locked || uint32(old[idx].Active) != active {
				return false
			}
		}
		return len(old) == 2
	}
	service, _, record := publishBudgets(t, true,
		cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error { phases[0] = both(0, 1); return nil }),
		cpconfig.WithInstallCheck(func() error { phases[1] = both(0, 1); return nil }),
		cpconfig.WithInstall(func() { phases[2] = both(1, 1) }),
		cpconfig.WithPublished(func() { phases[3] = both(1, 1) }),
		cpconfig.WithInstallReservation(func() error { return nil }, func() { phases[4] = both(0, 0) }),
	)
	old = unsafe.Slice(record.Services.Get(), 2)
	request := &pb.UpdateConfigRequestT{Name: "reverse", ExpectedRevision: record.Revision[:], Config: budgetConfig(1, 2)}
	request.Config.Services[0].FanoutRate = 11
	_, err := updateConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, [5]bool{true, true, true, true, true}, phases)
}
