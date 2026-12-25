package l3boperator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

var ErrCheckpointFull = errors.New("operator checkpoint exceeds 4 MiB including restart reserve")

// An empty owner file belongs to an established operator, never a new one.
var initialOwner = sha256.Sum256([]byte("l3b: first operator registration"))

type Checkpoint struct {
	Previous      [32]byte
	Owner         uint64
	Routes        map[string]bool
	Version       uint64
	Digest        [32]byte
	Parents       map[string][]byte
	Virtual       map[string][]byte
	ExplicitTCP   map[string]uint8
	Modules       map[string][]byte
	CreatePending *PendingCreation `json:",omitempty"`
	DeletePending *PendingDeletion `json:",omitempty"`
}

func sameFile(file *os.File) bool {
	info, err := file.Stat()
	current, lookup := os.Stat(file.Name())
	return err == nil && lookup == nil && info.Mode().IsRegular() && os.SameFile(info, current)
}

func (m *process) Checkpoint() *Checkpoint { return &m.state }

// Keep the target on the locked owner inode until the receipt is durable.
func (m *process) witness() error {
	if !sameFile(m.witnessFile) || !sameFile(m.ownerFile) {
		return errIncomplete
	}
	if err := writeReceipt(m.ownerFile, m.checksum[:], 0); err != nil {
		return err
	}
	if err := writeReceipt(m.witnessFile, m.checksum[:], 0); err != nil {
		return err
	}
	if err := m.ownerFile.Truncate(0); err != nil {
		return err
	}
	return m.ownerFile.Sync()
}

// Only a prefix of the pending digest can have overwritten the old receipt.
func interruptedWitness(last, previous, target [sha256.Size]byte) bool {
	for prefix := 1; prefix < sha256.Size; prefix++ {
		if bytes.Equal(last[:prefix], target[:prefix]) && bytes.Equal(last[prefix:], previous[prefix:]) {
			return true
		}
	}
	return false
}

// Persist the high-water mark before any effect. The lock inode survives replacement.
func (m *process) Claim() (func() error, error) {
	if err := validateManaged(m.config); err != nil {
		return nil, err
	}
	path := m.config.Services
	// A failed first open must not leave a spurious owner without a checkpoint.
	file, err := os.OpenFile(path+".lock", os.O_RDWR, 0600)
	if errors.Is(err, os.ErrNotExist) {
		flags := os.O_RDWR | os.O_CREATE
		for _, suffix := range []string{"", ".state", ".owner"} {
			if _, lookup := os.Stat(path + suffix); !errors.Is(lookup, os.ErrNotExist) {
				flags = os.O_RDWR
				break
			}
		}
		file, err = os.OpenFile(path+".lock", flags, 0600)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if m.witnessFile == nil {
			file.Close()
		}
	}()
	if !sameFile(file) {
		return nil, errIncomplete
	}
	lock, err := os.OpenFile(path+".owner", os.O_RDWR, 0600)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(path + ".state"); !errors.Is(err, os.ErrNotExist) {
			return nil, errIncomplete
		}
		// Publish the complete marker without replacing a competing owner's lock.
		err = installFile(path+".owner", initialOwner[:], os.Link)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		lock, err = os.OpenFile(path+".owner", os.O_RDWR, 0600)
	}
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	m.ownerFile = lock
	m.witnessFile = file
	if err := m.loadCheckpoint(); err != nil {
		if m.witnessFile != nil {
			m.witnessFile.Close()
		}
		lock.Close()
		return nil, err
	}
	if m.config.Owner <= m.state.Owner || len(m.state.Routes) != 0 && !m.canWithdraw() {
		m.witnessFile.Close()
		lock.Close()
		return nil, errIncomplete
	}
	m.state.Owner = m.config.Owner
	// A removed VIP still needs a withdrawal even if this owner never reads YAML.
	prior := m.state.Routes
	m.state.Routes = maps.Clone(prior)
	for address := range m.config.Managed {
		m.state.Routes[address] = true
	}
	err = m.SaveCheckpoint()
	if errors.Is(err, ErrCheckpointFull) {
		// Persist the new fence without admitting any additional routes.
		routes := m.state.Routes
		m.state.Routes = prior
		if failure := m.SaveCheckpoint(); failure != nil {
			err = errors.Join(err, failure)
		} else {
			err = errors.Join(err, m.withdrawAll(routes))
		}
	}
	if err != nil {
		m.witnessFile.Close()
		lock.Close()
		return nil, err
	}
	m.writers = newWriters(m.config.Managed, &m.state)
	m.advertised = map[netip.Addr]bool{}
	return func() error { return errors.Join(file.Close(), lock.Close()) }, nil
}

func (m *process) loadCheckpoint() error {
	path := m.config.Services
	file := m.witnessFile
	info, err := file.Stat()
	if err != nil || !sameFile(file) || !sameFile(m.ownerFile) {
		return errIncomplete
	}
	owner, err := m.ownerFile.Stat()
	if err != nil || os.SameFile(info, owner) || owner.Size() > sha256.Size {
		return errIncomplete
	}
	marker := make([]byte, owner.Size())
	if _, err := m.ownerFile.ReadAt(marker, 0); err != nil {
		return err
	}
	data, err := readBounded(m.config.Services+".state", 4<<20)
	var last [32]byte
	if info.Size() > sha256.Size && info.Size() != sha256.Size+receiptSize {
		return errIncomplete
	}
	length := min(info.Size(), sha256.Size)
	if _, readErr := file.ReadAt(last[:length], 0); readErr != nil {
		return readErr
	}
	untouched := (length == 0 || length == sha256.Size) && last == [32]byte{}
	if untouched && bytes.Equal(marker, initialOwner[:]) && errors.Is(err, os.ErrNotExist) {
		m.state = Checkpoint{Routes: map[string]bool{}, Parents: map[string][]byte{}, Virtual: map[string][]byte{}, Modules: map[string][]byte{}, ExplicitTCP: map[string]uint8{}}
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) <= sha256.Size {
		return errIncomplete
	}
	body := data[sha256.Size:]
	digest := sha256.Sum256(body)
	if !bytes.Equal(data[:sha256.Size], digest[:]) || json.Unmarshal(body, &m.state) != nil || m.state.Owner == 0 || m.state.Parents == nil || m.state.Virtual == nil || m.state.Modules == nil {
		return errIncomplete
	}
	if m.state.ExplicitTCP == nil || m.state.Routes == nil || !m.state.ValidModuleNames() {
		return errIncomplete
	}
	if untouched {
		// Only the first checkpoint can interrupt replacement of the initial marker.
		if m.state.Previous != [32]byte{} || len(marker) != sha256.Size {
			return errIncomplete
		}
		pending := [sha256.Size]byte(marker)
		if pending != initialOwner && pending != digest && !interruptedWitness(pending, initialOwner, digest) {
			return errIncomplete
		}
	} else if !bytes.HasPrefix(digest[:], marker) {
		return errIncomplete
	} else if length < sha256.Size {
		if len(marker) != sha256.Size || m.state.Previous != [32]byte{} || !bytes.Equal(last[:length], digest[:length]) {
			return errIncomplete
		}
	} else if last != digest && last != m.state.Previous &&
		(len(marker) != sha256.Size || !interruptedWitness(last, m.state.Previous, digest)) {
		return errIncomplete
	}
	if pending := m.state.CreatePending; pending != nil {
		if m.state.DeletePending != nil || !serviceName.MatchString(pending.Name) || pending.Request().Validate() != nil || len(pending.Incarnation) != 32 {
			return errIncomplete
		}
	}
	for address, required := range m.state.Routes {
		vip, err := netip.ParseAddr(address)
		if !required || err != nil || vip.Is4In6() || vip.Zone() != "" || vip.String() != address {
			return errIncomplete
		}
	}
	m.checksum = digest
	if last != digest || len(marker) != 0 {
		if err := syncSnapshotDirectory(path); err != nil {
			return err
		}
		return m.witness()
	}
	return nil
}

func (m *Checkpoint) ValidModuleNames() bool {
	for name := range m.Modules {
		if pb.ValidateModuleName(name) != nil {
			return false
		}
	}
	if pending := m.CreatePending; pending != nil && pending.Kind == pb.Kind_KIND_MODULE_CONFIG && pb.ValidateModuleName(pending.Name) != nil {
		return false
	}
	if pending := m.DeletePending; pending != nil && pending.Kind == pb.Kind_KIND_MODULE_CONFIG && pb.ValidateModuleName(pending.Name) != nil {
		return false
	}
	return true
}

func (m *process) SaveCheckpoint() error {
	if m.failed || !sameFile(m.witnessFile) || !sameFile(m.ownerFile) || !m.state.ValidModuleNames() {
		return errIncomplete
	}
	m.state.Previous = m.checksum
	body, err := json.Marshal(m.state)
	if err != nil {
		return err
	}
	// The next owner and each byte of the previous digest use decimal JSON.
	reserve := 20 - len(strconv.FormatUint(m.state.Owner, 10))
	for _, value := range m.state.Previous {
		reserve += 3 - len(strconv.Itoa(int(value)))
	}
	if len(body)+reserve > 4<<20-sha256.Size {
		return ErrCheckpointFull
	}
	digest := sha256.Sum256(body)
	m.failed = true
	if err := replaceFile(m.config.Services+".state", append(digest[:], body...)); err != nil {
		return err
	}
	m.checksum = digest
	if err := m.witness(); err != nil {
		return err
	}
	m.failed = false
	return nil
}

func replaceFile(path string, data []byte) error {
	return installFile(path, data, os.Rename)
}

func installFile(path string, data []byte, publish func(string, string) error) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	file, err := os.CreateTemp(directory.Name(), ".l3b-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := publish(file.Name(), path); err != nil {
		return err
	}
	return directory.Sync()
}

func (m *process) LockCheckpoint() func() {
	m.checkpoint <- struct{}{}
	return func() { <-m.checkpoint }
}

func (m *process) Accept(stamp intent) error {
	release := m.LockCheckpoint()
	defer release()
	return m.acceptLocked(stamp)
}

// The parent reconciler persists new versions. A live VIP must be able to
// return to its lease timer while that write is blocked.
func (m *vipLoop) acceptIntent(ctx context.Context, stamp intent) error {
	if !m.parentReconciler {
		return m.Accept(stamp)
	}
	select {
	case m.checkpoint <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.checkpoint }()
	if stamp.Version() != m.state.Version {
		return errIncomplete
	}
	return m.acceptLocked(stamp)
}

func (m *process) acceptLocked(stamp intent) error {
	// Only the inventory writer can settle a deletion from a previous owner.
	if pending := m.state.DeletePending; pending != nil && !pending.Managed(m.config) {
		return errIncomplete
	}
	if pending := m.state.CreatePending; pending != nil && !pending.Managed(m.config) {
		return errIncomplete
	}
	if m.failed || !sameFile(m.witnessFile) || !sameFile(m.ownerFile) || !stamp.Confirmed(m.witnessFile) || stamp.Version() < m.state.Version || stamp.Version() == m.state.Version && stamp.Digest() != m.state.Digest {
		return errIncomplete
	}
	if stamp.Version() == m.state.Version {
		return nil
	}
	version, digest := m.state.Version, m.state.Digest
	m.state.Version, m.state.Digest = stamp.Version(), stamp.Digest()
	if err := m.SaveCheckpoint(); err != nil {
		m.state.Version, m.state.Digest = version, digest
		return err
	}
	return nil
}

// Never lock the inode that rename replaces.
func LockIntent(path string) (*os.File, error) {
	lock, err := os.Open(path + ".lock")
	if err != nil {
		return nil, err
	}
	// Shared flock admits new readers even while a writer is waiting.
	probe := unix.Flock_t{Type: unix.F_RDLCK, Len: 1}
	if err := unix.FcntlFlock(lock.Fd(), unix.F_OFD_GETLK, &probe); err != nil {
		lock.Close()
		return nil, err
	}
	if probe.Type != unix.F_UNLCK {
		lock.Close()
		return nil, unix.EWOULDBLOCK
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	if !sameFile(lock) {
		lock.Close()
		return nil, errIncomplete
	}
	return lock, nil
}
