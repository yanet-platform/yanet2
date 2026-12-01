//go:build linux && (amd64 || arm64) && !asan

package shmalloc

import "unsafe"

// poison marks memory unaddressable in AddressSanitizer builds only.
func poison(unsafe.Pointer, uintptr) {}

// unpoison marks memory addressable in AddressSanitizer builds only.
func unpoison(unsafe.Pointer, uintptr) {}
