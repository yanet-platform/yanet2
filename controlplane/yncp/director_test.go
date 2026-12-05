package yncp_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/controlplane/yncp"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
)

// newDirectorConfig creates a ready fixture with an ephemeral local endpoint.
func newDirectorConfig(t *testing.T) (*yncp.Config, *nativetest.Dataplane) {
	t.Helper()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	t.Cleanup(func() {
		mappings, err := os.ReadFile("/proc/self/maps")
		require.NoError(t, err)
		require.NotContains(t, string(mappings), strings.ReplaceAll(directory, "\n", `\012`))
	})
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"decap", "dscp"}})
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	config := yncp.DefaultConfig()
	config.MemoryPath = filepath.Join(directory, entries[0].Name())
	config.Gateway.InstanceID = xcfg.NewRequired(uint32(0))
	config.Gateway.Server.Endpoint = "127.0.0.1:0"
	config.Gateway.Server.HTTPEndpoint = ""
	module := decap.DefaultConfig()
	module.InstanceID = xcfg.NewRequired(uint32(0))
	module.MemoryPath = xcfg.MustNonEmptyString(config.MemoryPath)
	config.Modules.Decap = xcfg.NewOptional(*module)
	return config, dataplane
}

// Test_Director_BundleConstructorErrorReleasesSharedMemory verifies that a
// module creation failure is reported and its mapping is released.
func Test_Director_BundleConstructorErrorReleasesSharedMemory(t *testing.T) {
	config, _ := newDirectorConfig(t)
	config.Modules.Decap.Unwrap().MemoryPath = xcfg.MustNonEmptyString(filepath.Join(t.TempDir(), "missing"))
	director, err := yncp.NewDirector(config)
	if director != nil {
		t.Cleanup(func() { require.NoError(t, director.Close()) })
	}
	require.Nil(t, director)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "failed to initialize bundle")
	require.ErrorContains(t, err, "decap module")
}

// Test_Director_GatewayConstructorErrorReleasesServices verifies that a
// proxy setup failure closes earlier services and releases shared memory.
func Test_Director_GatewayConstructorErrorReleasesServices(t *testing.T) {
	config, _ := newDirectorConfig(t)
	dscpConfig := dscp.DefaultConfig()
	dscpConfig.InstanceID = xcfg.NewRequired(uint32(0))
	dscpConfig.MemoryPath = xcfg.MustNonEmptyString(config.MemoryPath)
	config.Modules.DSCP = xcfg.NewOptional(*dscpConfig)
	missing := filepath.Join(t.TempDir(), "missing")
	config.Gateway.Server.TLS = &gateway.TLSConfig{
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, missing, missing)},
	}
	director, err := yncp.NewDirector(config)
	if director != nil {
		t.Cleanup(func() { require.NoError(t, director.Close()) })
	}
	require.Nil(t, director)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "failed to create gateway")
}

// Test_Director_WaitsForStorage verifies that an inaccessible or unready
// arena can become usable before the deadline.
func Test_Director_WaitsForStorage(t *testing.T) {
	cases := []struct {
		name string
	}{
		{name: "missing file"},
		{name: "temporary symlink loop"},
		{name: "empty file before sizing"},
		{name: "unready instance"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, dataplane := newDirectorConfig(t)
			path := config.MemoryPath
			magic := &dataplane.Instance().Dp.ReadyMagic
			ready := atomic.LoadUint64(magic)
			defer atomic.StoreUint64(magic, ready)
			if tc.name == "unready instance" {
				atomic.StoreUint64(magic, 0)
			} else {
				config.MemoryPath = filepath.Join(t.TempDir(), "pending")
				switch tc.name {
				case "temporary symlink loop":
					require.NoError(t, os.Symlink(config.MemoryPath, config.MemoryPath))
				case "empty file before sizing":
					require.NoError(t, os.WriteFile(config.MemoryPath, nil, 0o600))
				}
			}
			retries := 0
			core, _ := observer.New(zap.DebugLevel)
			log := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
				if entry.Message == "waiting for dataplane instances" {
					retries++
					require.Equal(t, 1, retries)
					if tc.name == "unready instance" {
						atomic.StoreUint64(magic, ready)
					} else {
						if tc.name != "missing file" {
							require.NoError(t, os.Remove(config.MemoryPath))
						}
						require.NoError(t, os.Symlink(path, config.MemoryPath))
					}
				}
				return nil
			}))
			director, err := yncp.NewDirector(config, yncp.WithLog(log))
			if director != nil {
				t.Cleanup(func() { require.NoError(t, director.Close()) })
			}
			require.NoError(t, err)
			require.NotNil(t, director)
			require.Equal(t, 1, retries)
		})
	}
}

// Test_Director_RejectsInvalidStorage verifies that version and instance
// errors fail without retrying or leaking the mapping.
func Test_Director_RejectsInvalidStorage(t *testing.T) {
	cases := []struct {
		name string
	}{
		{name: "version mismatch"},
		{name: "missing instance"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, dataplane := newDirectorConfig(t)
			if tc.name == "version mismatch" {
				magic := &dataplane.Instance().Dp.ReadyMagic
				ready := atomic.LoadUint64(magic)
				atomic.StoreUint64(magic, ready^1)
				defer atomic.StoreUint64(magic, ready)
			} else {
				config.Gateway.InstanceID = xcfg.NewRequired(^uint32(0))
			}
			core, logs := observer.New(zap.DebugLevel)
			director, err := yncp.NewDirector(config, yncp.WithLog(zap.New(core)))
			if director != nil {
				t.Cleanup(func() { require.NoError(t, director.Close()) })
			}
			require.Nil(t, director)
			if tc.name == "version mismatch" {
				require.ErrorIs(t, err, zone.ErrVersionMismatch)
			} else {
				require.ErrorContains(t, err, "no dataplane instance")
			}
			require.Empty(t, logs.FilterMessage("waiting for dataplane instances").All())
		})
	}
}
