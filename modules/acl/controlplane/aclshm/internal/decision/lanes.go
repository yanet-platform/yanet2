//go:build linux && (amd64 || arm64)

package decision

import (
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const laneCount = int(layout.AclLaneCount)

// Lanes holds the four tables of an ACL family and the class numbers
// to fold into the input classifiers before publication.
//
// A service selects a row of destinations. Each entry in that row selects
// both an answer row and a lane. The lane maps the source to a column
// in the answer row. Equal columns agree on every winner in that lane.
type Lanes struct {
	Maps             [axes][]uint32
	ServiceWidth     uint32
	DestinationWidth uint32
	CodeWords        uint32
	Services         []uint32
	Destinations     []uint32
	Codes            []uint32
	Answers          []uint32
}

type laneTables struct {
	Lanes
	Remaining uint64
}

// CompileLanes replaces a paged graph with direct lookups.
//
// The protocol list includes every class reachable with a port pair.
// The available bytes bound the combined output before a dense table
// can use more heap than the agent could publish.
func (m *Graph) CompileLanes(portProtocols []uint32, available uint64) (*Lanes, error) {
	classes := m.Classes
	out := &laneTables{Remaining: available / uint64(wordBytes)}
	source := m.addressRows(sourceHigh, classes[Source])
	rows, err := source.BuildAnswers(int(classes[Source]), out)
	if err != nil {
		return nil, err
	}
	destination := m.addressRows(destinationHigh, classes[Destination])
	if err := destination.BuildDestinations(int(classes[Destination]), rows, source.Width, out); err != nil {
		return nil, err
	}
	if err := m.buildServices(portProtocols, out); err != nil {
		return nil, err
	}
	return &out.Lanes, nil
}

func (m *laneTables) Reserve(words uint64) error {
	if words > m.Remaining {
		return fmt.Errorf("need %d lane words with %d available: %w", words, m.Remaining, shmalloc.ErrNoMemory)
	}
	m.Remaining -= words
	return nil
}

// A group of answer rows shares a source partition. Its width is the
// number of source classes distinguishable by at least one of its rows.
type laneGroup struct {
	Rows   []int
	Width  int
	Cut    int
	Saving int
}

type laneBuilder struct {
	Widths laneWidths
	Prefix []int
	Suffix []int
}

func (m *laneBuilder) prefixes(rows []int) {
	m.Widths.Reset()
	for _, idx := range rows {
		m.Prefix[idx] = m.Widths.Refine(idx)
	}
}

func (m *laneBuilder) suffixes(rows []int) {
	m.Widths.Reset()
	for _, idx := range slices.Backward(rows) {
		m.Suffix[idx] = m.Widths.Refine(idx)
	}
}

// split scores each cut by the number of source columns it removes
// across both groups of answer rows.
func (m *laneBuilder) split(rows []int) laneGroup {
	width := m.Prefix[rows[len(rows)-1]]
	group := laneGroup{Rows: rows, Width: width}
	for cut := len(rows) - 1; cut > 0; cut-- {
		left, right := m.Prefix[rows[cut-1]], m.Suffix[rows[cut]]
		saving := len(rows)*width - cut*left - (len(rows)-cut)*right
		if saving > group.Saving {
			group.Saving, group.Cut = saving, cut
		}
	}
	return group
}

func (m *laneBuilder) Groups(rows []int) []laneGroup {
	m.prefixes(rows)
	m.suffixes(rows)
	groups := []laneGroup{m.split(rows)}
	for len(groups) < laneCount {
		best := 0
		for idx, group := range groups {
			if group.Saving > groups[best].Saving {
				best = idx
			}
		}
		parent := groups[best]
		if parent.Saving == 0 {
			break
		}
		// The left child inherits all prefix widths. The right
		// child inherits all suffix widths. Only scan from the cut.
		left, right := parent.Rows[:parent.Cut], parent.Rows[parent.Cut:]
		m.suffixes(left)
		m.prefixes(right)
		groups[best] = m.split(left)
		groups = append(groups, m.split(right))
	}
	return groups
}

// Find globally interchangeable sources and group rows with similar
// winner counts before scoring cuts.
func (m addressRows) groupRows(row []uint32) (partition, []laneGroup) {
	global := newPartition(len(row))
	rows := make([]int, m.Count())
	rank := make([]int, len(rows))
	common := make([]uint32, len(rows))
	counts := map[uint32]int{}
	for idx := range rows {
		m.Read(idx, row)
		global.Refine(row)
		common[idx] = mostFrequent(row, counts)
		rows[idx] = idx
		rank[idx] = bits.Len(uint(len(counts) - 1))
	}
	if len(rows) == 1 || len(global.First) == 1 {
		return global, []laneGroup{{Rows: rows, Width: len(global.First)}}
	}
	slices.SortStableFunc(rows, func(a, b int) int { return rank[a] - rank[b] })
	builder := laneBuilder{
		Widths: newLaneWidths(m, common, len(row), len(global.First)),
		Prefix: make([]int, len(rows)), Suffix: make([]int, len(rows)),
	}
	return global, builder.Groups(rows)
}

// BuildAnswers assigns stable source codes only for the chosen groups.
func (m addressRows) BuildAnswers(width int, out *laneTables) ([]uint32, error) {
	row := make([]uint32, width)
	global, groups := m.groupRows(row)
	out.Maps[Source] = global.Class
	if err := out.Allocate(len(global.First), groups); err != nil {
		return nil, err
	}

	local := newPartition(len(global.First))
	row = row[:len(global.First)]
	descriptors := make([]uint32, m.Count())
	base := 0
	for lane, group := range groups {
		local.Reset()
		for _, idx := range group.Rows {
			if len(local.First) == len(row) {
				break
			}
			m.Project(idx, global.First, row)
			local.Refine(row)
		}
		if len(local.First) != group.Width {
			return nil, fmt.Errorf("lane %d has %d columns, expected %d", lane, len(local.First), group.Width)
		}
		out.WriteCodes(lane, local.Class)
		columns := row[:group.Width]
		for column, representative := range local.First {
			columns[column] = global.First[representative]
		}
		for _, idx := range group.Rows {
			// Alignment leaves the low bits free for the lane number.
			descriptors[idx] = uint32(base | lane)
			m.Project(idx, columns, out.Answers[base:base+group.Width])
			base += alignedWidth(group.Width)
		}
	}
	return descriptors, nil
}

func alignedWidth(width int) int {
	return (width + laneCount - 1) &^ (laneCount - 1)
}

func (m *laneTables) Allocate(sources int, groups []laneGroup) error {
	words := laneCount / 2
	var answers uint64
	for _, group := range groups {
		if group.Width > math.MaxUint16+1 {
			words = laneCount
		}
		answers += uint64(len(group.Rows)) * uint64(alignedWidth(group.Width))
	}
	codes := uint64(sources) * uint64(words)
	if answers > math.MaxUint32 || codes > math.MaxUint32 {
		return fmt.Errorf("lane tables exceed 32-bit offsets: %d answers, %d code words", answers, codes)
	}
	if err := m.Reserve(codes + answers); err != nil {
		return err
	}
	m.CodeWords = uint32(words)
	m.Codes = make([]uint32, codes)
	m.Answers = make([]uint32, answers)
	return nil
}

func (m *laneTables) WriteCodes(lane int, classes []uint32) {
	for idx, class := range classes {
		if m.CodeWords == uint32(laneCount) {
			m.Codes[idx*laneCount+lane] = class
		} else {
			m.Codes[(idx*laneCount+lane)/2] |= class << (16 * (lane % 2))
		}
	}
}
