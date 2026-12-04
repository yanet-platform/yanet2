//go:build linux && (amd64 || arm64)

package classify

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Decode writes the rule map of the stage into a value line in shared
// memory, as classify_decode does.
//
// Every value of the stage maps to the first member rule whose group
// reaches it, or to InvalidRule. The line takes a child memory context
// of context named name; a failure leaves it zeroed.
func (m *Stage) Decode(members []bool, line *layout.Vline, context *layout.MemoryContext, name string) error {
	rules, err := m.ruleMap(members)
	if err != nil {
		return err
	}
	values, err := initVline(line, context, name, m.maxValue+1)
	if err != nil {
		*line = layout.Vline{}
		return err
	}
	copy(values, rules)
	return nil
}

// DecodeJoint decodes the rule map of the stage into the cells of its
// joint in place, as classify_decode_joint does: a lookup of the joint
// yields the rule directly, and a filter over it needs no line of its
// own.
//
// Every cell takes the rule of the class it holds: the first member rule
// whose group reaches that class, or InvalidRule. The joint must be the
// table of this stage, so every cell holds a class of it; one holding a
// value beyond them is refused as invalid and left as it was. The decode
// takes no shared memory.
func (m *Stage) DecodeJoint(members []bool, joint *layout.ValueTable) error {
	rules, err := m.ruleMap(members)
	if err != nil {
		return err
	}
	chunks := registry.Slice(joint.Values.Get(), uint64(joint.VDim))
	rows := make([][]uint32, len(chunks))
	for idx := range chunks {
		rows[idx] = registry.Slice(chunks[idx].Get(), uint64(joint.HDim))
		for _, class := range rows[idx] {
			if class >= uint32(len(rules)) {
				return fmt.Errorf("joint class %d of %d classes: %w", class, len(rules), ErrInvalidRule)
			}
		}
	}
	for _, row := range rows {
		for idx, class := range row {
			row[idx] = rules[class]
		}
	}
	return nil
}

// ruleMap returns the rule of every value of the stage: the first
// member rule whose group reaches it, or InvalidRule where none does.
//
// Members of another count of rules than the stage groups are refused
// as invalid.
func (m *Stage) ruleMap(members []bool) ([]uint32, error) {
	if len(members) != len(m.ruleGroups) {
		return nil, fmt.Errorf("%d members of %d rules: %w", len(members), len(m.ruleGroups), ErrInvalidRule)
	}
	rules := make([]uint32, m.maxValue+1)
	for idx := range rules {
		rules[idx] = InvalidRule
	}
	// A later member of a group finds every value of it taken.
	decoded := make([]bool, m.GroupCount())
	for rule, group := range m.ruleGroups {
		if !members[rule] || group == InvalidGroup || decoded[group] {
			continue
		}
		decoded[group] = true
		for _, value := range m.group(group) {
			if rules[value] == InvalidRule {
				rules[value] = uint32(rule)
			}
		}
	}
	return rules, nil
}

// FreeDecode releases the rule map a decode wrote and zeroes it, as
// vline_free does; it is safe on a zeroed line.
func FreeDecode(line *layout.Vline) {
	freeVline(line)
	*line = layout.Vline{}
}
