package framework

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemplateSeed(t *testing.T) {
	root, other, cache := t.TempDir(), t.TempDir(), t.TempDir()
	image := filepath.Join(root, "shared image.qcow2")
	require.NoError(t, os.WriteFile(image, []byte("base"), 0o600))
	t.Setenv("YANET_QEMU_TEMPLATE_DIR", "")
	seed, err := TemplateSeed(root, image)
	require.NoError(t, err)
	require.Equal(t, image, seed)

	t.Setenv("YANET_QEMU_TEMPLATE_DIR", cache)
	seed, err = TemplateSeed(root, image)
	require.NoError(t, err)
	require.NoFileExists(t, seed)
	require.Equal(t, filepath.Base(image), filepath.Base(seed))
	require.Equal(t, cache, filepath.Dir(filepath.Dir(seed)))
	again, err := TemplateSeed(root, image)
	require.NoError(t, err)
	require.Equal(t, seed, again)
	away, err := TemplateSeed(other, image)
	require.NoError(t, err)
	require.NotEqual(t, seed, away)
	_, err = TemplateSeed(root, filepath.Join(root, "missing.qcow2"))
	require.Error(t, err)
}
