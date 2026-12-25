package aclsnapshot

import (
	"bytes"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Equal compares validated snapshots independently of their physical layout.
//
// Order matters for rules, actions and match lists. Transport alternatives
// select a union of headers, so their order and repetitions do not matter.
func (m *Snapshot) Equal(other *Snapshot) bool {
	left, right := &m.root, &other.root
	if bytes.Equal(left.Table().Bytes, right.Table().Bytes) {
		return true
	}
	if !bytes.Equal(left.Name(), right.Name()) ||
		!bytes.Equal(left.FwtableNameV4(), right.FwtableNameV4()) ||
		!bytes.Equal(left.FwtableNameV6(), right.FwtableNameV6()) ||
		left.RulesLength() != right.RulesLength() {
		return false
	}
	var fields ruleFields
	var first, second aclfb.Rule
	var firstTransports, secondTransports []aclshm.Transport
	for idx := range left.RulesLength() {
		left.Rules(&first, idx)
		right.Rules(&second, idx)
		if !fields.Equal(&first, &second) {
			return false
		}
		if first.TransportsLength() == 0 || second.TransportsLength() == 0 {
			if first.TransportsLength() != second.TransportsLength() {
				return false
			}
			continue
		}
		var err error
		firstTransports, err = readTransports(&first, firstTransports, nil)
		if err != nil {
			return false
		}
		secondTransports, err = readTransports(&second, secondTransports, nil)
		if err != nil || !aclshm.EqualTransports(firstTransports, secondTransports) {
			return false
		}
	}
	return true
}

type ruleFields struct {
	action   aclfb.Action
	network4 commonfb.IPv4Network
	network6 commonfb.IPv6Network
	protocol filterfb.ProtoRange
	port     filterfb.PortRange
}

func (m *ruleFields) Equal(left, right *aclfb.Rule) bool {
	if left.Kind() != right.Kind() || !bytes.Equal(left.Counter(), right.Counter()) ||
		left.DevicesLength() != right.DevicesLength() {
		return false
	}
	var first, second filterfb.Fragment
	hasFirst := left.Fragment(&first) != nil
	hasSecond := right.Fragment(&second) != nil
	if hasFirst != hasSecond || (hasFirst && first.Kind() != second.Kind()) {
		return false
	}
	for idx := range left.DevicesLength() {
		var first, second filterfb.Device
		left.Devices(&first, idx)
		right.Devices(&second, idx)
		if !bytes.Equal(first.Name(), second.Name()) {
			return false
		}
	}
	return equalVector(&m.action, left.ActionsLength(), right.ActionsLength(), left.Actions, right.Actions, 4) &&
		equalVector(&m.network4, left.Sources4Length(), right.Sources4Length(), left.Sources4, right.Sources4, 8) &&
		equalVector(&m.network6, left.Sources6Length(), right.Sources6Length(), left.Sources6, right.Sources6, 32) &&
		equalVector(&m.network4, left.Destinations4Length(), right.Destinations4Length(), left.Destinations4, right.Destinations4, 8) &&
		equalVector(&m.network6, left.Destinations6Length(), right.Destinations6Length(), left.Destinations6, right.Destinations6, 32) &&
		equalVector(&m.protocol, left.ProtoRangesLength(), right.ProtoRangesLength(), left.ProtoRanges, right.ProtoRanges, 8) &&
		equalVector(&m.port, left.SrcPortRangesLength(), right.SrcPortRangesLength(), left.SrcPortRanges, right.SrcPortRanges, 8) &&
		equalVector(&m.port, left.DstPortRangesLength(), right.DstPortRangesLength(), left.DstPortRanges, right.DstPortRanges, 8)
}

// All these vectors contain fixed-width structs without padding or offsets.
// Compare their contents directly, even when only one writer shared a vector.
func equalVector[T interface{ Table() flatbuffers.Table }](
	element T, leftCount, rightCount int, left, right func(T, int) bool, width int,
) bool {
	if leftCount != rightCount {
		return false
	}
	if leftCount == 0 {
		return true
	}
	left(element, 0)
	first := element.Table()
	right(element, 0)
	second := element.Table()
	size := leftCount * width
	return bytes.Equal(
		first.Bytes[int(first.Pos):int(first.Pos)+size],
		second.Bytes[int(second.Pos):int(second.Pos)+size],
	)
}
