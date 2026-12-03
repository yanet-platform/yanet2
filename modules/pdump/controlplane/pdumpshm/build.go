//go:build linux && (amd64 || arm64)

// Package pdumpshm builds pdump module configurations in shared memory
// without cgo.
//
// A configuration holds the module header, the compiled filter and its
// text, the capture mode and snapshot length, the capture rate's token
// bucket and the link to the ring it captures into. The bucket, the filter
// and its text are charged to the agent's memory context, as the
// configuration itself is.
package pdumpshm

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// ModuleType is the module type a configuration is published as.
	ModuleType = "pdump"
	// RingType is the object type of the ring a configuration links.
	RingType = "ring"

	// DefaultMode captures every packet on input, and MaxMode is the
	// bitmap of every mode the dataplane knows.
	DefaultMode = uint32(layout.PdumpInput)
	MaxMode     = uint32(layout.PdumpAll)
	// DefaultSnaplen is the snapshot length of a configuration that asks
	// for none: the largest packet a buffer holds.
	DefaultSnaplen = uint32(layout.MbufMaxSize)
	// MaxRatePPS is the largest capture rate in packets per second.
	MaxRatePPS = uint64(layout.PdumpRatePpsMax)
	// MinRingCapacity is the smallest ring a configuration may capture
	// into: one that holds the largest record.
	MinRingCapacity = uint32(layout.PdumpMinRingCapacity)
	// RecordHdrSize is the size of the metadata in front of a captured
	// packet's bytes, and RecordMagic the value it opens with.
	RecordHdrSize = uint32(unsafe.Sizeof(layout.PdumpRecordHdr{}))
	RecordMagic   = uint32(layout.PdumpRecordMagic)

	// rateSkippedCounter counts the packets the capture rate refused.
	rateSkippedCounter = "pdump_rate_skipped"

	configSize      = unsafe.Sizeof(layout.PdumpModuleConfig{})
	bucketSize      = unsafe.Sizeof(layout.TokenBucket{})
	instructionSize = unsafe.Sizeof(uint64(0))
)

var (
	// ErrInvalidConfig marks a configuration the build cannot take.
	ErrInvalidConfig = errors.New("invalid pdump configuration")
	// ErrNoTime marks a capture rate asked for before any worker published
	// the time its token bucket starts from.
	ErrNoTime = errors.New("no dataplane time published")
)

// Config is what a pdump configuration captures.
type Config struct {
	// Filter is the filter's text, kept for the readers of the
	// configuration.
	Filter string
	// Program is the compiled and verified filter, one word per
	// instruction in DPDK's encoding.
	Program []uint64
	// Mode is the bitmap of the queues captured.
	Mode uint32
	// Snaplen bounds each record's captured bytes; zero selects
	// DefaultSnaplen.
	Snaplen uint32
	// RatePPS bounds the captures per second; zero captures every match.
	RatePPS uint64
	// Ring names the ring the records go to.
	Ring string
}

// NewConfig builds a pdump configuration in the agent's memory, in this
// order: the header, its rate counter, the capture rate's bucket, the
// program, the filter's text and the link to the ring.
//
// A module or ring name its field cannot hold whole is refused as an
// invalid name; a missing ring, a mode outside MaxMode, a rate above
// MaxRatePPS, an empty program and a filter text with a NUL as an invalid
// configuration; a nonzero rate while no worker has published the time as
// no time, all before anything is allocated. A later failure frees all
// the build took; an exhausted agent fails with the allocator's
// out-of-memory error.
func NewConfig(owner *agent.Agent, name string, config Config) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(ModuleType, name); err != nil {
		return nil, err
	}
	if err := cpconfig.CheckLinkedObjectNames(RingType, config.Ring); err != nil {
		return nil, err
	}
	if err := checkConfig(&config); err != nil {
		return nil, fmt.Errorf("pdump module %q: %w", name, err)
	}
	var now uint64
	if config.RatePPS != 0 {
		var ok bool
		if now, ok = owner.Instance.CurrentTime(); !ok {
			return nil, fmt.Errorf("pdump module %q: capture rate: %w", name, ErrNoTime)
		}
	}

	context := &owner.Agent.MemoryContext
	module := (*layout.PdumpModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if module == nil {
		return nil, fmt.Errorf("allocate pdump module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*module = layout.PdumpModuleConfig{}
	if err := cpconfig.InitModule(&module.CpModule, owner, ModuleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(module), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure destroys
	// it at once.
	//
	// Every free of the walk is safe on a part the build left zeroed.
	defer func() {
		if err != nil {
			destroy(module)
		}
	}()

	module.Mode = layout.PdumpMode(config.Mode)
	module.Snaplen = config.Snaplen
	if module.Snaplen == 0 {
		module.Snaplen = DefaultSnaplen
	}
	module.RingLinkIdx = layout.PdumpRingLinkNone
	module.RateSkippedCounterId, err = cpconfig.RegisterCounter(&module.CpModule.CounterRegistry, rateSkippedCounter, 1)
	if err != nil {
		return nil, fmt.Errorf("pdump module %q: register the rate counter: %w", name, err)
	}
	if config.RatePPS != 0 {
		bucket := (*layout.TokenBucket)(shmalloc.ContextAlloc(context, bucketSize))
		if bucket == nil {
			return nil, fmt.Errorf("allocate the rate bucket of pdump module %q: %w", name, shmalloc.ErrNoMemory)
		}
		*bucket = rateBucket(config.RatePPS, now)
		module.RateBucket.Set(bucket)
	}
	if err := setProgram(module, context, config.Program); err != nil {
		return nil, fmt.Errorf("pdump module %q: %w", name, err)
	}
	if err := setFilter(module, context, config.Filter); err != nil {
		return nil, fmt.Errorf("pdump module %q: %w", name, err)
	}
	if module.RingLinkIdx, err = cpconfig.LinkObject(&module.CpModule, RingType, config.Ring); err != nil {
		return nil, fmt.Errorf("pdump module %q: link ring %q: %w", name, config.Ring, err)
	}
	return &module.CpModule, nil
}

// checkConfig refuses a configuration the build cannot take, before it
// allocates anything.
func checkConfig(config *Config) error {
	if config.Ring == "" {
		return fmt.Errorf("%w: no ring", ErrInvalidConfig)
	}
	if config.Mode&^MaxMode != 0 {
		return fmt.Errorf("%w: mode %#x outside %#x", ErrInvalidConfig, config.Mode, MaxMode)
	}
	if config.RatePPS > MaxRatePPS {
		return fmt.Errorf("%w: rate %d above %d", ErrInvalidConfig, config.RatePPS, MaxRatePPS)
	}
	if len(config.Program) == 0 {
		return fmt.Errorf("%w: empty program", ErrInvalidConfig)
	}
	// The stored text ends at its first NUL, so one inside it would cut
	// the text and the size its free returns.
	if strings.IndexByte(config.Filter, 0) >= 0 {
		return fmt.Errorf("%w: filter %q contains a NUL byte", ErrInvalidConfig, config.Filter)
	}
	return nil
}

// rateBucket returns the token bucket of a capture rate, full at that
// time, as pdump_rate_init sets it up.
//
// A packet costs a billionth of a second times the rate, rounded up, and
// the bucket holds a burst of a thousandth of the rate, rounded up, and at
// least 32 packets.
func rateBucket(ratePPS, now uint64) layout.TokenBucket {
	burst := max((ratePPS+999)/1000, 32)
	cost := (1_000_000_000 + ratePPS - 1) / ratePPS
	return layout.TokenBucket{Edt: now, Cost: cost, Cap: cost * burst}
}

// setProgram copies the program into a block of the context.
func setProgram(module *layout.PdumpModuleConfig, context *layout.MemoryContext, program []uint64) error {
	size := instructionSize * uintptr(len(program))
	block := shmalloc.ContextAlloc(context, size)
	if block == nil {
		return fmt.Errorf("allocate %d filter instructions: %w", len(program), shmalloc.ErrNoMemory)
	}
	copy(unsafe.Slice((*uint64)(block), len(program)), program)
	module.FilterIns.Set((*byte)(block))
	module.FilterInsCount = uint32(len(program))
	return nil
}

// setFilter copies the filter's text, NUL-terminated, into a block of the
// context.
func setFilter(module *layout.PdumpModuleConfig, context *layout.MemoryContext, filter string) error {
	size := uintptr(len(filter)) + 1
	block := shmalloc.ContextAlloc(context, size)
	if block == nil {
		return fmt.Errorf("allocate the filter text: %w", shmalloc.ErrNoMemory)
	}
	text := unsafe.Slice((*byte)(block), size)
	text[copy(text, filter)] = 0
	module.Filter.Set((*byte)(block))
	return nil
}
