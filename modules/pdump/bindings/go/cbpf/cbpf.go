// Package cbpf compiles pcap capture filters into the verified eBPF
// programs pdump's dataplane runs.
//
// It is the one cgo part of pdump's control plane: libpcap compiles the
// filter, and DPDK converts it from classic BPF and verifies it, all in
// process.
package cbpf

//#cgo CFLAGS: -I../../../../../
//
//#include <errno.h>
//#include <stdlib.h>
//#include "modules/pdump/bpf/compile.h"
import "C"

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"go.uber.org/zap"
)

// ErrInvalidFilter marks a filter the compiler refuses.
var ErrInvalidFilter = errors.New("invalid pdump filter")

// debugPrefix opens the debug lines of DPDK's converter and verifier.
const debugPrefix = "BPF: "

// Option configures a Compiler.
type Option func(*options)

type options struct {
	DebugEBPF bool
	Log       *zap.Logger
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// WithLog sets the logger the lines a compile logs go to.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithDebugEBPF passes the debug lines of DPDK's converter and verifier to
// the logger as well.
func WithDebugEBPF(enabled bool) Option {
	return func(o *options) {
		o.DebugEBPF = enabled
	}
}

// Compiler compiles capture filters and logs what each compile reports.
type Compiler struct {
	debugEBPF bool
	log       *zap.Logger
}

// NewCompiler returns a compiler logging to a no-op logger unless told
// otherwise.
func NewCompiler(options ...Option) *Compiler {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}
	return &Compiler{
		debugEBPF: opts.DebugEBPF,
		log:       opts.Log,
	}
}

// Compile compiles a filter for Ethernet frames captured to the snapshot
// length into a verified eBPF program, one word per instruction in DPDK's
// encoding.
//
// A filter libpcap does not compile, DPDK does not convert or its verifier
// refuses, one calling external symbols and one with a NUL byte are
// refused as an invalid filter with the reason the compile reported.
func (m *Compiler) Compile(filter string, snaplen uint32) ([]uint64, error) {
	if strings.IndexByte(filter, 0) >= 0 {
		return nil, fmt.Errorf("%w %q: contains a NUL byte", ErrInvalidFilter, filter)
	}
	cFilter := C.CString(filter)
	defer C.free(unsafe.Pointer(cFilter))

	var result C.struct_pdump_bpf_result
	defer C.pdump_bpf_result_free(&result)
	rc := C.pdump_bpf_compile(cFilter, C.uint32_t(snaplen), &result)
	m.logLines(&result)
	switch {
	case rc == 0:
	case rc == -C.EINVAL:
		return nil, fmt.Errorf("%w %q: %s", ErrInvalidFilter, filter, strings.TrimSpace(C.GoString(result.reason)))
	default:
		return nil, fmt.Errorf("compile filter %q: %w", filter, syscall.Errno(-rc))
	}

	program := make([]uint64, result.ins_count)
	copy(program, unsafe.Slice((*uint64)(unsafe.Pointer(result.ins)), result.ins_count))
	return program, nil
}

// logLines passes the lines a compile logged to the logger, the debug
// lines of DPDK's converter and verifier only when asked to.
func (m *Compiler) logLines(result *C.struct_pdump_bpf_result) {
	if result.line_count == 0 {
		return
	}
	for _, line := range unsafe.Slice(result.lines, result.line_count) {
		message := strings.TrimSpace(C.GoString(line.message))
		field := zap.String("line", message)
		switch line.severity {
		case C.PDUMP_BPF_ERROR:
			m.log.Error("filter compiler reported an error", field)
		case C.PDUMP_BPF_WARNING:
			m.log.Warn("filter compiler reported a warning", field)
		case C.PDUMP_BPF_INFO:
			m.log.Info("filter compiler reported", field)
		default:
			if strings.HasPrefix(message, debugPrefix) && !m.debugEBPF {
				continue
			}
			m.log.Debug("filter compiler reported", field)
		}
	}
}
