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

// Test_AttachGuarded_LateContention verifies that an obsolete check cannot replace the owner.
func Test_AttachGuarded_LateContention(t *testing.T) {
	for _, phase := range []string{"agent", "generation", "retirement"} {
		t.Run(phase, func(t *testing.T) {
			instance := newDataplane(t, 32*datasize.MB).Instance()
			previous := attach(t, instance, "l3b", datasize.MB)
			free := zoneFree(instance)
			control := instance.Cp
			published := control.CpConfigGen.Load()
			references := atomic.LoadUint64(&published.Refcnt)
			var held *uint32
			var guarded bool
			check := func(generation *zone.Generation) error {
				require.Same(t, published, generation.Gen)
				switch phase {
				case "agent":
					held = &control.AgentLock.Locked
				case "generation":
					held = &control.GenLock.Locked
				}
				if held != nil {
					require.True(t, atomic.CompareAndSwapUint32(held, 0, 1))
					t.Cleanup(func() { atomic.StoreUint32(held, 0) })
				}
				return nil
			}
			candidate, err := agent.AttachGuarded(instance, "l3b", 1<<20, check, func() bool {
				guarded = atomic.LoadUint32(&control.AgentLock.Locked) == 1 && atomic.LoadUint32(&control.GenLock.Locked) == 1
				return false
			})
			require.ErrorIs(t, err, syscall.EBUSY)
			require.Nil(t, candidate)
			require.Equal(t, phase == "retirement", guarded)
			if held != nil {
				require.EqualValues(t, 1, atomic.LoadUint32(held))
			}
			require.Same(t, previous.Agent, registered(instance, "l3b"))
			require.Equal(t, free, zoneFree(instance))
			require.Equal(t, references, atomic.LoadUint64(&published.Refcnt))
		})
	}
}

// Test_Attach_Preflight holds each lock in a different process from the caller.
func Test_Attach_Preflight(t *testing.T) {
	if path := os.Getenv("YANET_TEST_BUSY_ZONE"); path != "" {
		storage, err := zone.Attach(path)
		require.NoError(t, err)
		defer storage.Close()
		instance := storage.Instances[0]
		check := func(*zone.Generation) error {
			t.Fatal("attachment check reached on a busy instance")
			return nil
		}
		for _, tc := range []struct {
			name  string
			check func(*zone.Generation) error
		}{{"l3b", check}, {"unrdup", nil}} {
			owner, err := agent.AttachChecked(instance, tc.name, 1<<20, tc.check)
			require.ErrorIs(t, err, syscall.EBUSY)
			require.Nil(t, owner)
		}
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
