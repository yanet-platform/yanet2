//go:build linux && (amd64 || arm64)

// Package retainedpolicy owns an isolated trusted-graph round-trip fixture.
package retainedpolicy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"unsafe"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Ref identifies exactly one caller-owned extent.
type Ref struct {
	Identity uint64
	Location uint64
}

// View holds a completed frozen fixture; callers must preserve its storage.
type View struct {
	extent []byte
	root   *layout.RetainedPolicyFixture
}

// Reader locates storage and reads generic classifiers in the existing helper.
type Reader interface {
	Offset(unsafe.Pointer) uint64
	ProbeClassifier(helperproto.ClassifierProbe) (uint32, error)
}

// Probe is an address pair and the helper owning its frozen storage.
type Probe struct {
	Reader      Reader
	Family      uint32
	Source      [16]byte
	Destination [16]byte
}

// Result contains a terminal decision and count deltas without worker writes.
type Result struct {
	Ordinal uint32
	Word    uint64
	Count   uint64
}

var errInvalid = errors.New("invalid retained policy fixture")

// Build claims fresh aligned storage only after validation and subset refusal.
//
// Allocation failure leaves an incomplete discard-only extent.
func Build(extent []byte, reference Ref, binding *pb.PolicyBinding) (*View, error) {
	if binding == nil {
		return nil, errInvalid
	}
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	frame, err := policyFrame(binding)
	if err != nil {
		return nil, err
	}
	rules := binding.GetRules().GetRules()
	var tags []byte
	for _, rule := range rules {
		if len(rule.GetProtoRanges()) != 0 || len(rule.GetSrcPortRanges()) != 0 ||
			len(rule.GetDstPortRanges()) != 0 || rule.GetFragment().GetKind() != 0 {
			return nil, fmt.Errorf("fixture supports only address predicates: %w", errInvalid)
		}
		tags = binary.BigEndian.AppendUint32(tags, uint32(len(rule.GetCounter())))
		tags = append(tags, rule.GetCounter()...)
	}
	root, err := extentRoot(extent, reference)
	if err != nil {
		return nil, err
	}
	for _, value := range extent {
		if value != 0 {
			return nil, errInvalid
		}
	}
	root.Identity, root.Location = reference.Identity, reference.Location
	root.ExtentSize = uint64(len(extent))
	root.RuleCount = uint32(len(rules))
	shmalloc.Init(&root.Allocator)
	shmalloc.ContextInit(&root.Context, "retained", &root.Allocator)
	start := unsafe.Sizeof(*root)
	shmalloc.PutArena(&root.Allocator, unsafe.Add(unsafe.Pointer(root), start), uintptr(len(extent))-start)
	store := func(data []byte) (uint64, error) {
		if len(data) == 0 {
			return 0, nil
		}
		stored, ok := shmalloc.AllocArray[byte](&root.Context, uint64(len(data)))
		if !ok {
			return 0, shmalloc.ErrNoMemory
		}
		copy(stored, data)
		return uint64(uintptr(unsafe.Pointer(unsafe.SliceData(stored))) - uintptr(unsafe.Pointer(root))), nil
	}
	root.FrameOffset, err = store(frame)
	if err != nil {
		return nil, err
	}
	root.FrameSize = uint64(len(frame))
	root.TagsOffset, err = store(tags)
	if err != nil {
		return nil, err
	}
	root.TagsSize = uint64(len(tags))
	targets := make([]byte, len(rules)*16)
	for idx, rule := range rules {
		word, count := uint64(2), uint64(0)
		for _, action := range rule.GetActions() {
			if action.GetKind() == aclpb.ActionKind_ACTION_KIND_COUNT {
				count++
				continue
			}
			word = uint64(action.GetKind()) + 1
			break
		}
		binary.LittleEndian.PutUint64(targets[idx*16:], word)
		binary.LittleEndian.PutUint64(targets[idx*16+8:], count)
	}
	root.TargetsOffset, err = store(targets)
	if err != nil {
		return nil, err
	}
	deviceRules := make([]classify.DeviceRule, len(rules))
	sources4, destinations4 := make([]classify.Net4Rule, len(rules)), make([]classify.Net4Rule, len(rules))
	sources6, destinations6 := make([]classify.Net6Rule, len(rules)), make([]classify.Net6Rule, len(rules))
	members := make([]bool, len(rules))
	has4, has6 := false, false
	for idx, rule := range rules {
		members[idx] = true
		has4 = has4 || len(rule.GetSources4()) != 0
		has6 = has6 || len(rule.GetSources6()) != 0
		unconditional := len(rule.GetSources4()) == 0 && len(rule.GetSources6()) == 0
		deviceRules[idx].Absent = !unconditional
		sources4[idx] = classify.Net4Rule{Prefixes: prefixes4(rule.GetSources4()), Absent: unconditional || len(rule.GetSources4()) == 0}
		destinations4[idx] = classify.Net4Rule{Prefixes: prefixes4(rule.GetDestinations4()), Absent: sources4[idx].Absent}
		sources6[idx] = classify.Net6Rule{Networks: networks6(rule.GetSources6()), Absent: unconditional || len(rule.GetSources6()) == 0}
		destinations6[idx] = classify.Net6Rule{Networks: networks6(rule.GetDestinations6()), Absent: sources6[idx].Absent}
	}
	device, err := classify.CompileDevice(deviceRules)
	if err != nil {
		return nil, err
	}
	if err := device.Commit(&root.Device, &root.Context, "device"); err != nil {
		return nil, err
	}
	if err := device.Stage().Decode(members, &root.Decode, &root.Context, "decode"); err != nil {
		return nil, err
	}
	if has4 {
		source4, err := classify.CompileNet4(sources4)
		if err != nil {
			return nil, err
		}
		destination4, err := classify.CompileNet4(destinations4)
		if err != nil {
			return nil, err
		}
		if err := source4.Commit(&root.Source4, &root.Context, "source4"); err != nil {
			return nil, err
		}
		if err := destination4.Commit(&root.Destination4, &root.Context, "destination4"); err != nil {
			return nil, err
		}
		if err := source4.Stage().JoinRules(destination4.Stage(), members, &root.Rules4, &root.Context, "rules4"); err != nil {
			return nil, err
		}
	}
	if has6 {
		source6, err := classify.CompileNet6(sources6, &root.Source6, &root.Context, "source6")
		if err != nil {
			return nil, err
		}
		destination6, err := classify.CompileNet6(destinations6, &root.Destination6, &root.Context, "destination6")
		if err != nil {
			return nil, err
		}
		if err := source6.Stage().JoinRules(destination6.Stage(), members, &root.Rules6, &root.Context, "rules6"); err != nil {
			return nil, err
		}
	}
	root.Complete = layout.RetainedPolicyComplete
	return &View{extent: extent, root: root}, nil
}

// Open verifies metadata of a completed trusted frozen graph without writes.
func Open(extent []byte, reference Ref, frame, tags []byte) (*View, error) {
	root, err := extentRoot(extent, reference)
	if err != nil {
		return nil, err
	}
	if root.Complete != layout.RetainedPolicyComplete || root.Identity != reference.Identity || root.Location != reference.Location || root.ExtentSize != uint64(len(extent)) {
		return nil, errInvalid
	}
	span := func(offset, size uint64) ([]byte, bool) {
		if size == 0 {
			return nil, offset == 0
		}
		if offset < uint64(unsafe.Sizeof(*root)) || offset > uint64(len(extent)) || size > uint64(len(extent))-offset {
			return nil, false
		}
		return extent[offset : offset+size], true
	}
	storedFrame, validFrame := span(root.FrameOffset, root.FrameSize)
	storedTags, validTags := span(root.TagsOffset, root.TagsSize)
	storedTargets, validTargets := span(root.TargetsOffset, uint64(root.RuleCount)*16)
	if !validFrame || !validTags || !validTargets || !bytes.Equal(frame, storedFrame) || !bytes.Equal(tags, storedTags) {
		return nil, errInvalid
	}
	overlaps := func(left, leftSize, right, rightSize uint64) bool {
		if leftSize == 0 || rightSize == 0 {
			return false
		}
		if left <= right {
			return right-left < leftSize
		}
		return left-right < rightSize
	}
	if overlaps(root.FrameOffset, uint64(len(storedFrame)), root.TagsOffset, uint64(len(storedTags))) ||
		overlaps(root.FrameOffset, uint64(len(storedFrame)), root.TargetsOffset, uint64(len(storedTargets))) ||
		overlaps(root.TagsOffset, uint64(len(storedTags)), root.TargetsOffset, uint64(len(storedTargets))) {
		return nil, errInvalid
	}
	return &View{extent: extent, root: root}, nil
}

// Lookup returns the earliest family or unconditional ordinal and its target.
func (m *View) Lookup(probe Probe) (Result, error) {
	if probe.Reader == nil || (probe.Family != 4 && probe.Family != 6) {
		return Result{}, errInvalid
	}
	request := helperproto.ClassifierProbe{
		Extent: helperproto.Range{Offset: probe.Reader.Offset(unsafe.Pointer(m.root)), Size: uint64(len(m.extent))},
		Left:   probe.Reader.Offset(unsafe.Pointer(&m.root.Device)), Table: probe.Reader.Offset(unsafe.Pointer(&m.root.Decode)),
	}
	ordinal, err := probe.Reader.ProbeClassifier(request)
	if err != nil {
		return Result{}, err
	}
	request.Kind, request.Source, request.Destination = probe.Family, probe.Source, probe.Destination
	if probe.Family == 4 {
		request.Left, request.Right, request.Table = probe.Reader.Offset(unsafe.Pointer(&m.root.Source4)), probe.Reader.Offset(unsafe.Pointer(&m.root.Destination4)), probe.Reader.Offset(unsafe.Pointer(&m.root.Rules4))
	} else {
		request.Left, request.Right, request.Table = probe.Reader.Offset(unsafe.Pointer(&m.root.Source6)), probe.Reader.Offset(unsafe.Pointer(&m.root.Destination6)), probe.Reader.Offset(unsafe.Pointer(&m.root.Rules6))
	}
	family := uint32(classify.InvalidRule)
	if (probe.Family == 4 && m.root.Rules4.VDim != 0) || (probe.Family == 6 && m.root.Rules6.VDim != 0) {
		family, err = probe.Reader.ProbeClassifier(request)
		if err != nil {
			return Result{}, err
		}
	}
	ordinal = min(ordinal, family)
	if ordinal == classify.InvalidRule {
		return Result{Ordinal: ordinal}, nil
	}
	if ordinal >= m.root.RuleCount {
		return Result{}, errInvalid
	}
	target := m.extent[m.root.TargetsOffset+uint64(ordinal)*16:]
	return Result{Ordinal: ordinal, Word: binary.LittleEndian.Uint64(target), Count: binary.LittleEndian.Uint64(target[8:])}, nil
}

func extentRoot(extent []byte, reference Ref) (*layout.RetainedPolicyFixture, error) {
	if reference.Identity == 0 || reference.Location == 0 || len(extent) < int(unsafe.Sizeof(layout.RetainedPolicyFixture{})) || uintptr(unsafe.Pointer(unsafe.SliceData(extent)))%unsafe.Alignof(layout.RetainedPolicyFixture{}) != 0 {
		return nil, errInvalid
	}
	return (*layout.RetainedPolicyFixture)(unsafe.Pointer(unsafe.SliceData(extent))), nil
}

func policyFrame(binding *pb.PolicyBinding) ([]byte, error) {
	content, err := binding.CanonicalContent()
	if err != nil {
		return nil, err
	}
	var frame []byte
	for _, part := range [][]byte{binding.GetSource(), binding.GetKey(), binding.GetRevision()} {
		if len(part) == 0 || len(part) > 256 {
			return nil, errInvalid
		}
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(part)))
		frame = append(frame, part...)
	}
	return append(frame, content...), nil
}

func prefixes4(networks []*commonpb.IPv4Network) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, network := range networks {
		var address [4]byte
		binary.BigEndian.PutUint32(address[:], network.GetAddr().GetAddr())
		prefixes = append(prefixes, netip.PrefixFrom(netip.AddrFrom4(address), bits.OnesCount32(network.GetMask().GetAddr())))
	}
	return prefixes
}

func networks6(networks []*commonpb.IPv6Network) []classify.Net6Network {
	var result []classify.Net6Network
	for _, network := range networks {
		var address, mask [16]byte
		binary.BigEndian.PutUint64(address[:], network.GetAddr().GetHi())
		binary.BigEndian.PutUint64(address[8:], network.GetAddr().GetLo())
		binary.BigEndian.PutUint64(mask[:], network.GetMask().GetHi())
		binary.BigEndian.PutUint64(mask[8:], network.GetMask().GetLo())
		result = append(result, classify.Net6Network{Addr: address, Mask: mask})
	}
	return result
}
