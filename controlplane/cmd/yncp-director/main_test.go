package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_DirectorCommand_PublisherV2RefusesBeforeBootstrap verifies that an
// explicit v2 selection fails before the guest bootstrap inspects its input.
func Test_DirectorCommand_PublisherV2RefusesBeforeBootstrap(t *testing.T) {
	t.Setenv("YANET_L3B_GUEST_INSTANCE", "invalid")
	path := filepath.Join(t.TempDir(), "director.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
gateway:
  instance_id: 0
modules:
  l3b:
    instance_id: 0
    publisher_v2: {}
`), 0o600))

	err := run(Cmd{ConfigPath: path})
	require.EqualError(t, err, "publisher_v2 requires a v2 backend; legacy attachment is not allowed")
}
