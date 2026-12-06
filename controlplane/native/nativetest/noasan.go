//go:build linux && (amd64 || arm64) && !asan

package nativetest

import (
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// sanitized tells that this process holds no sanitizer marks to send the
// helper.
const sanitized = false

// Unpoison does nothing without AddressSanitizer.
func Unpoison([]byte) {}

func guardSeeds(*helperproto.FrameMapping) {}

// markFreeBlocks does nothing without AddressSanitizer.
func markFreeBlocks(*layout.CpConfig, []byte) error {
	return nil
}

// unaddressableRuns finds nothing without AddressSanitizer.
func unaddressableRuns([]byte, uint64, int) []helperproto.Range {
	return nil
}

func scanRuns([]byte, uint64, []helperproto.Range) int { return 0 }
