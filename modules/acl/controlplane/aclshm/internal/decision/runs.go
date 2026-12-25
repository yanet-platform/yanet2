//go:build linux && (amd64 || arm64)

package decision

import (
	"hash/maphash"
	"math/bits"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

const runWidth = int(layout.AclRunBlockSize)

// A block describes a sequence of values in the original table.
// The first run is implicit. Each set bit starts a subsequent run.
type runBlock struct {
	Offset  uint32
	Changes uint32
	Next    uint32
}

// appendRuns gathers one value per run in slot order.
func appendRuns(out, block []uint32, changes uint32) []uint32 {
	out = append(out, block[0])
	for changes != 0 {
		out = append(out, block[bits.TrailingZeros32(changes)])
		changes &= changes - 1
	}
	return out
}

// ShareRuns packs a lane table or returns it unchanged if packing saves
// no space.
//
// Each block stores a word offset and a mask of changes from the previous
// entry. Blocks with the same sequence of values share that sequence even
// when their run lengths differ. Compare sequences in the original table
// so an incompressible table needs only four scratch words per block.
func ShareRuns(values []uint32) []uint32 {
	count := (len(values) + runWidth - 1) / runWidth
	size := 2 * count
	if size >= len(values) {
		return values
	}

	blocks := make([]runBlock, count)
	heads := make([]uint32, count)
	seed := maphash.MakeSeed()
	var current, previous [runWidth]uint32
	for idx := range blocks {
		block := values[idx*runWidth : min((idx+1)*runWidth, len(values))]
		var changes uint32
		for slot := 1; slot < len(block); slot++ {
			if block[slot] != block[slot-1] {
				changes |= 1 << slot
			}
		}

		runs := appendRuns(current[:0], block, changes)
		bucket := maphash.Bytes(seed, bytesOf(runs)) % uint64(count)
		// Chains use one-based block numbers. Offset zero is reserved
		// for the first header and cannot name a sequence.
		offset := uint32(0)
		for id := heads[bucket]; id != 0; id = blocks[id-1].Next {
			other := &blocks[id-1]
			start := int(id-1) * runWidth
			if slices.Equal(runs, appendRuns(previous[:0], values[start:], other.Changes)) {
				offset = other.Offset
				break
			}
		}
		if offset == 0 {
			if size+len(runs) >= len(values) {
				return values
			}
			offset = uint32(size)
			size += len(runs)
			blocks[idx].Next = heads[bucket]
			heads[bucket] = uint32(idx + 1)
		}
		blocks[idx].Offset = offset
		blocks[idx].Changes = changes
	}

	// Offsets were assigned in order of first use. Emit each sequence
	// exactly once, directly after the headers.
	words := make([]uint32, 2*count, size)
	for idx, block := range blocks {
		words[2*idx] = block.Offset
		words[2*idx+1] = block.Changes
		if int(block.Offset) == len(words) {
			words = appendRuns(words, values[idx*runWidth:], block.Changes)
		}
	}
	return words
}
