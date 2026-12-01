package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_instance_profile.h"
*/
import "C"

import (
	"errors"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

// InstanceOwner retains the backing and exact launch roster in one process.
//
// The supervisor serializes its calls and reaps every returned process.
type InstanceOwner struct {
	state *instanceOwnerState
}

type instanceOwnerState struct {
	profile             *InstanceProfile
	native              C.struct_l3b_instance_owner
	bytes               C.size_t
	file                *os.File
	roster              *ProcessRoster
	helperCount         uint16
	incarnations        []C.uint64_t
	fencedIncarnations  []C.uint64_t
	fencedEpoch         uint64
	releasedRoster      RosterReleaseExpectation
	closing             bool
	rosterReleased      bool
	participantsRotated bool
}

// AllocationReference identifies one allocation across location reuse.
type AllocationReference struct {
	Location uint64
	Identity uint64
}

// RosterReleaseExpectation identifies the old dataplane roster claim.
type RosterReleaseExpectation struct {
	Slot       uint32
	Cell       uint32
	Allocation AllocationReference
	Operation  uint64
}

// TerminalClaimExpectation identifies one settled retained claim.
type TerminalClaimExpectation struct {
	Cell       uint32
	Block      uint32
	Allocation AllocationReference
	Operation  uint64
	Terminal   bool
}

// NewInstanceOwner creates a fresh backing; it does not acquire an old one.
func NewInstanceOwner(profile *InstanceProfile) (*InstanceOwner, error) {
	return NewInstanceOwnerWithHelpers(profile, 0)
}

// NewInstanceOwnerWithHelpers reserves mandatory launch positions in addition
// to the participant roster. The supervisor must keep shared rights from
// reaching unlisted processes; pidfds do not track descendants.
func NewInstanceOwnerWithHelpers(profile *InstanceProfile, helpers uint16) (*InstanceOwner, error) {
	if profile == nil || len(profile.blocks) == 0 {
		return nil, errors.New("l3b instance profile is missing")
	}
	if uint64(profile.native.participants) > uint64(math.MaxInt-int(helpers)) {
		return nil, errors.New("l3b launch roster too large")
	}
	var pins runtime.Pinner
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	native := C.l3b_instance_create_profiled(&profile.native, &profile.blocks[0])
	if native.fd < 0 {
		return nil, errors.New("create l3b backing")
	}
	return &InstanceOwner{state: &instanceOwnerState{
		profile:      profile,
		native:       native,
		bytes:        profile.native.mapping_bytes,
		file:         os.NewFile(uintptr(native.fd), "l3b-instance"),
		roster:       NewProcessRoster(int(profile.native.participants) + int(helpers)),
		helperCount:  helpers,
		incarnations: make([]C.uint64_t, int(profile.native.participants)),
	}}, nil
}

// StartHelper records a separate launch without granting an enrollment slot
// or passing a backing descriptor. Reap any returned process, even on error.
func (m *InstanceOwner) StartHelper(index int, executable string, arguments []string) (*os.Process, error) {
	state := m.state
	if state == nil || state.file == nil || state.closing || index < 0 || index >= int(state.helperCount) {
		return nil, errors.New("l3b instance owner is not admitting this helper")
	}
	return state.roster.Start(len(state.incarnations)+index, executable, arguments, nil)
}

// StartParticipant assigns a fresh incarnation and grants a private backing channel.
//
// The caller supplies the slot and independent profile to the child. The
// assignment is not reused if launch or handoff fails.
// Reap any returned process, even on a failed descriptor handoff.
func (m *InstanceOwner) StartParticipant(slot int, executable string, arguments []string, stdio [3]*os.File) (*os.Process, error) {
	return m.startParticipant(slot, executable, arguments, stdio, nil)
}

// StartParticipantWithFiles grants descriptors 4 and above after the private
// backing channel. The caller keeps them open until launch returns.
func (m *InstanceOwner) StartParticipantWithFiles(slot int, executable string, arguments []string, stdio [3]*os.File, files []*os.File) (*os.Process, error) {
	return m.startParticipant(slot, executable, arguments, stdio, files)
}

func (m *InstanceOwner) startParticipant(slot int, executable string, arguments []string, stdio [3]*os.File, files []*os.File) (*os.Process, error) {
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
	return m.state.roster.startWithBacking(backingLaunch{
		Index:      slot,
		Executable: executable,
		Arguments:  arguments,
		Stdio:      stdio,
		Backing:    m.state.file,
		ExtraFiles: files,
		Env:        childEnv,
	})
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
	if state == nil || state.file == nil || !state.closing || state.participantsRotated || m.ProveExit() != nil {
		return false
	}
	if state.fencedEpoch != 0 && state.fencedEpoch != epoch {
		return false
	}
	native := state.native
	var pins runtime.Pinner
	pins.Pin(&native)
	pins.Pin(&state.incarnations[0])
	defer pins.Unpin()
	if !C.l3b_instance_finish_fenced_close(
		&native,
		C.uint64_t(epoch),
		&state.incarnations[0],
		C.size_t(len(state.incarnations)),
	) {
		return false
	}
	if state.fencedEpoch == 0 {
		state.fencedEpoch = epoch
		state.fencedIncarnations = append([]C.uint64_t(nil), state.incarnations...)
	}
	return true
}

// ReleaseEpochRoster releases the exact old dataplane roster claim while closed.
func (m *InstanceOwner) ReleaseEpochRoster(epoch uint64, expected RosterReleaseExpectation) bool {
	state := m.state
	if state == nil || state.file == nil || !state.closing || state.fencedEpoch != epoch ||
		state.participantsRotated || len(state.fencedIncarnations) <= 1 || expected.Slot != 1 ||
		m.ProveExit() != nil {
		return false
	}
	if state.rosterReleased {
		return expected == state.releasedRoster
	}
	native := state.native
	profile := state.profile
	var pins runtime.Pinner
	pins.Pin(&native)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	pool := C.l3b_instance_profile_attach_pool(native.view.layout, &profile.native, &profile.blocks[0])
	release := C.struct_l3b_pool_roster_release{
		view:               &native.view,
		profile:            &profile.native,
		pool:               pool,
		epoch:              C.uint64_t(epoch),
		old_dp_participant: state.fencedIncarnations[1],
		cell:               C.size_t(expected.Cell),
		allocation: C.struct_l3b_allocation_ref{
			location: C.uint64_t(expected.Allocation.Location),
			identity: C.uint64_t(expected.Allocation.Identity),
		},
		operation: C.uint64_t(expected.Operation),
	}
	pins.Pin(&release)
	if !C.l3b_pool_release_epoch_roster(&release) {
		return false
	}
	state.releasedRoster = expected
	state.rosterReleased = true
	return true
}

// RotateParticipants burns every old participant identity while closed.
func (m *InstanceOwner) RotateParticipants(epoch uint64) ([]uint64, bool) {
	state := m.state
	if state == nil || state.file == nil || state.fencedEpoch != epoch ||
		!state.rosterReleased || state.participantsRotated {
		return nil, false
	}
	native := state.native
	replacements := make([]C.uint64_t, len(state.fencedIncarnations))
	var pins runtime.Pinner
	pins.Pin(&native)
	pins.Pin(&state.fencedIncarnations[0])
	pins.Pin(&replacements[0])
	defer pins.Unpin()
	if !C.l3b_instance_rotate_participants(
		&native,
		C.uint64_t(epoch),
		&state.fencedIncarnations[0],
		&replacements[0],
		C.size_t(len(replacements)),
	) {
		return nil, false
	}
	state.incarnations = replacements
	state.roster = NewProcessRoster(len(replacements) + int(state.helperCount))
	state.participantsRotated = true
	result := make([]uint64, len(replacements))
	for idx, incarnation := range replacements {
		result[idx] = uint64(incarnation)
	}
	return result, true
}

// RebindRetainedClaims transfers exact terminal claims to the new control plane.
func (m *InstanceOwner) RebindRetainedClaims(epoch uint64, expected []TerminalClaimExpectation) bool {
	state := m.state
	if state == nil || state.file == nil || state.fencedEpoch != epoch ||
		!state.participantsRotated || len(state.fencedIncarnations) == 0 || len(expected) == 0 {
		return false
	}
	expectations := make([]C.struct_l3b_epoch_claim_expectation, len(expected))
	for idx, claim := range expected {
		expectations[idx] = C.struct_l3b_epoch_claim_expectation{
			cell:      C.size_t(claim.Cell),
			block:     C.size_t(claim.Block),
			operation: C.uint64_t(claim.Operation),
			allocation: C.struct_l3b_allocation_ref{
				location: C.uint64_t(claim.Allocation.Location),
				identity: C.uint64_t(claim.Allocation.Identity),
			},
			terminal: C.bool(claim.Terminal),
		}
	}
	native := state.native
	profile := state.profile
	var pins runtime.Pinner
	pins.Pin(&native)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	pins.Pin(&expectations[0])
	defer pins.Unpin()
	pool := C.l3b_instance_profile_attach_pool(native.view.layout, &profile.native, &profile.blocks[0])
	rebind := C.struct_l3b_pool_epoch_rebind{
		view:               &native.view,
		profile:            &profile.native,
		pool:               pool,
		closed_epoch:       C.uint64_t(epoch),
		old_cp_participant: state.fencedIncarnations[0],
		new_cp_participant: state.incarnations[0],
		expectations:       &expectations[0],
		expectation_count:  C.size_t(len(expectations)),
	}
	pins.Pin(&rebind)
	return bool(C.l3b_pool_rebind_epoch_claims(&rebind))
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
	backing     os.FileInfo
	mutex       sync.RWMutex
	view        C.struct_l3b_instance_view
	slot        *C.struct_l3b_enrollment_slot
	profile     *InstanceProfile
	incarnation uint64
}

// AttachParticipant checks the exact profile without enrolling.
//
// The received descriptor is borrowed; this call does not take ownership of it.
func AttachParticipant(file *os.File, profile *InstanceProfile) (*InstanceParticipant, error) {
	if file == nil || profile == nil || len(profile.blocks) == 0 {
		return nil, errors.New("l3b backing or profile is missing")
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	descriptor, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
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
	return &InstanceParticipant{state: &instanceParticipantState{
		backing: info,
		view:    view,
		profile: profile,
	}}, nil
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
