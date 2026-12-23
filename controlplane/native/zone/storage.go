//go:build linux && (amd64 || arm64)

// Package zone attaches to YANET's shared memory without cgo: it maps the
// storage file a dataplane created, finds its instances and reads the
// configuration they publish.
//
// Attach checks what a deployment can get wrong: the ready magic, so a
// dataplane of another version or one not ready yet is refused, and the
// bounds of every instance and of both its zones, so a short or foreign
// file is refused instead of faulting. A pin also bounds the generation it
// writes through. Everything else is an attach assumption, guaranteed
// where the storage is made and cited as (attach: name) where the reader
// relies on it:
//
//   - placement: an instance starts with its dataplane zone, and its
//     control-plane zone follows that zone; both are aligned for their
//     structures. The storage bootstrap refuses storage or sizes that
//     break this.
//   - trust: a dataplane of this version writes well-formed pointers, so
//     nested structures are read without bounds checks, as the C readers
//     read them.
package zone

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// The ready magic's parts: its high word marks a ready instance, bits
// 16-31 carry the module ABI version and the low 16 bits a layout counter.
const (
	readyMarkShift = 32
	abiShift       = 16
	versionMask    = 0xffff
)

// ErrNotReady reports an empty storage file or a dataplane instance
// whose initialization is not yet published.
var ErrNotReady = errors.New("dataplane instance is not ready")

// ErrVersionMismatch reports a ready instance whose dataplane was built
// with another module ABI version or another shared-memory layout than
// this process.
var ErrVersionMismatch = errors.New("dataplane shared memory version differs")

// Storage is the storage file of one dataplane mapped into this process.
type Storage struct {
	data []byte
	file *os.File
	// borrowed marks memory this package did not map.
	borrowed bool
	// ownsFile marks a backing file descriptor opened on attach.
	ownsFile bool
	// Instances holds the dataplane instances, one per NUMA node.
	Instances []*Instance
}

// Instance is one dataplane instance: its dataplane zone and the
// control-plane zone that follows it.
type Instance struct {
	Index         int
	nativeWorkers bool
	monitorOwner  bool
	Dp            *layout.DpConfig
	Cp            *layout.CpConfig
	// memory is the instance's whole storage extent.
	memory []byte
	// file is the backing storage file, or nil for memory-only fixtures.
	file *os.File
	// fileOffset is the byte offset of the instance inside the backing file.
	fileOffset        uint64
	counterSelections counterSelectionCache
}

// MappedRegion holds a temporary contiguous virtual mapping over discontiguous
// shared-memory extents in this process.
//
// Nothing derived from the mapped bytes may be used after closing the region.
type MappedRegion struct {
	data []byte
}

// Bytes returns the contiguous byte slice covering the mapped extents.
func (m *MappedRegion) Bytes() []byte {
	return m.data
}

// Close unmaps the temporary virtual reservation.
//
// Repeated calls do nothing.
func (m *MappedRegion) Close() error {
	data := m.data
	m.data = nil
	if len(data) == 0 {
		return nil
	}
	return unix.MunmapPtr(unsafe.Pointer(&data[0]), uintptr(len(data)))
}

// Attach maps the storage file at the given path and finds its ready
// instances.
//
// The backing file descriptor stays open until the storage is closed so callers
// can map multi-extent buffers on demand.
func Attach(path string) (*Storage, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// The dataplane creates the file before sizing and initializing it.
	if info.Size() == 0 {
		return nil, fmt.Errorf("%w: %s is empty", ErrNotReady, path)
	}
	if info.Size() < int64(unsafe.Sizeof(layout.DpConfig{})) {
		return nil, fmt.Errorf("%s: %d bytes cannot hold a dataplane zone", path, info.Size())
	}
	data, err := syscall.Mmap(
		int(file.Fd()), 0, int(info.Size()),
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED,
	)
	if err != nil {
		return nil, &os.PathError{Op: "map", Path: path, Err: err}
	}
	m := &Storage{data: data, file: file, ownsFile: true}
	file = nil
	if err := m.findInstances(); err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

// MonitorDataplane enables owner checks before sharing the instance.
func (m *Instance) MonitorDataplane() error {
	m.monitorOwner = m.nativeWorkers
	if !m.DataplaneAlive() {
		return ErrNotReady
	}
	return nil
}

// AttachLive requires a live owner for all native worker instances.
func AttachLive(path string) (*Storage, error) {
	storage, err := Attach(path)
	if err != nil {
		return nil, err
	}
	for _, instance := range storage.Instances {
		if err := instance.MonitorDataplane(); err != nil {
			return nil, errors.Join(err, storage.Close())
		}
	}
	return storage, nil
}

// MonitorsDataplane reports whether publication requires a verified owner.
func (m *Instance) MonitorsDataplane() bool {
	return m != nil && m.monitorOwner
}

// DataplaneAlive checks the open-file-description lock held by the
// dataplane mapping.
func (m *Instance) DataplaneAlive() bool {
	if !m.nativeWorkers {
		return true
	}
	if !m.monitorOwner {
		return false
	}
	lock, err := m.ownerLock()
	return err == nil && lock.Type == unix.F_WRLCK && lock.Pid == -1 && lock.Start == 1 && lock.Len == 1
}

// DataplaneExited permits abandoning a pending proposal only after confirmed
// loss of the mapping. A failed query or an unmonitored attach proves nothing.
func (m *Instance) DataplaneExited() bool {
	if !m.MonitorsDataplane() {
		return false
	}
	lock, err := m.ownerLock()
	return err == nil && lock.Type == unix.F_UNLCK
}

func (m *Instance) ownerLock() (unix.Flock_t, error) {
	lock := unix.Flock_t{Type: unix.F_WRLCK, Start: 1, Len: 1}
	err := unix.FcntlFlock(m.file.Fd(), unix.F_OFD_GETLK, &lock)
	return lock, err
}

// FromMemory reads a storage that is already in this process's memory,
// such as the arena of an in-process dataplane. The caller keeps the
// memory alive and owns it; Close leaves it alone.
func FromMemory(data []byte) (*Storage, error) {
	return FromMemoryWithFile(data, nil)
}

// FromMemoryWithFile reads storage already in this process's memory together
// with its backing file descriptor.
//
// The caller retains ownership of both the memory and the file descriptor.
// Closing the returned storage leaves both untouched.
func FromMemoryWithFile(data []byte, file *os.File) (*Storage, error) {
	if uintptr(len(data)) < unsafe.Sizeof(layout.DpConfig{}) {
		return nil, fmt.Errorf("%d bytes cannot hold a dataplane zone", len(data))
	}
	m := &Storage{data: data, file: file, borrowed: true}
	if err := m.findInstances(); err != nil {
		return nil, err
	}
	return m, nil
}

// Close unmaps owned storage and closes any backing file descriptor opened on
// attach.
//
// Nothing read from the storage may be used afterwards. Repeated calls do
// nothing.
func (m *Storage) Close() error {
	m.Instances = nil
	data := m.data
	m.data = nil
	file := m.file
	m.file = nil
	ownsFile := m.ownsFile
	m.ownsFile = false
	var err error
	if !m.borrowed && data != nil {
		err = errors.Join(err, syscall.Munmap(data))
	}
	if ownsFile && file != nil {
		err = errors.Join(err, file.Close())
	}
	return err
}

// extentRun is a run of extents that follow each other in the backing file,
// which one mapping covers.
type extentRun struct {
	FileOffset int64
	Bytes      uint64
}

// MapExtents stitches discontiguous page-aligned shared-memory extents from
// the instance's backing file into one temporary contiguous virtual mapping.
//
// Extents that follow each other in the backing file share one mapping. The
// caller must close the returned region before discarding it. Failures
// return the underlying system call error without leaking virtual memory
// areas.
func (m *Instance) MapExtents(extents []layout.ShmVmapExtent) (*MappedRegion, error) {
	if len(extents) == 0 {
		return nil, syscall.EINVAL
	}
	if m.file == nil {
		return nil, syscall.EBADF
	}
	pageSize := m.Dp.VmapPageSize
	hostPage := uint64(os.Getpagesize())
	if pageSize == 0 || pageSize&(pageSize-1) != 0 || pageSize < hostPage {
		return nil, syscall.EINVAL
	}

	base := uintptr(unsafe.Pointer(&m.memory[0]))
	var totalBytes uint64
	runs := make([]extentRun, 0, len(extents))
	for idx := range extents {
		block := unsafe.Pointer(extents[idx].Block.Get())
		size := uint64(extents[idx].Bytes)
		if block == nil || size == 0 || size%pageSize != 0 || !contains(m.memory, block, uintptr(size)) {
			return nil, syscall.EINVAL
		}
		relativeOffset := uint64(uintptr(block) - base)
		if relativeOffset > math.MaxUint64-m.fileOffset {
			return nil, syscall.EINVAL
		}
		fileOffset := m.fileOffset + relativeOffset
		if fileOffset%pageSize != 0 || fileOffset > math.MaxInt64 {
			return nil, syscall.EINVAL
		}
		if size > math.MaxUint64-totalBytes {
			return nil, syscall.EINVAL
		}
		totalBytes += size
		if last := len(runs) - 1; last >= 0 && uint64(runs[last].FileOffset)+runs[last].Bytes == fileOffset {
			runs[last].Bytes += size
			continue
		}
		runs = append(runs, extentRun{FileOffset: int64(fileOffset), Bytes: size})
	}
	if totalBytes > uint64(math.MaxInt) {
		return nil, syscall.EINVAL
	}

	// Reserve through the backing file, whose page size the kernel aligns a
	// mapping to. No reservation is charged to the huge page pool, and the
	// extents replace the whole range, so the reserve never faults.
	fd := int(m.file.Fd())
	reserve, err := unix.MmapPtr(
		fd,
		runs[0].FileOffset,
		nil,
		uintptr(totalBytes),
		unix.PROT_NONE,
		unix.MAP_PRIVATE|unix.MAP_NORESERVE,
	)
	if err != nil {
		runtime.KeepAlive(m.file)
		return nil, err
	}

	mapped := unsafe.Slice((*byte)(reserve), totalBytes)
	var cursor uintptr
	for _, run := range runs {
		_, err := unix.MmapPtr(
			fd,
			run.FileOffset,
			unsafe.Add(reserve, cursor),
			uintptr(run.Bytes),
			unix.PROT_READ|unix.PROT_WRITE,
			unix.MAP_SHARED|unix.MAP_FIXED|unix.MAP_POPULATE,
		)
		if err != nil {
			_ = unix.MunmapPtr(reserve, uintptr(totalBytes))
			runtime.KeepAlive(m.file)
			return nil, err
		}
		cursor += uintptr(run.Bytes)
	}
	_ = unix.Madvise(mapped, unix.MADV_DONTDUMP)
	runtime.KeepAlive(m.file)
	return &MappedRegion{data: mapped}, nil
}

// Contains reports whether size bytes at address lie inside the mapping.
func (m *Storage) Contains(address unsafe.Pointer, size uintptr) bool {
	return contains(m.data, address, size)
}

// contains reports whether size bytes at address lie inside memory.
func contains(memory []byte, address unsafe.Pointer, size uintptr) bool {
	if len(memory) == 0 {
		return false
	}
	start := uintptr(unsafe.Pointer(&memory[0]))
	at := uintptr(address)
	return at >= start && size <= uintptr(len(memory)) && at-start <= uintptr(len(memory))-size
}

// findInstances walks the instances the first one counts: each starts
// where the previous one's storage ends.
func (m *Storage) findInstances() error {
	base := unsafe.Pointer(&m.data[0])
	first := (*layout.DpConfig)(base)
	if err := checkMagic(0, atomic.LoadUint64(&first.ReadyMagic)); err != nil {
		return err
	}
	count := atomic.LoadUint32(&first.InstanceCount)
	if count == 0 {
		return errors.New("the dataplane declares no instances")
	}
	offset := uintptr(0)
	for idx := range int(count) {
		// The offset is checked before it forms a pointer, as a pointer
		// past the end of the storage is invalid even when unused.
		if size := uintptr(len(m.data)); offset > size || size-offset < unsafe.Sizeof(layout.DpConfig{}) {
			return fmt.Errorf("instance %d at offset %d lies outside the storage", idx, offset)
		}
		address := unsafe.Add(base, offset)
		dp := (*layout.DpConfig)(address)
		if err := checkMagic(idx, atomic.LoadUint64(&dp.ReadyMagic)); err != nil {
			return err
		}
		// The control-plane zone's alignment and its place after the
		// dataplane zone are not checked (attach: placement).
		cp := dp.CpConfig.Get()
		if cp == nil || !m.Contains(unsafe.Pointer(cp), unsafe.Sizeof(layout.CpConfig{})) {
			return fmt.Errorf("instance %d: control-plane zone outside the storage", idx)
		}
		if dp.StorageSize == 0 {
			return fmt.Errorf("instance %d: zero storage size", idx)
		}
		// The extent must be mapped and hold both zones whole: the reader
		// writes the locks inside them, and the next instance starts where
		// this extent ends.
		if !m.Contains(address, uintptr(dp.StorageSize)) {
			return fmt.Errorf("instance %d: storage of %d bytes at offset %d runs past the mapping", idx, dp.StorageSize, offset)
		}
		memory := unsafe.Slice((*byte)(address), dp.StorageSize)
		if !contains(memory, address, unsafe.Sizeof(layout.DpConfig{})) {
			return fmt.Errorf("instance %d: storage of %d bytes cannot hold its dataplane zone", idx, dp.StorageSize)
		}
		if !contains(memory, unsafe.Pointer(cp), unsafe.Sizeof(layout.CpConfig{})) {
			return fmt.Errorf("instance %d: control-plane zone outside the instance", idx)
		}
		nativeWorkers := dp.WorkerCount != 0 && !dp.ExternalWorkerRounds
		m.Instances = append(m.Instances, &Instance{
			Index:         idx,
			Dp:            dp,
			Cp:            cp,
			memory:        memory,
			file:          m.file,
			nativeWorkers: nativeWorkers,
			fileOffset:    uint64(offset),
		})
		offset += uintptr(dp.StorageSize)
	}
	return nil
}

// checkMagic accepts an instance's ready magic only if it equals the one
// this build was generated with.
//
// A magic without the ready mark is an instance not ready yet; a ready one
// that differs names the module ABI versions when they differ, else the
// layout counters.
func checkMagic(instance int, magic uint64) error {
	want := layout.DpConfigReadyMagic
	switch {
	case magic == want:
		return nil
	case magic>>readyMarkShift != want>>readyMarkShift:
		return fmt.Errorf("%w: instance %d magic %#x", ErrNotReady, instance, magic)
	case magic>>abiShift&versionMask != uint64(layout.ModuleABIVersion):
		return fmt.Errorf(
			"%w: instance %d: dataplane module ABI version %d, this build reads %d",
			ErrVersionMismatch, instance, magic>>abiShift&versionMask, layout.ModuleABIVersion,
		)
	default:
		return fmt.Errorf(
			"%w: instance %d: dataplane layout counter %d, this build reads %d",
			ErrVersionMismatch, instance, magic&versionMask, want&versionMask,
		)
	}
}
