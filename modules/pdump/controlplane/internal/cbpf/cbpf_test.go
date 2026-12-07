package cbpf_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpf"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpftest"
)

// exit is the opcode of the instruction that ends an eBPF program.
const exit = 0x95

// Test_Compiler_ConcurrentCalls verifies that overlapping compiles return
// their own instructions and send their diagnostics to the calling logger.
func Test_Compiler_ConcurrentCalls(t *testing.T) {
	cbpftest.Preload(t)
	for _, filter := range []string{"tcp", "icmp6", "arp", "ip6 and src net 2001:db8::/32"} {
		t.Run(filter, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.InfoLevel)
			program, err := cbpf.NewCompiler(cbpf.WithLog(zap.New(core))).Compile(filter, 64)
			require.NoError(t, err)
			summary := logs.FilterLevelExact(zap.InfoLevel).All()
			require.Len(t, summary, 1)
			require.Contains(t, summary[0].ContextMap()["line"],
				fmt.Sprintf("filter '%s' compiles to %d instructions", filter, len(program)),
			)

			again, err := cbpf.NewCompiler().Compile(filter, 64)
			require.NoError(t, err)
			require.Equal(t, again, program)
		})
	}
}

// Test_Compiler_Compile_AcceptsFilterCorpus verifies that the filters the
// web UI offers, the one the VM suite captures with and the empty filter
// compile into verified programs that end the program on their last
// instruction.
//
// Port and IPv4 network filters stay out: DPDK's verifier shifts past 64
// bits on them, which the sanitized builds abort on.
func Test_Compiler_Compile_AcceptsFilterCorpus(t *testing.T) {
	cbpftest.Preload(t)
	filters := []string{
		"",
		"tcp", "udp", "icmp", "icmp6", "ip", "ip6", "ether host 02:00:00:00:00:01", "arp",
		"host 192.0.2.1", "src host 192.0.2.1", "dst host 198.51.100.1", "ip6 host 2001:db8::1",
		"proto 47", "broadcast", "multicast", "less 128", "greater 64",
		"tcp and not udp", "udp or icmp", "not arp",
		"ip6 and src net 2001:db8::/32",
		"udp and dst host 192.0.3.1",
	}
	compiler := cbpf.NewCompiler()
	for _, filter := range filters {
		for _, snaplen := range []uint32{64, 16384} {
			program, err := compiler.Compile(filter, snaplen)

			require.NoError(t, err, "filter %q, snapshot length %d", filter, snaplen)
			require.NotEmpty(t, program, "filter %q, snapshot length %d", filter, snaplen)
			require.Equal(t, uint64(exit), program[len(program)-1]&0xff, "filter %q, snapshot length %d", filter, snaplen)
		}
	}
}

// Test_Compiler_Compile_EmptyFilterReturnsSnapshotLength verifies that the
// empty filter compiles into the program libpcap and DPDK's converter give
// it: load the packet into the context registers, return the snapshot
// length.
func Test_Compiler_Compile_EmptyFilterReturnsSnapshotLength(t *testing.T) {
	cbpftest.Preload(t)
	cases := []struct {
		snaplen uint32
		program []uint64
	}{
		{snaplen: 64, program: []uint64{0xaf, 0x77af, 0x16bf, 0x40_0000_00b4, exit}},
		{snaplen: 16384, program: []uint64{0xaf, 0x77af, 0x16bf, 0x4000_0000_00b4, exit}},
	}
	for _, tc := range cases {
		program, err := cbpf.NewCompiler().Compile("", tc.snaplen)

		require.NoError(t, err)
		require.Equal(t, tc.program, program, "snapshot length %d", tc.snaplen)
	}
}

// Test_Compiler_Compile_RefusesInvalidFilter verifies that a filter
// libpcap does not compile, a zero snapshot length and a NUL byte are
// refused as an invalid filter.
func Test_Compiler_Compile_RefusesInvalidFilter(t *testing.T) {
	cbpftest.Preload(t)
	cases := []struct {
		name    string
		filter  string
		snaplen uint32
	}{
		{name: "syntax error", filter: "tcp port", snaplen: 64},
		{name: "dangling operator", filter: "ip6 and", snaplen: 64},
		{name: "unknown keyword", filter: "tcpp", snaplen: 64},
		{name: "zero snapshot length", filter: "ip", snaplen: 0},
		{name: "NUL byte", filter: "ip\x00tcp", snaplen: 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			program, err := cbpf.NewCompiler().Compile(tc.filter, tc.snaplen)

			require.ErrorIs(t, err, cbpf.ErrInvalidFilter)
			require.Nil(t, program)
		})
	}
}

// Test_Compiler_Compile_RefusalCarriesPcapReason verifies that a refused
// filter's error carries the reason libpcap gave, and that the compile
// logs it as an error.
func Test_Compiler_Compile_RefusalCarriesPcapReason(t *testing.T) {
	cbpftest.Preload(t)
	core, logs := observer.New(zapcore.DebugLevel)

	_, err := cbpf.NewCompiler(cbpf.WithLog(zap.New(core))).Compile("tcp port", 64)

	require.ErrorIs(t, err, cbpf.ErrInvalidFilter)
	require.ErrorContains(t, err, "syntax error", "libpcap's reason")
	require.Len(t, logs.FilterLevelExact(zapcore.ErrorLevel).All(), 1)
}

// Test_Compiler_Compile_DebugLinesFollowDebugEBPF verifies that the debug
// lines of DPDK's converter and verifier reach the logger only when asked
// for, while the compiler's own summary always does.
func Test_Compiler_Compile_DebugLinesFollowDebugEBPF(t *testing.T) {
	cbpftest.Preload(t)
	for _, debugEBPF := range []bool{false, true} {
		core, logs := observer.New(zapcore.DebugLevel)
		compiler := cbpf.NewCompiler(cbpf.WithLog(zap.New(core)), cbpf.WithDebugEBPF(debugEBPF))

		_, err := compiler.Compile("ip", 64)

		require.NoError(t, err)
		require.Len(t, logs.FilterLevelExact(zapcore.InfoLevel).All(), 1, "the summary line")
		require.Equal(t, debugEBPF, logs.FilterLevelExact(zapcore.DebugLevel).Len() > 0, "debug lines with debug set to %v", debugEBPF)
	}
}
