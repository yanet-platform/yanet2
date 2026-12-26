//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Test_Unrdup_BudgetDeathChild verifies that a new attachment refuses a
// stalled publication, but succeeds after the previous writer released it.
func Test_Unrdup_BudgetDeathChild(t *testing.T) {
	role := os.Getenv("UNRDUP_TEST_ROLE")
	if role == "" {
		t.Skip("subprocess only")
	}
	cut := os.Getenv("UNRDUP_TEST_CUT")
	storage, err := zone.Attach(os.Getenv("UNRDUP_TEST_ZONE"))
	require.NoError(t, err)
	defer storage.Close()
	instance := storage.Instances[0]
	owner, err := agent.Attach(instance, "unrdup", 16<<20)
	if role == "successor" {
		if cut == "settled" {
			require.NoError(t, err)
			require.NotNil(t, owner)
		} else {
			require.ErrorIs(t, err, syscall.EBUSY)
			require.Nil(t, owner)
		}
		fmt.Println("SUCCESSOR", cut)
		return
	}
	require.Equal(t, "publisher", role)
	require.NoError(t, err)
	previous, err := instance.Pin()
	require.NoError(t, err)
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(previous.LookupModule("unrdup", "reverse")))
	require.NotNil(t, record)
	revision := record.Revision
	previous.Release()
	stop := func(point string) {
		if cut != point {
			return
		}
		if _, err := fmt.Fprintln(os.Stdout, "CUT", point); err != nil {
			os.Exit(90)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		os.Exit(91)
	}
	service := unrdup.NewUnrdupService(unrdup.NewBackend(owner,
		cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error { stop("built"); return nil }),
		cpconfig.WithInstall(func() { stop("reserved") }),
		cpconfig.WithPublished(func() { stop("published") }),
		cpconfig.WithInstallReservation(func() error { return nil }, func() { stop("released") }),
		cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
			phase := "PREPARE"
			if generation == instance.Cp.CpConfigGen.Load() {
				stop("delivery")
				phase = "DELIVER"
			}
			// Only the parent owns the helper and its address mapping.
			fmt.Println(phase, generation.Gen)
			var confirmed uint64
			if _, err := fmt.Fscan(os.Stdin, &confirmed); err != nil || confirmed != generation.Gen {
				os.Exit(92)
			}
			return nil
		}),
	))
	next := budgetConfig(2, 1)
	next.Services[0].FanoutRate, next.Services[0].FanoutBurst = 11, 1
	next.Services[1].FanoutRate, next.Services[1].FanoutBurst = 7, 32
	_, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "reverse", ExpectedRevision: revision[:], Config: next})
	require.NoError(t, err)
	stop("settled")
	t.Fatal("missed publication boundary")
}

// runBudgetChild distinguishes the selected crash from a watchdog timeout.
func runBudgetChild(t *testing.T, dataplane *nativetest.Dataplane, path, cut, role string) int32 {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-test.run=^Test_Unrdup_BudgetDeathChild$", "-test.count=1")
	command.Env = append(os.Environ(), "UNRDUP_TEST_ZONE="+path, "UNRDUP_TEST_CUT="+cut, "UNRDUP_TEST_ROLE="+role)
	command.WaitDelay = time.Second
	input, err := command.StdinPipe()
	require.NoError(t, err)
	output, err := command.StdoutPipe()
	require.NoError(t, err)
	var diagnostic bytes.Buffer
	command.Stderr = &diagnostic
	require.NoError(t, command.Start())
	var witnessed, delivered bool
	lines := bufio.NewScanner(output)
	for lines.Scan() {
		line := lines.Text()
		t.Log(role, line)
		if role == "successor" {
			witnessed = witnessed || line == "SUCCESSOR "+cut
			continue
		}
		witnessed = witnessed || line == "CUT "+cut
		if strings.HasPrefix(line, "PREPARE ") {
			instance := dataplane.Instance()
			proposal := instance.Cp.Proposal.Load()
			require.NotNil(t, proposal)
			require.Equal(t, fmt.Sprint("PREPARE ", proposal.Gen), line)
			require.NoError(t, dataplane.Deliver(instance.Dp, proposal))
			_, err = fmt.Fprintln(input, proposal.Gen)
			require.NoError(t, err)
		}
		if cut == "settled" && !delivered {
			instance := dataplane.Instance()
			current := instance.Cp.CpConfigGen.Load()
			if line == fmt.Sprint("DELIVER ", current.Gen) {
				require.NoError(t, dataplane.Deliver(instance.Dp, current))
				_, err = fmt.Fprintln(input, current.Gen)
				delivered = err == nil
			}
		}
	}
	err = command.Wait()
	require.NoError(t, ctx.Err(), "%s stalled at %s: %s", role, cut, diagnostic.String())
	require.NoError(t, lines.Err())
	require.True(t, witnessed, "%s missed %s: %v %s", role, cut, err, diagnostic.String())
	if role == "successor" {
		require.NoError(t, err, "%s", diagnostic.String())
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
		require.Equal(t, cut == "settled", delivered)
	}
	return int32(command.Process.Pid)
}

// Test_Unrdup_BudgetOwnerDeath verifies that a crash never publishes partial
// balances or leaves two independently spendable copies of the old credit.
func Test_Unrdup_BudgetOwnerDeath(t *testing.T) {
	for _, cut := range []string{"built", "reserved", "published", "released", "delivery", "settled"} {
		t.Run(cut, func(t *testing.T) {
			directory := t.TempDir()
			t.Setenv(nativetest.KeepEnv, directory)
			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				Workers: 1, CPMemory: 128 << 20, Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"},
				Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
			})
			files, err := os.ReadDir(directory)
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(directory, files[0].Name())
			instance := dataplane.Instance()
			control := instance.Cp
			owner, err := agent.Attach(instance, "unrdup", 16<<20)
			require.NoError(t, err)
			service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
			initial := budgetConfig(1, 2)
			initial.Services[0].FanoutBurst = 64
			created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "reverse", Config: initial})
			require.NoError(t, err)
			pinned, err := instance.Pin()
			require.NoError(t, err)
			old := (*layout.UnrdupModuleConfig)(unsafe.Pointer(pinned.LookupModule("unrdup", "reverse")))
			require.NotNil(t, old)
			require.EqualValues(t, 2, old.ServiceCount)
			buckets := unsafe.Slice(old.Services.Get(), 2)
			buckets[0].Credit, buckets[1].Credit = 113, 1973
			start := buckets[0].LastMs
			require.Equal(t, start, buckets[1].LastMs)
			// Never release a pin or shut down gracefully on a stalled zone.
			dataplane.Abandon()
			publisher := runBudgetChild(t, dataplane, path, cut, "publisher")
			if cut == "settled" {
				publisher = 0
				_, err = dataplane.PoolCount()
				require.NoError(t, err)
			}
			locked := cut == "reserved" || cut == "published"
			installed := cut != "built" && cut != "reserved"
			checkLocks := func() {
				t.Helper()
				require.Equal(t, publisher, atomic.LoadInt32(&control.ConfigLock))
				require.Zero(t, atomic.LoadUint32(&control.AgentLock.Locked))
				require.Equal(t, locked || cut == "released", atomic.LoadUint32(&control.GenLock.Locked) != 0)
			}
			checkLocks()
			require.Equal(t, created.Revision, old.Revision[:])
			for idx, credit := range []uint64{113, 1973} {
				require.Equal(t, credit, buckets[idx].Credit)
				require.Equal(t, start, buckets[idx].LastMs)
				require.Equal(t, locked, buckets[idx].Locked == 1)
				require.Equal(t, locked || !installed, buckets[idx].Active == 1)
			}
			// The publisher is dead and the isolated helper runs no packet rounds.
			current := &zone.Generation{Gen: control.CpConfigGen.Load()}
			if !installed {
				require.Same(t, pinned.Gen, current.Gen)
			} else {
				require.Equal(t, pinned.Gen.Gen+1, current.Gen.Gen)
				next := (*layout.UnrdupModuleConfig)(unsafe.Pointer(current.LookupModule("unrdup", "reverse")))
				require.NotNil(t, next)
				require.NotEqual(t, old.Revision, next.Revision)
				require.Equal(t, old.ClockDomain, next.ClockDomain)
				require.EqualValues(t, 2, next.ServiceCount)
				carried := unsafe.Slice(next.Services.Get(), 2)
				transition := carried[0].LastMs
				require.Greater(t, transition, start)
				elapsed := transition - start
				require.Less(t, 113+elapsed*3, uint64(32000))
				for idx := range carried {
					prior := &buckets[1-idx]
					balance := prior.Credit + elapsed*uint64(prior.FanoutRate)
					require.Equal(t, prior.Incarnation, carried[idx].Incarnation)
					require.Equal(t, transition, carried[idx].LastMs)
					require.Equal(t, min(balance, uint64(carried[idx].FanoutBurst)*1000), carried[idx].Credit)
					require.EqualValues(t, 1, carried[idx].Active)
					require.Zero(t, carried[idx].Locked)
				}
			}
			runBudgetChild(t, dataplane, path, cut, "successor")
			checkLocks()
			require.Same(t, current.Gen, control.CpConfigGen.Load())
		})
	}
}
