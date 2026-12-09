//go:build linux && (amd64 || arm64) && !asan

package nativetest

import "github.com/yanet-platform/yanet2/controlplane/native/layout"

// Unpoison does nothing without AddressSanitizer.
func Unpoison([]byte) {}

// markFreeBlocks does nothing without AddressSanitizer.
func markFreeBlocks(*layout.CpConfig, []byte) error {
	return nil
}
