// Package cbpf compiles pcap capture filters into the verified eBPF
// programs pdump's dataplane runs.
//
// The first compile loads the packaged libpcap and DPDK compiler.
package cbpf

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"structs"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// ErrInvalidFilter marks a filter the compiler refuses.
var ErrInvalidFilter = errors.New("invalid pdump filter")

// debugPrefix opens the debug lines of DPDK's converter and verifier.
const debugPrefix = "BPF: "

// These structures mirror the compiler ABI in modules/pdump/bpf/compile.h.
type compileResult struct {
	_            structs.HostLayout
	Instructions *uint64
	Count        uint32
	Reason       *byte
	Lines        *logLine
	LineCount    uintptr
	LineCapacity uintptr
}

type logLine struct {
	_        structs.HostLayout
	Severity uint32
	Message  *byte
}

const (
	severityError = iota
	severityWarning
	severityInfo
)

type compilerLibrary struct {
	Compile func(string, uint32, *compileResult) int32
	Free    func(*compileResult)
}

var (
	libraryMu     sync.Mutex
	loadedLibrary *compilerLibrary
)

// Keep a successfully bound library loaded for the life of the process.
func loadLibrary() (*compilerLibrary, error) {
	libraryMu.Lock()
	defer libraryMu.Unlock()
	if loadedLibrary != nil {
		return loadedLibrary, nil
	}

	// Loader diagnostics belong to the OS thread that looked up the symbol.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	handle, err := purego.Dlopen("libyanet_pdump_bpf.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("load pdump compiler: %w", err)
	}
	library := &compilerLibrary{}
	for symbol, target := range map[string]any{
		"pdump_bpf_compile":     &library.Compile,
		"pdump_bpf_result_free": &library.Free,
	} {
		address, err := purego.Dlsym(handle, symbol)
		if err != nil {
			_ = purego.Dlclose(handle)
			return nil, fmt.Errorf("load pdump compiler symbol %s: %w", symbol, err)
		}
		purego.RegisterFunc(target, address)
	}
	loadedLibrary = library
	return library, nil
}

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
	library, err := loadLibrary()
	if err != nil {
		return nil, err
	}
	var result compileResult
	var pinned runtime.Pinner
	pinned.Pin(&result)
	defer pinned.Unpin()
	rc := library.Compile(filter, snaplen, &result)
	defer library.Free(&result)
	m.logLines(&result)
	switch rc {
	case 0:
		return slices.Clone(unsafe.Slice(result.Instructions, result.Count)), nil
	case -int32(syscall.EINVAL):
		reason := strings.TrimSpace(unix.BytePtrToString(result.Reason))
		return nil, fmt.Errorf("%w %q: %s", ErrInvalidFilter, filter, reason)
	default:
		return nil, fmt.Errorf("compile filter %q: %w", filter, syscall.Errno(-rc))
	}
}

// logLines passes the lines a compile logged to the logger, the debug
// lines of DPDK's converter and verifier only when asked to.
func (m *Compiler) logLines(result *compileResult) {
	for _, line := range unsafe.Slice(result.Lines, result.LineCount) {
		message := strings.TrimSpace(unix.BytePtrToString(line.Message))
		field := zap.String("line", message)
		switch line.Severity {
		case severityError:
			m.log.Error("filter compiler reported an error", field)
		case severityWarning:
			m.log.Warn("filter compiler reported a warning", field)
		case severityInfo:
			m.log.Info("filter compiler reported", field)
		default:
			if strings.HasPrefix(message, debugPrefix) && !m.debugEBPF {
				continue
			}
			m.log.Debug("filter compiler reported", field)
		}
	}
}
