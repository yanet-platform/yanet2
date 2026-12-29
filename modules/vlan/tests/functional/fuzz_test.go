package vlan_test

import "testing"

// FuzzVLAN checks packet ownership and mbuf balance during VLAN rewriting.
func FuzzVLAN(f *testing.F) {
	harness, _, _ := setupVLAN(f)
	for _, frame := range frames() {
		f.Add(frame)
	}
	f.Fuzz(func(t *testing.T, frame []byte) { harness.FuzzRound(t, 0, 0, frame) })
}
