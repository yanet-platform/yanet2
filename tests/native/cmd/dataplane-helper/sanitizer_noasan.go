//go:build cgo && linux && (amd64 || arm64) && !asan

package main

// unpoison does nothing without AddressSanitizer.
func unpoison([]byte) {}

// unpoisonList does nothing without AddressSanitizer.
func (m *helper) unpoisonList(uint64) {}

// prepareExit does nothing without a sanitizer leak check.
func prepareExit() {}
