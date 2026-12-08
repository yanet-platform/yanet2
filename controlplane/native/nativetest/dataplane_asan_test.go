//go:build linux && (amd64 || arm64) && asan

package nativetest_test

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_Dataplane_BenchRewriting_RefreshesMarks verifies that the helper sees
// a block become unaddressable on the round following its callback's free.
func Test_Dataplane_BenchRewriting_RefreshesMarks(t *testing.T) {
	threeRounds(t)
	for _, mapping := range []string{"original", "alias"} {
		t.Run(mapping, func(t *testing.T) {
			config := nativetest.Config{CPMemory: 8 << 20}
			var dataplane *nativetest.Dataplane
			if mapping == "alias" {
				dataplane, _ = allocatorDataplaneWithLimit(t, config, 1<<20)
			} else {
				dataplane = nativetest.NewDataplane(t, config)
			}
			context := &dataplane.Instance().Cp.MemoryContext
			packets := []gopacket.Packet{xpacket.ParseEtherPacket(udpFrame(t))}
			result := testing.Benchmark(func(b *testing.B) {
				block := shmalloc.ContextAlloc(context, 64)
				require.NotNil(b, block)
				offset := dataplane.Offset(b, unsafe.Add(block, 16))
				defer func() {
					if block != nil {
						shmalloc.ContextFree(context, block, 64)
					}
				}()
				dataplane.BenchRewriting(b, packets, func(round int, _ [][]byte) {
					if round > 0 {
						poisoned, err := dataplane.HelperUnaddressable(offset)
						require.NoError(b, err)
						require.Equal(b, block == nil, poisoned)
					}
					if round == 1 {
						shmalloc.ContextFree(context, block, 64)
						block = nil
					}
				}, nativetest.BenchConfig{})
			})
			require.Equal(t, 3, result.N)
		})
	}
}

// Test_Dataplane_BenchRewriting_GuardsOddSeed verifies that the callback can
// access the last seed byte but neither neighboring byte in the mapped room.
func Test_Dataplane_BenchRewriting_GuardsOddSeed(t *testing.T) {
	threeRounds(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	seed := append(udpFrame(t), 0x11)
	require.Equal(t, 1, len(seed)%2)
	result := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, []gopacket.Packet{xpacket.ParseEtherPacket(seed)}, func(_ int, frames [][]byte) {
			frame := frames[0]
			start := unsafe.Pointer(unsafe.SliceData(frame))
			require.True(b, nativetest.Unaddressable(unsafe.Add(start, -1)))
			require.False(b, nativetest.Unaddressable(start))
			require.False(b, nativetest.Unaddressable(unsafe.Add(start, len(frame)-1)))
			require.True(b, nativetest.Unaddressable(unsafe.Add(start, len(frame))))
		}, nativetest.BenchConfig{})
	})
	require.Equal(t, 3, result.N)
}

// Test_Dataplane_SegmentedRound_ExactZeroEndsAtAllocation verifies that
// explicit and omitted zero tailroom leave no slack for any frame length.
func Test_Dataplane_SegmentedRound_ExactZeroEndsAtAllocation(t *testing.T) {
	dataplane, _ := newDataplane(t)
	udp := udpFrame(t)
	head := udp[:42]
	frames := [][]byte{head}
	packets := [][][]byte{{head, udp[len(head):]}}
	for length := 60; length <= 64; length++ {
		frame := make([]byte, length)
		frame[length-1] = byte(length)
		frames = append(frames, frame)
		packets = append(packets, [][]byte{frame})
	}
	plain, err := dataplane.SegmentedRound(0, 0, packets...)
	require.NoError(t, err)
	require.Len(t, plain.InputSlack, len(frames))
	require.Positive(t, plain.InputSlack[0])
	require.Positive(t, plain.InputSlack[1])
	require.Zero(t, plain.InputSlack[len(frames)-1])
	for _, tc := range []struct {
		name     string
		tailroom []uint16
	}{
		{"all entries omitted", nil},
		{"explicit zero followed by omitted entries", []uint16{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exact, err := dataplane.SegmentedRoundWithTailroom(0, 0, tc.tailroom, packets...)
			require.NoError(t, err)
			require.Equal(t, frames, exact.Drop)
			require.Len(t, exact.InputSlack, len(frames))
			require.Len(t, exact.DropDescriptors, len(frames))
			for idx := range frames {
				require.Zero(t, exact.InputSlack[idx], "frame length %d", len(frames[idx]))
				require.Zero(t, exact.DropDescriptors[idx].Tailroom, "frame length %d", len(frames[idx]))
			}
		})
	}
}

// Test_Dataplane_Round_SanitizerReportFailsTest verifies that a sanitizer
// report of the helper halts it, whatever the inherited options say, and
// fails the request and the test with an abnormal end and the whole report.
//
// The reply timeout is shorter than symbolizing a report takes, so the
// report ends whole only if the client waits for a helper writing one;
// the case of inherited options skips symbolizing to stay quick.
func Test_Dataplane_Round_SanitizerReportFailsTest(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]string
	}{
		{name: "default options"},
		{
			name: "inherited options that let a report pass",
			options: map[string]string{
				"ASAN_OPTIONS":  "exitcode=0:detect_leaks=0:halt_on_error=0:symbolize=0",
				"UBSAN_OPTIONS": "exitcode=0:halt_on_error=0",
				"LSAN_OPTIONS":  "exitcode=0:detect_leaks=0",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, value := range tc.options {
				t.Setenv(name, value)
			}
			var roundErr error
			test := record(t, func(t testing.TB) {
				dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultSanitizer, ReplyTimeout: time.Second})
				_, roundErr = dataplane.Round(0, 0)
			})

			requireSanitizerReport(t, roundErr, "ERROR: AddressSanitizer")
			require.True(t, test.Failed())
		})
	}
}

// Test_Dataplane_Round_ReadOfFreedBlockFailsTest verifies that both round
// forms report a sanitizer failure on retired control-plane memory.
//
// An undelivered publication retires the generation the workers still run.
// The newer generation can reuse the freed blocks, so the worker either
// touches a poisoned byte or follows a rewritten pointer first: the report
// is a use-after-poison or a SEGV, and any other failure is a defect.
func Test_Dataplane_Round_ReadOfFreedBlockFailsTest(t *testing.T) {
	cases := []struct {
		name      string
		segmented bool
	}{
		{name: "ordinary frames"},
		{name: "segmented frames", segmented: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var roundErr error
			test := record(t, func(t testing.TB) {
				dataplane, owner := newDataplane(t)
				publishPipeline(t, dataplane, nil, owner)
				undelivered := cpconfig.WithDelivery(func(*layout.DpConfig, *layout.CpConfigGen) {})
				require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
					{Name: "input"},
					{Name: "output"},
				}, undelivered))
				if tc.segmented {
					_, roundErr = dataplane.SegmentedRound(0, 0)
				} else {
					_, roundErr = dataplane.Round(0, 0)
				}
			})

			requireSanitizerReport(t, roundErr, retiredGenerationReports...)
			require.True(t, test.Failed())
		})
	}
}

// retiredGenerationReports are the reports of a worker reading retired
// control-plane memory: a poisoned byte it touched, or the address of a
// rewritten pointer it followed first.
var retiredGenerationReports = []string{
	"ERROR: AddressSanitizer: use-after-poison",
	"ERROR: AddressSanitizer: SEGV",
}

// Test_NewDataplane_PoisonsTailsOfZoneBlocks verifies that a block this
// process takes from the control-plane zone's allocator after mapping the
// storage is addressable up to its request and not past it.
func Test_NewDataplane_PoisonsTailsOfZoneBlocks(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	context := &dataplane.Instance().Cp.MemoryContext
	block := shmalloc.ContextAlloc(context, 100)
	require.NotNil(t, block)
	t.Cleanup(func() { shmalloc.ContextFree(context, block, 100) })

	require.False(t, nativetest.Unaddressable(block), "the block's first byte")
	require.False(t, nativetest.Unaddressable(unsafe.Add(block, 99)), "the block's last byte")
	require.True(t, nativetest.Unaddressable(unsafe.Add(block, 100)), "the tail past the request")
}

// Test_Dataplane_AllocatorMappingPreservesShadow verifies that helper marks
// follow allocation tails and frees in the second mapping, not stale shadow.
func Test_Dataplane_AllocatorMappingPreservesShadow(t *testing.T) {
	dataplane, owner := allocatorDataplane(t, nativetest.Config{})
	header := unsafe.Pointer(owner.Agent)
	headerSize := unsafe.Sizeof(*owner.Agent)
	require.False(t, nativetest.Unaddressable(unsafe.Add(header, headerSize-1)))
	require.True(t, nativetest.Unaddressable(unsafe.Add(header, headerSize)))
	context := &owner.Agent.MemoryContext
	block := shmalloc.ContextAlloc(context, 100)
	require.NotNil(t, block)
	require.False(t, nativetest.Unaddressable(unsafe.Add(block, 99)))
	require.True(t, nativetest.Unaddressable(unsafe.Add(block, 100)))
	poisoned := func(offset uint64) bool {
		for _, region := range dataplane.Marks() {
			if offset >= region.Offset && offset-region.Offset < region.Size {
				return true
			}
		}
		return false
	}
	require.False(t, poisoned(dataplane.Offset(t, unsafe.Add(block, 99))))
	require.True(t, poisoned(dataplane.Offset(t, unsafe.Add(block, 100))))
	require.False(t, poisoned(dataplane.Offset(t, unsafe.Add(header, headerSize-1))))
	require.True(t, poisoned(dataplane.Offset(t, unsafe.Add(header, headerSize))))
	shmalloc.ContextFree(context, block, 100)
	require.True(t, poisoned(dataplane.Offset(t, unsafe.Add(block, 99))))
}

// Test_Dataplane_Marks_MatchSanitizer verifies that the runs the helper is
// sent are exactly the bytes of the control-plane zone this process's
// sanitizer holds unaddressable: each run starts and ends where they do,
// and every sampled byte of the zone lies in a run only if it is one.
//
// Blocks of odd sizes, some freed again, leave runs that start inside a
// shadow granule as well as on its edge.
func Test_Dataplane_Marks_MatchSanitizer(t *testing.T) {
	const (
		dpMemory = uint64(4 * datasize.MB)
		cpMemory = uint64(8 * datasize.MB)
	)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{DPMemory: dpMemory, CPMemory: cpMemory})
	context := &dataplane.Instance().Cp.MemoryContext
	random := rand.New(rand.NewPCG(1, 2))
	type block struct {
		address unsafe.Pointer
		size    uintptr
	}
	var blocks []block
	for idx := range 2000 {
		size := uintptr(random.Uint64N(5000) + 1)
		address := shmalloc.ContextAlloc(context, size)
		require.NotNil(t, address)
		if idx%3 == 0 {
			shmalloc.ContextFree(context, address, size)
			continue
		}
		blocks = append(blocks, block{address: address, size: size})
	}
	t.Cleanup(func() {
		for _, block := range blocks {
			shmalloc.ContextFree(context, block.address, block.size)
		}
	})
	cp := unsafe.Pointer(dataplane.Instance().Cp)
	storage := unsafe.Add(cp, -int(dataplane.Offset(t, cp)))
	unaddressable := func(offset uint64) bool {
		return nativetest.Unaddressable(unsafe.Add(storage, offset))
	}

	runs := dataplane.Marks()

	require.NotEmpty(t, runs)
	require.True(t, slices.ContainsFunc(runs, func(run helperproto.Range) bool {
		return run.Offset%8 != 0
	}), "a run starts inside a granule")
	end := dpMemory
	for _, run := range runs {
		require.Positive(t, run.Size)
		require.LessOrEqual(t, run.Offset+run.Size, dpMemory+cpMemory)
		if run.Offset > dpMemory {
			require.Greater(t, run.Offset, end, "runs are apart, in order")
			require.False(t, unaddressable(run.Offset-1), "the byte before the run at %#x", run.Offset)
		}
		require.True(t, unaddressable(run.Offset), "the first byte of the run at %#x", run.Offset)
		require.True(t, unaddressable(run.Offset+run.Size-1), "the last byte of the run at %#x", run.Offset)
		end = run.Offset + run.Size
		if end < dpMemory+cpMemory {
			require.False(t, unaddressable(end), "the byte after the run at %#x", run.Offset)
		}
	}
	for range 100000 {
		offset := dpMemory + random.Uint64N(cpMemory)
		// The run that starts last at or before the byte holds it if any
		// does.
		next, found := slices.BinarySearchFunc(runs, offset, func(run helperproto.Range, offset uint64) int {
			return cmp.Compare(run.Offset, offset)
		})
		if !found && next > 0 {
			found = offset < runs[next-1].Offset+runs[next-1].Size
		}
		require.Equal(t, unaddressable(offset), found, "the byte at %#x", offset)
	}
}

// Test_Dataplane_Deliver_ReadPastGenerationFailsTest verifies that the
// dataplane reading past the end of a generation this process allocated
// halts the helper with a sanitizer report: the poisoned tails of this
// process's blocks reach the helper.
func Test_Dataplane_Deliver_ReadPastGenerationFailsTest(t *testing.T) {
	var roundErr error
	test := record(t, func(t testing.TB) {
		dataplane := nativetest.NewDataplane(t, nativetest.Config{Fault: helperproto.FaultReadPastGeneration})
		require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
			{Name: "input"},
		}, cpconfig.WithDelivery(dataplane.Deliver)))
		_, roundErr = dataplane.Round(0, 0)
	})

	requireSanitizerReport(t, roundErr, "ERROR: AddressSanitizer: use-after-poison")
	require.True(t, test.Failed())
}

// Test_Dataplane_AllocatorMappingRejectsInvalidReads verifies that the helper
// fails on an overread during delivery and on a round using retired memory.
//
// The delivery report proves the helper received the alias's sanitizer marks.
// The round can instead reach a rewritten pointer and report a SEGV.
func Test_Dataplane_AllocatorMappingRejectsInvalidReads(t *testing.T) {
	for _, tc := range []struct {
		Name    string
		Fault   helperproto.Fault
		Reports []string
	}{
		{Name: "deliver", Fault: helperproto.FaultReadPastGeneration, Reports: []string{"ERROR: AddressSanitizer: use-after-poison"}},
		{Name: "round", Reports: retiredGenerationReports},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			var roundErr error
			test := record(t, func(t testing.TB) {
				dataplane, owner := allocatorDataplane(t, nativetest.Config{
					Devices: []string{"port0"}, DeviceTypes: []string{"plain"}, Fault: tc.Fault,
				})
				if tc.Fault == helperproto.FaultReadPastGeneration {
					require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
						{Name: "input"},
					}, cpconfig.WithDelivery(dataplane.Deliver)))
				} else {
					publishPipeline(t, dataplane, nil, owner)
					_, err := dataplane.Round(0, 0)
					require.NoError(t, err)
					require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
						{Name: "input"}, {Name: "output"},
					}, cpconfig.WithDelivery(func(*layout.DpConfig, *layout.CpConfigGen) {})))
				}
				_, roundErr = dataplane.Round(0, 0)
			})
			requireSanitizerReport(t, roundErr, tc.Reports...)
			require.True(t, test.Failed())
		})
	}
}

// requireSanitizerReport checks that a request failed with a helper that
// ended abnormally, not by the kill, after writing a whole report that
// opens with one of the headers.
func requireSanitizerReport(t *testing.T, err error, headers ...string) {
	t.Helper()
	failure := helperFailure(t, err)
	require.NotNil(t, failure.State, "the helper ended")
	require.False(t, failure.State.Success())
	require.NotEqual(t, syscall.SIGKILL, signalOf(failure.State), "the report ends whole")
	matched := slices.ContainsFunc(headers, func(header string) bool {
		return strings.Contains(failure.Stderr, header)
	})
	require.True(t, matched, "the report opens with one of %v", headers)
	require.Contains(t, failure.Stderr, "SUMMARY: AddressSanitizer")
}
