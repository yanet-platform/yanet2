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
	"os"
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
	// Instances holds the dataplane instances, one per NUMA node.
	Instances []*Instance
}

// Instance is one dataplane instance: its dataplane zone and the
// control-plane zone that follows it.
type Instance struct {
	Index         int
	file          *os.File
	nativeWorkers bool
	Dp            *layout.DpConfig
	Cp            *layout.CpConfig
	// memory is the instance's whole storage extent.
	memory            []byte
	counterSelections counterSelectionCache
}

// Attach maps the storage file at path and finds its ready instances.
func Attach(path string) (*Storage, error) {
	return attach(path, false)
}

// AttachLive binds native workers to the process holding their storage lock.
func AttachLive(path string) (*Storage, error) {
	return attach(path, true)
}

func attach(path string, live bool) (*Storage, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	if live {
		// dataplane_init must own both bytes before it may truncate the
		// inode. Hold a shared lock on the first until after unmapping.
		lock := unix.Flock_t{Type: unix.F_RDLCK, Len: 1}
		if err := unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &lock); err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
				return nil, ErrNotReady
			}
			return nil, fmt.Errorf("pin dataplane storage: %w", err)
		}
	}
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
	m := &Storage{data: data}
	if live {
		m.file = file
		file = nil
	}
	if err := m.findInstances(); err != nil {
		_ = m.Close()
		return nil, err
	}
	if live {
		for _, instance := range m.Instances {
			if !instance.DataplaneAlive() {
				return nil, errors.Join(ErrNotReady, m.Close())
			}
		}
	}
	return m, nil
}

// MonitorsDataplane reports whether publication requires a verified owner.
func (m *Instance) MonitorsDataplane() bool {
	return m != nil && m.nativeWorkers && m.file != nil
}

// DataplaneAlive checks the open-file-description lock held by the
// dataplane mapping. A new dataplane cannot take over while attached.
func (m *Instance) DataplaneAlive() bool {
	if !m.nativeWorkers {
		return true
	}
	if m.file == nil {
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
	if uintptr(len(data)) < unsafe.Sizeof(layout.DpConfig{}) {
		return nil, fmt.Errorf("%d bytes cannot hold a dataplane zone", len(data))
	}
	m := &Storage{data: data, borrowed: true}
	if err := m.findInstances(); err != nil {
		return nil, err
	}
	return m, nil
}

// Close unmaps the storage; nothing read from it may be used afterwards.
// A second call does nothing.
func (m *Storage) Close() error {
	m.Instances = nil
	data := m.data
	m.data = nil
	if m.borrowed || data == nil {
		return nil
	}
	err := syscall.Munmap(data)
	if m.file != nil {
		err = errors.Join(err, m.file.Close())
	}
	return err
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
		m.Instances = append(m.Instances, &Instance{
			Index:         idx,
			file:          m.file,
			nativeWorkers: dp.WorkerCount != 0 && !dp.ExternalWorkerRounds,
			Dp:            dp,
			Cp:            cp,
			memory:        memory,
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
