//go:build linux && (amd64 || arm64)

package helperproto

import (
	"errors"
	"fmt"
	"math"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// StorageMapping keeps the shared bytes and the full address range to release.
type StorageMapping struct {
	Bytes       []byte
	reservation []byte
}

// MapStorage maps the file at the allocator's alignment so an arena the
// helper reserves remains a whole block when subdivided by the client.
func MapStorage(file *os.File, size uint64, alignment int) (*StorageMapping, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if uint64(info.Size()) < size {
		return nil, fmt.Errorf("storage of %d bytes is shorter than %d", info.Size(), size)
	}
	if alignment <= 0 || alignment&(alignment-1) != 0 {
		return nil, fmt.Errorf("invalid storage alignment %d", alignment)
	}
	if size == 0 || size > uint64(math.MaxInt-alignment) {
		return nil, fmt.Errorf("invalid storage size %d", size)
	}
	const access = unix.PROT_READ | unix.PROT_WRITE
	fd := int(file.Fd())
	data, err := unix.Mmap(fd, 0, int(size), access, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	if uintptr(unsafe.Pointer(&data[0]))%uintptr(alignment) == 0 {
		return &StorageMapping{Bytes: data, reservation: data}, nil
	}
	if err := unix.Munmap(data); err != nil {
		return nil, err
	}

	// Reserve the whole interval before replacing its aligned middle.
	// MAP_FIXED must never displace a mapping owned by another goroutine.
	reservation, err := unix.Mmap(-1, 0, int(size)+alignment, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return nil, err
	}
	offset := -uintptr(unsafe.Pointer(&reservation[0])) & uintptr(alignment-1)
	data = reservation[offset : offset+uintptr(size) : offset+uintptr(size)]
	_, err = unix.MmapPtr(fd, 0, unsafe.Pointer(&data[0]), uintptr(size), access, unix.MAP_SHARED|unix.MAP_FIXED)
	if err != nil {
		return nil, errors.Join(err, unix.Munmap(reservation))
	}
	return &StorageMapping{Bytes: data, reservation: reservation}, nil
}

// Close releases the mapping and its alignment padding.
func (m *StorageMapping) Close() error {
	return unix.Munmap(m.reservation)
}
