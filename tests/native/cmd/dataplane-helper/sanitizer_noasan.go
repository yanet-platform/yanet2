//go:build cgo && linux && (amd64 || arm64) && !asan

package main

import "github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"

// poison does nothing without AddressSanitizer.
func poison([]byte, uint64, []helperproto.Range) {}

// prepareExit does nothing without a sanitizer leak check.
func prepareExit() {}
