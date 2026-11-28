//go:build linux && (amd64 || arm64)

package classifytest

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// RuleTable returns the row of every left value of a committed rule
// table, as rule_table_get reads it: the stored row its class map picks.
func RuleTable(table *layout.RuleTable) [][]uint32 {
	pointers := unsafe.Slice(table.Rows.Get(), table.ClassCount)
	rows := make([][]uint32, table.VDim)
	for row, number := range Values(&table.ClassMap) {
		rows[row] = unsafe.Slice(pointers[number].Get(), table.HDim)
	}
	return rows
}
