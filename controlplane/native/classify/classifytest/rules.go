//go:build linux && (amd64 || arm64)

package classifytest

import (
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// RuleTable returns the row of every left value of a committed rule
// table, as the dataplane reads it: the stored row its class map picks.
func RuleTable(table *layout.RuleTable) [][]uint32 {
	stored := sliceRows(&table.Rows, table.ClassCount, table.HDim)
	rows := make([][]uint32, table.VDim)
	for row, number := range Values(&table.ClassMap) {
		rows[row] = stored[number]
	}
	return rows
}
