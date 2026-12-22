//go:build linux && (amd64 || arm64)

package classifytest

import (
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// ClassMap returns the stored row of every left value of a committed rule
// table, as the dataplane reads them: the first cells of its slice.
func ClassMap(table *layout.RuleTable) []uint32 {
	return sliceCells(&table.Cells)[:table.VDim]
}

// RuleTable returns the row of every left value of a committed rule
// table, as the dataplane reads it: the stored row its class map picks
// among the rows after the map.
func RuleTable(table *layout.RuleTable) [][]uint32 {
	cells := sliceCells(&table.Cells)
	stored := cellRows(cells[table.VDim:], table.ClassCount, table.HDim)
	rows := make([][]uint32, table.VDim)
	for row, number := range cells[:table.VDim] {
		rows[row] = stored[number]
	}
	return rows
}
