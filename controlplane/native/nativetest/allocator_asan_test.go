//go:build linux && (amd64 || arm64) && asan

package nativetest_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// Test_LeaveOnly_SetAsideBlocksStayUnaddressable verifies that the free
// blocks set aside stay unaddressable to AddressSanitizer until restored,
// so a use of one is reported.
func Test_LeaveOnly_SetAsideBlocksStayUnaddressable(t *testing.T) {
	allocator := newArenaAllocator(t)
	state := freeStateOf(t, allocator)

	restore := nativetest.LeaveOnly(t, allocator)
	defer restore()

	for pool, blocks := range state.blocks {
		for _, block := range blocks {
			require.True(t, nativetest.Unaddressable(block), "a block of pool %d", pool)
		}
	}
}
