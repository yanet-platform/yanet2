package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_instance_profile.h"
*/
import "C"

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// InstanceProfile holds local expectations, never values read from the backing.
type InstanceProfile struct {
	native C.struct_l3b_instance_profile
	blocks []C.struct_l3b_layout_extent
}

// NewInstanceProfile derives a profile from fixed non-overlapping blocks.
func NewInstanceProfile(instance uint64, participants, guards, claimsPerParticipant uint32, blockBytes []uint64) (*InstanceProfile, error) {
	var payloadBytes uint64
	for _, size := range blockBytes {
		if size < C.sizeof_struct_l3b_allocation_header || size%8 != 0 || size > math.MaxInt64-payloadBytes {
			return nil, errors.New("invalid l3b block size")
		}
		payloadBytes += size
	}
	var digest [C.L3B_LAYOUT_DIGEST_BYTES]C.uint8_t
	for idx, value := range BootstrapLayoutDigest() {
		digest[idx] = C.uint8_t(value)
	}
	var native C.struct_l3b_instance_profile
	var pins runtime.Pinner
	pins.Pin(&native)
	pins.Pin(&digest[0])
	defer pins.Unpin()
	capacity := C.struct_l3b_instance_capacity{
		participants:           C.uint64_t(participants),
		guards:                 C.uint64_t(guards),
		blocks:                 C.uint64_t(len(blockBytes)),
		payload_bytes:          C.uint64_t(payloadBytes),
		claims_per_participant: C.uint64_t(claimsPerParticipant),
	}
	if !C.l3b_instance_profile_make(&native, C.uint64_t(instance), &digest[0], capacity) {
		return nil, errors.New("invalid l3b instance profile")
	}
	offset := native.layout.pools.offset
	blocks := make([]C.struct_l3b_layout_extent, len(blockBytes))
	for idx, size := range blockBytes {
		blocks[idx] = C.struct_l3b_layout_extent{offset: offset, bytes: C.uint64_t(size)}
		offset += C.uint64_t(size)
	}
	return &InstanceProfile{native: native, blocks: blocks}, nil
}

// PublisherV2ProfileIdentity binds the full profile without reading shared memory.
//
// The bootstrap digest covers ABI records, not deployment geometry. The profile
// digest also covers every ordered block, even when the total size is unchanged.
func (m *InstanceProfile) PublisherV2ProfileIdentity() (uint64, [sha256.Size]byte, error) {
	const blocksAndClaims = 14
	if m == nil || len(m.blocks) != blocksAndClaims || m.native.claims_per_participant != blocksAndClaims {
		return 0, [sha256.Size]byte{}, errors.New("publisher_v2 requires a 14-block profile with 14 claims per participant")
	}
	profile := m.native
	instance := uint64(profile.layout.instance)
	input := []byte("yanet-l3b-publisher-v2-profile-v1\x00")
	for _, value := range profile.layout.digest {
		input = append(input, byte(value))
	}
	for _, value := range [...]uint64{
		instance, uint64(profile.mapping_bytes), uint64(profile.participants),
		uint64(profile.block_table), uint64(profile.claim_table),
		uint64(profile.claims_per_participant),
	} {
		input = binary.BigEndian.AppendUint64(input, value)
	}
	for _, extent := range [...]C.struct_l3b_layout_extent{
		profile.layout.authority, profile.layout.roster, profile.layout.pools,
	} {
		input = binary.BigEndian.AppendUint64(input, uint64(extent.offset))
		input = binary.BigEndian.AppendUint64(input, uint64(extent.bytes))
	}
	for _, block := range m.blocks {
		input = binary.BigEndian.AppendUint64(input, uint64(block.offset))
		input = binary.BigEndian.AppendUint64(input, uint64(block.bytes))
	}
	return instance, sha256.Sum256(input), nil
}

// BlockExtent returns the exact provisioned location and length of one block.
//
// It reads the locally constructed profile, never a value from the mapping, so a
// caller can address a block by the profile it was launched with instead of
// scanning the block data.
func (m *InstanceProfile) BlockExtent(index uint) (uint64, uint64, bool) {
	if m == nil || int(index) >= len(m.blocks) {
		return 0, 0, false
	}
	return uint64(m.blocks[index].offset), uint64(m.blocks[index].bytes), true
}

// Block12Bytes reports the length the launch profile assigns to block 12.
//
// The profile digest covers every block, but a digest comparison alone cannot
// tell a caller whether the length it provisioned is the length the profile
// reserved. The protected handoff compares this value against the canonical
// block-12 total, so a profile that reserved another size is refused by number,
// not only by hash.
func (m *InstanceProfile) Block12Bytes() (uint64, bool) {
	const block12 = 12
	if m == nil || len(m.blocks) <= block12 {
		return 0, false
	}
	return uint64(m.blocks[block12].bytes), true
}

// Block11Bytes reports the length the launch profile assigns to block 11.
//
// Symmetric with Block12Bytes: the profile digest covers every block, but a
// digest alone cannot tell a caller whether the length it provisioned matches the
// canonical receipts layout. The caller compares this value against
// Block11Bytes(capacity), so a profile that reserved another size is refused by
// number.
func (m *InstanceProfile) Block11Bytes() (uint64, bool) {
	const block11 = 11
	if m == nil || len(m.blocks) <= block11 {
		return 0, false
	}
	return uint64(m.blocks[block11].bytes), true
}

// InstanceOwner retains the backing and exact launch roster in one process.
//
// The supervisor serializes its calls and reaps every returned process.
type InstanceOwner struct {
	state *instanceOwnerState
}

type instanceOwnerState struct {
	native       C.struct_l3b_instance_owner
	bytes        C.size_t
	file         *os.File
	roster       *ProcessRoster
	incarnations []C.uint64_t
	readyOffset  uint64
	readyExtent  uint64
	profile      *InstanceProfile
	closing      bool
	// fencedEpoch records the epoch whose fenced close succeeded. The closed
	// recovery branch reads the mapping only for that epoch, so the pidfd exit
	// proof that FinishFencedClose requires is part of the path, not of a
	// comment.
	fencedEpoch uint64
}

// NewInstanceOwner creates a fresh backing; it does not acquire an old one.
func NewInstanceOwner(profile *InstanceProfile) (*InstanceOwner, error) {
	if profile == nil || len(profile.blocks) == 0 {
		return nil, errors.New("l3b instance profile is missing")
	}
	var pins runtime.Pinner
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	native := C.l3b_instance_create_profiled(&profile.native, &profile.blocks[0])
	if native.fd < 0 {
		return nil, errors.New("create l3b backing")
	}
	readyOffset := uint64(0)
	readyExtent := uint64(0)
	if offset, extent, ok := profile.BlockExtent(PublisherV2ReadyBlock); ok {
		readyOffset = offset
		readyExtent = extent
	}
	return &InstanceOwner{state: &instanceOwnerState{
		native:       native,
		bytes:        profile.native.mapping_bytes,
		file:         os.NewFile(uintptr(native.fd), "l3b-instance"),
		roster:       NewProcessRoster(int(profile.native.participants)),
		incarnations: make([]C.uint64_t, int(profile.native.participants)),
		readyOffset:  readyOffset,
		readyExtent:  readyExtent,
		profile:      profile,
	}}, nil
}

// StartParticipant assigns a fresh incarnation and grants a private backing channel.
//
// The caller supplies the slot and independent profile to the child. The
// assignment is not reused if launch or handoff fails.
// Reap any returned process, even on a failed descriptor handoff.
func (m *InstanceOwner) StartParticipant(slot int, executable string, arguments []string, stdio [3]*os.File) (*os.Process, error) {
	return m.StartParticipantWithFiles(slot, executable, arguments, stdio, nil)
}

// StartParticipantWithFiles launches a participant with extra inherited
// descriptors after the backing channel.
//
// They land on descriptors 4, 5, ... in the given order, so a caller can hand a
// sealed snapshot, a manifest and an acknowledgement pipe to one child and name
// the same numbers in its arguments.
func (m *InstanceOwner) StartParticipantWithFiles(slot int, executable string, arguments []string, stdio [3]*os.File, extra []*os.File) (*os.Process, error) {
	if m.state == nil || m.state.file == nil || m.state.closing || slot < 0 {
		return nil, errors.New("l3b instance owner is not admitting participants")
	}
	native := m.state.native
	var pins runtime.Pinner
	pins.Pin(&native)
	incarnation := uint64(C.l3b_instance_assign_once(&native, C.size_t(slot)))
	pins.Unpin()
	if incarnation == 0 {
		return nil, errors.New("l3b participant assignment refused")
	}
	m.state.incarnations[slot] = C.uint64_t(incarnation)
	prefix := C.L3B_PARTICIPANT_INCARNATION_ENV + "="
	env := os.Environ()
	childEnv := env[:0]
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			childEnv = append(childEnv, entry)
		}
	}
	childEnv = append(childEnv, prefix+strconv.FormatUint(incarnation, 10))
	return m.state.roster.startWithBacking(slot, executable, arguments, stdio, m.state.file, childEnv, extra)
}

// BackingDescriptor returns a duplicate of the instance backing, so a caller can
// hand the same bytes to a participant on an inherited descriptor while the
// owner keeps its own.
func (m *InstanceOwner) BackingDescriptor() (*os.File, error) {
	if m.state == nil || m.state.file == nil {
		return nil, errors.New("l3b instance owner has no backing")
	}
	descriptor, err := syscall.Dup(int(m.state.file.Fd()))
	if err != nil {
		return nil, fmt.Errorf("duplicate l3b backing: %w", err)
	}

	return os.NewFile(uintptr(descriptor), "l3b-backing-dup"), nil
}

// ParticipantIncarnation reads the launch assignment without looking at the mapping.
func ParticipantIncarnation() (uint64, error) {
	incarnation, err := strconv.ParseUint(os.Getenv(C.L3B_PARTICIPANT_INCARNATION_ENV), 10, 64)
	if err != nil || incarnation == 0 {
		return 0, errors.New("invalid l3b participant incarnation")
	}
	return incarnation, nil
}

// FinishClose stops launches and checks the exact epoch is closed and drained.
func (m *InstanceOwner) FinishClose(epoch uint64) bool {
	if m.state == nil || m.state.file == nil {
		return false
	}
	m.state.closing = true
	native := m.state.native
	var pins runtime.Pinner
	pins.Pin(&native)
	defer pins.Unpin()
	return bool(C.l3b_instance_finish_close(&native, C.uint64_t(epoch)))
}

// ProveExit checks exact launch pidfds; it does not clear shared enrollment.
func (m *InstanceOwner) ProveExit() error {
	if m.state == nil || m.state.file == nil {
		return ErrExitUnproved
	}
	return m.state.roster.ProveExit()
}

// FinishFencedClose clears dead enrollment only after exact roster exit.
//
// First close admission. This does not clear guards, settle effects, grant
// new assignments, reopen the instance or alter the ordinary discard path.
func (m *InstanceOwner) FinishFencedClose(epoch uint64) bool {
	state := m.state
	if state == nil || state.file == nil || !state.closing || m.ProveExit() != nil {
		return false
	}
	native := state.native
	var pins runtime.Pinner
	pins.Pin(&native)
	defer pins.Unpin()
	if !bool(C.l3b_instance_finish_fenced_close(&native, C.uint64_t(epoch),
		&state.incarnations[0], C.size_t(len(state.incarnations)))) {
		return false
	}
	state.fencedEpoch = epoch
	return true
}

// Close releases local owner resources; use it only when discarding the instance.
//
// Closing cannot certify exit, settle effects, or transfer ownership.
func (m *InstanceOwner) Close() error {
	if m.state == nil || m.state.file == nil {
		return nil
	}
	m.state.roster.Abandon()
	fileError := m.state.file.Close()
	m.state.file = nil
	return errors.Join(fileError, unmapInstance(m.state.native.view, m.state.bytes))
}

// InstanceParticipant holds a checked mapping without conferring ownership.
//
// Copies share the same enrollment and mapping lifetime.
type InstanceParticipant struct {
	state *instanceParticipantState
}

type instanceParticipantState struct {
	mutex sync.RWMutex
	view  C.struct_l3b_instance_view
	slot  *C.struct_l3b_enrollment_slot
	// The scalar stat identity of the descriptor the state was attached
	// from: participants compare it to prove they share one backing file.
	// The state is pinned as a whole when its view is pinned for cgo, so
	// it must carry no Go pointers; os.FileInfo is an interface.
	backingDev uint64
	backingIno uint64
	// slotIndex is the assigned slot's number. The enrollment pointer alone does
	// not say which slot it is, and the writer-domain claim is addressed by slot.
	slotIndex    uint32
	profile      *InstanceProfile
	incarnation  uint64
	readyOffset  uint64
	readyExtent  uint64
	mappingBytes uint64
	block11      Block11Capacity
}

// AttachParticipant checks the exact profile without enrolling.
//
// The received descriptor is borrowed; this call does not take ownership of it.
func AttachParticipant(file *os.File, profile *InstanceProfile) (*InstanceParticipant, error) {
	if file == nil || profile == nil || len(profile.blocks) == 0 {
		return nil, errors.New("l3b backing or profile is missing")
	}
	descriptor, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	backingDev, backingIno := fileIdentity(info)
	var pins runtime.Pinner
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	var view C.struct_l3b_instance_view
	if err := descriptor.Control(func(raw uintptr) {
		view = C.l3b_instance_attach_profiled(C.int(raw), &profile.native, &profile.blocks[0])
	}); err != nil {
		return nil, err
	}
	if view.layout == nil {
		return nil, errors.New("l3b instance attachment refused")
	}
	readyOffset := uint64(0)
	readyExtent := uint64(0)
	if offset, extent, ok := profile.BlockExtent(PublisherV2ReadyBlock); ok {
		readyOffset = offset
		readyExtent = extent
	}
	return &InstanceParticipant{state: &instanceParticipantState{
		view:         view,
		profile:      profile,
		backingDev:   backingDev,
		backingIno:   backingIno,
		readyOffset:  readyOffset,
		readyExtent:  readyExtent,
		mappingBytes: uint64(profile.native.mapping_bytes),
	}}, nil
}

// fileIdentity extracts the scalar stat identity os.SameFile compares.
func fileIdentity(info os.FileInfo) (dev, ino uint64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}

// sameBacking reports whether info names the descriptor this state was
// attached from.
func (m *instanceParticipantState) sameBacking(info os.FileInfo) bool {
	dev, ino := fileIdentity(info)
	return m.backingDev == dev && m.backingIno == ino
}

// sameBackingState reports whether another state was attached from the same
// descriptor.
func (m *instanceParticipantState) sameBackingState(other *instanceParticipantState) bool {
	return m.backingDev == other.backingDev && m.backingIno == other.backingIno
}

// Enter takes the assigned enrollment slot only in the exact open epoch.
func (m *InstanceParticipant) Enter(slot uint32, epoch, incarnation uint64) error {
	state := m.state
	if state == nil {
		return errors.New("l3b instance enrollment refused")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.view.layout == nil || state.slot != nil || uint64(slot) >= uint64(state.view.slot_count) {
		return errors.New("l3b instance enrollment refused")
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	defer pins.Unpin()
	state.slot = C.l3b_instance_enter(
		&state.view, C.size_t(slot), C.uint64_t(epoch), C.uint64_t(incarnation),
	)
	if state.slot == nil {
		return errors.New("l3b instance enrollment refused")
	}
	state.slotIndex = slot
	state.incarnation = incarnation
	return nil
}

// Leave releases enrollment after all effects have ended, retaining the mapping.
func (m *InstanceParticipant) Leave() {
	state := m.state
	if state == nil {
		return
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	state.leaveLocked()
}

func (m *instanceParticipantState) leaveLocked() {
	if m.slot != nil {
		C.l3b_enrollment_leave(m.slot)
		m.slot = nil
		m.slotIndex = 0
		m.incarnation = 0
	}
}

// Close releases any enrollment and unmaps even a non-enrolled attachment.
func (m *InstanceParticipant) Close() error {
	state := m.state
	if state == nil {
		return nil
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.view.layout == nil {
		return nil
	}
	state.leaveLocked()
	view := state.view
	state.view = C.struct_l3b_instance_view{}
	return unmapInstance(view, state.profile.native.mapping_bytes)
}

func unmapInstance(view C.struct_l3b_instance_view, bytes C.size_t) error {
	if result, err := C.munmap(unsafe.Pointer(view.layout), bytes); result != 0 {
		return err
	}
	return nil
}
