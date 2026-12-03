//go:build linux && (amd64 || arm64)

package classify_test

import (
	"fmt"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// referenceJoint is a join as the reference builds it: the class of
// every cell, the pair of every rule, the classes of every pair,
// ascending, and the largest class.
type referenceJoint struct {
	Table      [][]uint32
	RuleGroups []uint32
	Groups     [][]uint32
	MaxValue   uint32
}

// joinReference joins two stages cell by cell.
//
// A rule with a group on both sides belongs to the pair of its groups,
// pairs numbered by first appearance over the rules. A cell's class is
// the set of pairs covering it, numbered by first appearance in
// row-major order, and the joint lists every pair's classes ascending.
func joinReference(left, right *classify.Stage) referenceJoint {
	type pair struct {
		Left  uint32
		Right uint32
	}
	leftGroups, rightGroups := left.RuleGroups(), right.RuleGroups()
	numbers := map[pair]uint32{}
	var pairs []pair
	joint := referenceJoint{RuleGroups: make([]uint32, len(leftGroups))}
	for rule := range joint.RuleGroups {
		groups := pair{Left: leftGroups[rule], Right: rightGroups[rule]}
		if groups.Left == classify.InvalidGroup || groups.Right == classify.InvalidGroup {
			joint.RuleGroups[rule] = classify.InvalidGroup
			continue
		}
		number, ok := numbers[groups]
		if !ok {
			number = uint32(len(pairs))
			numbers[groups] = number
			pairs = append(pairs, groups)
		}
		joint.RuleGroups[rule] = number
	}

	leftReaches, rightReaches := reaches(left), reaches(right)
	classOf := map[string]uint32{}
	// covering holds the pairs covering every class.
	var covering [][]uint32
	joint.Table = make([][]uint32, left.MaxValue()+1)
	for row := range joint.Table {
		joint.Table[row] = make([]uint32, right.MaxValue()+1)
		for column := range joint.Table[row] {
			var set []uint32
			for number, groups := range pairs {
				if leftReaches[groups.Left][row] && rightReaches[groups.Right][column] {
					set = append(set, uint32(number))
				}
			}
			key := fmt.Sprint(set)
			class, ok := classOf[key]
			if !ok {
				class = uint32(len(covering))
				classOf[key] = class
				covering = append(covering, set)
			}
			joint.Table[row][column] = class
		}
	}

	joint.MaxValue = uint32(len(covering) - 1)
	joint.Groups = make([][]uint32, len(pairs))
	for number := range pairs {
		joint.Groups[number] = []uint32{}
		for class, set := range covering {
			if slices.Contains(set, uint32(number)) {
				joint.Groups[number] = append(joint.Groups[number], uint32(class))
			}
		}
	}
	return joint
}

// stageGroups returns the values of every group of a stage.
func stageGroups(stage *classify.Stage) [][]uint32 {
	groups := make([][]uint32, stage.GroupCount())
	for group := range groups {
		groups[group] = stage.Group(uint32(group))
	}
	return groups
}

// checkStage returns an error naming the first key and rule for which
// the stage, reaching the class the artefact gives the key, disagrees
// with the reference on whether the rule matches.
//
// A compile is right when, for every key that starts or ends one of the
// elementary intervals its rules cut the domain into, its stage reaches
// the class the committed artefact gives the key from exactly the rules
// the reference matches; the first match of any subset of rules follows.
func checkStage[K any](stage *classify.Stage, keys []K, classOf func(key K) uint32, matches func(rule int, key K) bool) error {
	groupReaches := reaches(stage)
	for _, key := range keys {
		class := classOf(key)
		for rule, group := range stage.RuleGroups() {
			reached := group != classify.InvalidGroup && class <= stage.MaxValue() && groupReaches[group][class]
			if want := matches(rule, key); reached != want {
				return fmt.Errorf("key %#v of class %d: rule %d matches %t through the stage, want %t", key, class, rule, reached, want)
			}
		}
	}
	return nil
}

// ruleTableReference returns the first member rule of every cell of two
// stages, rows the left stage's values and columns the right one's, or
// the invalid rule where no member rule reaches both, and the stored row
// of every left value.
//
// Rows are numbered by first appearance of their cells, except that the
// rows no member rule reaches share one numbered anew where the first of
// them appears, as classify_join_rules stores it without looking for an
// equal one.
func ruleTableReference(left, right *classify.Stage, members []bool) ([][]uint32, []uint32) {
	leftGroups, rightGroups := left.RuleGroups(), right.RuleGroups()
	leftReaches, rightReaches := reaches(left), reaches(right)
	cells := make([][]uint32, left.MaxValue()+1)
	classMap := make([]uint32, len(cells))
	numbers := map[string]uint32{}
	stored := uint32(0)
	uncovered := ^uint32(0)
	for row := range cells {
		covered := false
		cells[row] = slices.Repeat([]uint32{classify.InvalidRule}, int(right.MaxValue())+1)
		for rule, member := range slices.Backward(members) {
			leftGroup, rightGroup := leftGroups[rule], rightGroups[rule]
			if !member || leftGroup == classify.InvalidGroup || rightGroup == classify.InvalidGroup || !leftReaches[leftGroup][row] {
				continue
			}
			covered = true
			for column := range cells[row] {
				if rightReaches[rightGroup][column] {
					cells[row][column] = uint32(rule)
				}
			}
		}
		if !covered && uncovered != ^uint32(0) {
			classMap[row] = uncovered
			continue
		}
		key := fmt.Sprint(cells[row])
		number, ok := numbers[key]
		if !ok || !covered {
			number = stored
			stored++
			if !ok {
				numbers[key] = number
			}
		}
		if !covered {
			uncovered = number
		}
		classMap[row] = number
	}
	return cells, classMap
}

// reaches returns, per group of a stage, which values it reaches.
func reaches(stage *classify.Stage) [][]bool {
	reached := make([][]bool, stage.GroupCount())
	for group := range reached {
		reached[group] = make([]bool, stage.MaxValue()+1)
		for _, value := range stage.Group(uint32(group)) {
			reached[group][value] = true
		}
	}
	return reached
}
