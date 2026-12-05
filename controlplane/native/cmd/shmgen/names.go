package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// sortedKeys returns the keys of a map in order, so that the output does
// not depend on map iteration.
func sortedKeys[V any](values map[string]V) []string {
	return slices.Sorted(maps.Keys(values))
}

// unique returns name, or name and the first free number from 2, and
// marks it used.
func unique(used map[string]bool, name string) string {
	candidate := name
	for idx := 2; used[candidate]; idx++ {
		candidate = fmt.Sprintf("%s%d", name, idx)
	}
	used[candidate] = true
	return candidate
}

// viewFieldName returns the Go name of a structure's field before it is
// made unique among the structure's fields: its name in Go case, and for
// an unnamed member its offset.
//
// The emitter names the fields of a view by it, and a frontend names the
// views of unnamed member types after the same fields, so both use it.
func viewFieldName(name string, offset int64) string {
	if field := camel(name); field != "" {
		return field
	}
	return fmt.Sprintf("Anonymous%d", offset)
}

// camel joins the parts of a C or Rust name split at underscores, each
// starting with an upper-case letter, and makes a name that starts with a
// digit an identifier.
func camel(name string) string {
	var builder strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		if part == "" {
			continue
		}
		builder.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	result := builder.String()
	if result != "" && result[0] >= '0' && result[0] <= '9' {
		result = "X" + result
	}
	return result
}

// unsignedValue returns an enumerator's value as an unsigned integer of
// size bytes.
//
// debug/dwarf reads every value as an int64: a 64-bit value with its top
// bit set comes back negative, and a narrower one may come back with its
// sign extended; both are the same bits.
func unsignedValue(value, size int64) (uint64, error) {
	bits := uint(size * 8)
	unsigned := uint64(value)
	if bits >= 64 {
		return unsigned, nil
	}
	if high := unsigned >> bits; high != 0 && high != 1<<(64-bits)-1 {
		return 0, fmt.Errorf("value %d does not fit %d bytes", value, size)
	}
	return unsigned & (1<<bits - 1), nil
}

// enumeratorStem returns an enumerator's name less the prefix, up to an
// underscore, it shares with its enumeration's name.
func enumeratorStem(enumName, enumerator string) string {
	prefix := enumName + "_"
	shared := 0
	for shared < len(prefix) && shared < len(enumerator) && prefix[shared] == enumerator[shared] {
		shared++
	}
	return enumerator[strings.LastIndexByte(enumerator[:shared], '_')+1:]
}

// integer returns the Go integer type of size bytes.
func integer(size int64, signed bool) string {
	name := fmt.Sprintf("int%d", size*8)
	if !signed {
		name = "u" + name
	}
	return name
}
