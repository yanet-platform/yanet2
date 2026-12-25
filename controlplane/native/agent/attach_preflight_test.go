//go:build linux && (amd64 || arm64)

package agent_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Attach_Preflight holds each lock in a different process from the caller.
func Test_Attach_Preflight(t *testing.T) {
	if path := os.Getenv("YANET_TEST_BUSY_ZONE"); path != "" {
		storage, err := zone.Attach(path)
		require.NoError(t, err)
		defer storage.Close()
		instance := storage.Instances[0]
		owner, err := agent.Attach(instance, "forward", 1<<20)
		require.ErrorIs(t, err, syscall.EBUSY)
		require.Nil(t, owner)
		fmt.Println("all entry points refused")
		return
	}
	bin, err := os.Executable()
	require.NoError(t, err)
	for _, held := range []string{"config", "agent", "generation"} {
		t.Run(held, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(nativetest.KeepEnv, dir)
			dp := newDataplane(t, 32*datasize.MB)
			instance := dp.Instance()
			incumbent := attach(t, instance, "l3b", datasize.MB)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(dir, files[0].Name())
			cp := instance.Cp
			root, registry := cp.CpConfigGen.Load(), cp.AgentRegistry.Get()
			count, allocated, free := registryCount(instance), cp.MemoryContext.BallocCount, zoneFree(instance)
			var pid int32
			var agentWord, genWord uint32
			switch held {
			case "config":
				pid = int32(os.Getpid())
				require.True(t, atomic.CompareAndSwapInt32(&cp.ConfigLock, 0, pid))
				defer atomic.CompareAndSwapInt32(&cp.ConfigLock, pid, 0)
			case "agent":
				agentWord = 1
				require.True(t, atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1))
				defer atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 1, 0)
			case "generation":
				genWord = 1
				require.True(t, atomic.CompareAndSwapUint32(&cp.GenLock.Locked, 0, 1))
				defer atomic.CompareAndSwapUint32(&cp.GenLock.Locked, 1, 0)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "-test.run=^Test_Attach_Preflight$", "-test.count=1")
			cmd.Env = append(os.Environ(), "YANET_TEST_BUSY_ZONE="+path)
			cmd.WaitDelay = time.Second
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil || err != nil {
				dp.Abandon()
				t.Fatalf("attach failed or hung: %v, %v: %s", ctx.Err(), err, out)
			}
			require.Contains(t, string(out), "all entry points refused")
			require.Equal(t, pid, atomic.LoadInt32(&cp.ConfigLock))
			require.Equal(t, agentWord, atomic.LoadUint32(&cp.AgentLock.Locked))
			require.Equal(t, genWord, atomic.LoadUint32(&cp.GenLock.Locked))
			require.Equal(t, allocated, cp.MemoryContext.BallocCount, "even a rolled-back allocation is too late")
			require.Same(t, root, cp.CpConfigGen.Load())
			require.Same(t, registry, cp.AgentRegistry.Get())
			require.Equal(t, count, registryCount(instance))
			require.Same(t, incumbent.Agent, registered(instance, "l3b"))
			require.Equal(t, free, zoneFree(instance))
		})
	}
}
