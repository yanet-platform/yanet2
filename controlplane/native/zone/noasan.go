//go:build linux && (amd64 || arm64) && !asan

package zone

func unpoisonMapping([]byte) {}
