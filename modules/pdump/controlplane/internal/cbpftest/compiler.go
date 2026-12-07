// Package cbpftest provides the build-tree filter compiler to pdump tests.
package cbpftest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ebitengine/purego"
	"github.com/stretchr/testify/require"
)

// Preload loads the compiler from build/ at the root of the Go module
// holding the working directory, so the compiler's lookup by soname finds
// it already loaded.
func Preload(t testing.TB) {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no module root above the working directory")
		dir = parent
	}
	path := filepath.Join(dir, "build", "controlplane", "libyanet_pdump_bpf.so.1")
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_, err = purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	require.NoError(t, err)
}
