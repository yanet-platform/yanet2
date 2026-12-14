package l3boperator

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const snapshotLimit = 4 << 20

const readyOffset = sha256.Size + 8 + sha256.Size
const receiptSize = 8 + sha256.Size + 1 + sha256.Size

var errPendingReceipt = errors.New("adapter receipt not committed")

// The adapter owns the second slot. The operator owns the first.
func receipt(file *os.File) (uint64, [32]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, [32]byte{}, err
	}
	if info.Size() == 0 || info.Size() == sha256.Size {
		return 0, [32]byte{}, nil
	}
	var data [receiptSize]byte
	if info.Size() != sha256.Size+receiptSize {
		return 0, [32]byte{}, errIncomplete
	}
	if _, err := file.ReadAt(data[:], sha256.Size); err != nil {
		return 0, [32]byte{}, err
	}
	selected := [32]byte(data[8+sha256.Size+1:])
	switch data[8+sha256.Size] {
	case 0:
		return 0, selected, errPendingReceipt
	case 1:
		version := binary.BigEndian.Uint64(data[:8])
		if version != 0 && selected == [32]byte(data[8:]) {
			return version, selected, nil
		}
		return version, selected, errPendingReceipt
	}
	return 0, [32]byte{}, errIncomplete
}

func writeReceipt(file *os.File, data []byte, offset int64) error {
	if !sameFile(file) {
		return errIncomplete
	}
	count, err := file.WriteAt(data, offset)
	if err != nil {
		return err
	}
	if count != len(data) {
		return io.ErrShortWrite
	}
	return file.Sync()
}

// A visible ready byte must never authorize an unsynced or torn payload.
func (m intent) Confirm(file *os.File) error {
	// Pin the only repairable header before touching the previous receipt.
	digest := sha256.Sum256(m.Header())
	if err := writeReceipt(file, digest[:], readyOffset+1); err != nil {
		return err
	}
	if err := writeReceipt(file, []byte{0}, readyOffset); err != nil {
		return err
	}
	data := binary.BigEndian.AppendUint64(nil, m.version)
	if err := writeReceipt(file, append(data, digest[:]...), sha256.Size); err != nil {
		return err
	}
	return writeReceipt(file, []byte{1}, readyOffset)
}

func (m intent) Confirmed(file *os.File) bool {
	version, digest, err := receipt(file)
	return err == nil && version == m.version && digest == sha256.Sum256(m.Header())
}

// The header and body share one rename. The file remains a YAML document.
func (m intent) Header() []byte {
	return fmt.Appendf(nil, "# l3b %d %d %x", m.previous, m.version, m.digest)
}

func publishedSnapshot(path string) (*ServicesSnapshot, intent, error) {
	data, err := readBounded(path, snapshotLimit+128)
	if err != nil {
		return nil, intent{}, err
	}
	header, body, found := bytes.Cut(data, []byte("\n"))
	if !found || len(header) > 128 || bytes.HasPrefix(body, []byte("# l3b ")) {
		return nil, intent{}, errIncomplete
	}
	fields := bytes.Fields(header)
	if len(fields) != 5 {
		return nil, intent{}, errIncomplete
	}
	previous, err := strconv.ParseUint(string(fields[2]), 10, 64)
	if err != nil {
		return nil, intent{}, errIncomplete
	}
	version, err := strconv.ParseUint(string(fields[3]), 10, 64)
	stamp := NewIntent(previous, version, sha256.Sum256(body))
	if err != nil || previous >= version || !bytes.Equal(header, stamp.Header()) {
		return nil, intent{}, errIncomplete
	}
	snapshot, err := ReadServicesSnapshot(bytes.NewReader(body), int64(len(body)), snapshotLimit, version)
	if err != nil {
		return nil, intent{}, err
	}
	return snapshot, stamp, nil
}

// PublishServicesSnapshot verifies the source against an independent digest.
// A retry after a lost response must supply the exact same version and body.
func PublishServicesSnapshot(path, source string, previous, version uint64, digest [32]byte) error {
	if path == "" || version <= previous {
		return errIncomplete
	}
	body, err := readBounded(source, snapshotLimit)
	if err != nil {
		return err
	}
	if bytes.HasPrefix(body, []byte("# l3b ")) {
		return errors.New("services.yaml: source already has a publication header")
	}
	if sha256.Sum256(body) != digest {
		return errors.New("services.yaml: source checksum mismatch")
	}
	if _, err := ReadServicesSnapshot(bytes.NewReader(body), int64(len(body)), snapshotLimit, version); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0600)
	if errors.Is(err, os.ErrNotExist) && previous == 0 {
		for _, suffix := range []string{"", ".state"} {
			if _, lookup := os.Stat(path + suffix); !errors.Is(lookup, os.ErrNotExist) {
				return errIncomplete
			}
		}
		lock, err = os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	// Announce the writer before waiting for overlapping readers to drain.
	if err := unix.FcntlFlock(lock.Fd(), unix.F_OFD_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK, Len: 1}); err != nil {
		return err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	if !sameFile(lock) {
		return errIncomplete
	}
	next := NewIntent(previous, version, digest)
	_, current, err := publishedSnapshot(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	last, digest, err := receipt(lock)
	if errors.Is(err, errPendingReceipt) && (last == 0 || last == previous) && current == next && digest == sha256.Sum256(next.Header()) {
		// Only the independently verified exact retry may repair an interrupted receipt.
		return next.Confirm(lock)
	}
	if err != nil || current.Version() < last || last != 0 && current.Version() == last && digest != sha256.Sum256(current.Header()) {
		return errIncomplete
	}
	if current == next {
		if last != version && last != previous {
			return errIncomplete
		}
		if err := syncSnapshotDirectory(path); err != nil {
			return err
		}
		if last == version {
			return lock.Sync()
		}
		return next.Confirm(lock)
	}
	if current.Version() != previous || last != previous {
		return fmt.Errorf("services.yaml: expected version %d, found %d", previous, current.Version())
	}
	if err := replaceFile(path, append(append(next.Header(), '\n'), body...)); err != nil {
		return err
	}
	return next.Confirm(lock)
}

func syncSnapshotDirectory(path string) error {
	// The previous writer may have died after rename but before directory sync.
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
