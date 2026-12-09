//go:build linux && (amd64 || arm64)

// Package nativetest gives the native control plane's tests a dataplane to
// publish to.
//
// Only tests import it. The dataplane test harness runs in a helper
// process on storage the test maps, so the client needs no cgo.
package nativetest
