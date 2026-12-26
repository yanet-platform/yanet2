//go:build linux && (amd64 || arm64)

package classify_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// net6Network returns the IPv6 network of a high half address and
// prefix length and a low half address and prefix length.
func net6Network(hi uint64, hiBits int, lo uint64, loBits int) classify.Net6Network {
	var network classify.Net6Network
	binary.BigEndian.PutUint64(network.Addr[:8], hi)
	binary.BigEndian.PutUint64(network.Addr[8:], lo)
	binary.BigEndian.PutUint64(network.Mask[:8], ^uint64(0)<<(64-hiBits))
	binary.BigEndian.PutUint64(network.Mask[8:], ^uint64(0)<<(64-loBits))
	return network
}

// randomNet6Rules returns count reproducible IPv6 network rules:
// prefixes, networks masking a high and a low prefix, networks nested in
// either half, hosts under a few shared high halves, which split the low
// half finely, unmasked addresses, networks without a mask, and absent,
// empty and repeated rules.
func randomNet6Rules(seed uint64, count int) []classify.Net6Rule {
	random := rand.New(rand.NewPCG(seed, seed^0x1b873593))
	type known struct {
		Hi, Lo         uint64
		HiBits, LoBits int
	}
	var networks []known
	bases := [3]uint64{random.Uint64(), random.Uint64(), random.Uint64()}
	network := func() classify.Net6Network {
		var created known
		switch shape := random.IntN(8); {
		case shape >= 6:
			created = known{Hi: bases[random.IntN(len(bases))], HiBits: 64, Lo: random.Uint64(), LoBits: 64 - random.IntN(4)*16}
		case len(networks) > 0 && shape < 2:
			parent := networks[random.IntN(len(networks))]
			created = parent
			if parent.HiBits < 64 && random.IntN(2) == 0 {
				created.HiBits = min(64, parent.HiBits+1+random.IntN(16))
				created.Hi = parent.Hi | random.Uint64()>>parent.HiBits
			} else {
				created.LoBits = min(64, parent.LoBits+1+random.IntN(32))
				created.Lo = parent.Lo | random.Uint64()>>parent.LoBits
			}
		case shape == 2:
			created = known{Hi: random.Uint64() & 0xffff_ff00_0000_0000, HiBits: 24 + random.IntN(32), Lo: random.Uint64(), LoBits: 1 + random.IntN(64)}
		default:
			length := 8 + random.IntN(121)
			created = known{Hi: random.Uint64() & 0xff00_ffff_ffff_ffff, HiBits: min(64, length), Lo: random.Uint64(), LoBits: max(0, length-64)}
		}
		created.Hi &= ^uint64(0) << (64 - created.HiBits)
		created.Lo &= ^uint64(0) << (64 - created.LoBits)
		networks = append(networks, created)
		hi, lo := created.Hi, created.Lo
		if random.IntN(4) == 0 {
			hi |= random.Uint64() >> created.HiBits
			lo |= random.Uint64() >> created.LoBits
		}
		return net6Network(hi, created.HiBits, lo, created.LoBits)
	}
	rules := make([]classify.Net6Rule, count)
	for idx := range rules {
		switch shape := random.IntN(20); {
		case shape == 0:
			rules[idx] = classify.Net6Rule{Absent: true}
		case shape == 1:
			rules[idx] = classify.Net6Rule{}
		case shape == 2:
			rules[idx] = classify.Net6Rule{Networks: []classify.Net6Network{network(), {}}}
		case shape < 6 && idx > 0:
			rules[idx] = rules[random.IntN(idx)]
		default:
			nets := make([]classify.Net6Network, 1+random.IntN(3))
			for netIdx := range nets {
				nets[netIdx] = network()
			}
			rules[idx] = classify.Net6Rule{Networks: nets}
		}
	}
	return rules
}

// requireNet6MatchesReference compiles and commits the rules into a
// memory laid out over block and requires the class the committed
// attribute gives every cross of the ends of the elementary intervals of
// both halves to reach, through the stage, exactly the rules matching
// the address.
func requireNet6MatchesReference(t *testing.T, block []byte, rules []classify.Net6Rule) *classify.Net6 {
	t.Helper()
	memory := layOut(block)
	attr := alloc[layout.ClassifyAttrNet6](memory)
	nets, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
	require.NoError(t, err)

	classes := classifytest.ReadNet6(attr)
	err = checkStage(
		nets.Stage(),
		classifytest.Net6Keys(rules),
		classes.Class,
		func(rule int, key classifytest.Net6Key) bool { return classifytest.Net6Matches(rules[rule], key) },
	)
	require.NoError(t, err)
	return nets
}

// Test_CompileNet6_MatchesReference verifies that every cross of the
// ends of the elementary intervals of both halves gets a class whose
// stage reaches exactly the rules matching the address, on memory a
// previous owner left dirty, so no cell may rely on zeroed memory.
func Test_CompileNet6_MatchesReference(t *testing.T) {
	for seed := range uint64(60) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 17))
			dirty := bytes.Repeat([]byte{0x5a}, memorySize)
			requireNet6MatchesReference(t, dirty, randomNet6Rules(seed, random.IntN(24)))
		})
	}
}

// Test_PrepareNet6_MergedClasses verifies that a merged lookup returns
// exactly the mapped original class, including gaps and overlapping masks.
func Test_PrepareNet6_MergedClasses(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rules := randomNet6Rules(seed, 24)
			memory := layOut(make([]byte, memorySize))
			original := alloc[layout.ClassifyAttrNet6](memory)
			merged := alloc[layout.ClassifyAttrNet6](memory)
			free := shmalloc.FreeSize(&memory.Allocator)
			compiled, err := classify.CompileNet6(rules, original, &memory.Entity, "original")
			require.NoError(t, err)
			pending, err := classify.PrepareNet6(rules, merged, &memory.Entity, "merged")
			require.NoError(t, err)
			require.Equal(t, compiled.Stage().MaxValue(), pending.Stage().MaxValue())
			outputs := make([]uint32, compiled.Stage().MaxValue()+1)
			for idx := range outputs {
				// A uniform row must retain its nonzero class even
				// when the entire join disappears.
				outputs[idx] = uint32(1 + idx%(1+int(seed%5)))
			}
			require.NoError(t, pending.Commit(outputs))

			before, after := classifytest.ReadNet6(original), classifytest.ReadNet6(merged)
			for _, key := range classifytest.Net6Keys(rules) {
				if want, got := outputs[before.Class(key)], after.Class(key); got != want {
					t.Fatalf("key %v: got class %d, want %d", key, got, want)
				}
			}
			if seed%5 == 0 {
				require.Zero(t, merged.Rows)
				require.Zero(t, merged.Columns)
				require.Zero(t, merged.PageCount)
				require.Zero(t, merged.Comb.Words.ElemLen)
			}
			classify.FreeNet6(merged)
			classify.FreeNet6(original)
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
		})
	}
}

// Test_PrepareNet6_ClassMap verifies that mapped classes fit in 30 bits
// and that a missing class is rejected before publication.
func Test_PrepareNet6_ClassMap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes []uint32
		invalid bool
	}{
		{name: "missing class", classes: []uint32{}, invalid: true},
		{name: "largest direct class", classes: []uint32{classify.Net6RowMark - 1}},
		{name: "row tag", classes: []uint32{classify.Net6RowMark}, invalid: true},
		{name: "leaf tag", classes: []uint32{layout.Net6Leaf}, invalid: true},
		{name: "child tag", classes: []uint32{layout.Net6Child}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := layOut(make([]byte, memorySize))
			attr := alloc[layout.ClassifyAttrNet6](memory)
			pending, err := classify.PrepareNet6(nil, attr, &memory.Entity, "net6")
			require.NoError(t, err)

			err = pending.Commit(tc.classes)
			if tc.invalid {
				require.ErrorIs(t, err, classify.ErrInvalidRule)
				requireZeroed(t, attr, "the attribute")
				return
			}
			require.NoError(t, err)
			defer classify.FreeNet6(attr)
			require.Equal(t, tc.classes[0], classifytest.ReadNet6(attr).Class(classifytest.Net6Key{}))
		})
	}
}

// Test_PrepareNet6_MergedRows verifies that duplicate and constant rows
// leave the page numbers of distinct rows intact when all columns survive.
func Test_PrepareNet6_MergedRows(t *testing.T) {
	rules := []classify.Net6Rule{
		{Networks: []classify.Net6Network{net6Network(1, 64, 1, 64)}},
		{Networks: []classify.Net6Network{net6Network(2, 64, 1, 64)}},
		{Networks: []classify.Net6Network{net6Network(3, 64, 1, 64)}},
		{Networks: []classify.Net6Network{net6Network(4, 64, 2, 64)}},
	}
	memory := layOut(make([]byte, memorySize))
	attr := alloc[layout.ClassifyAttrNet6](memory)
	pending, err := classify.PrepareNet6(rules, attr, &memory.Entity, "net6")
	require.NoError(t, err)
	stage := pending.Stage()
	outputs := make([]uint32, stage.MaxValue()+1)
	for idx, group := range stage.RuleGroups() {
		outputs[stage.Group(group)[0]] = []uint32{7, 7, 0, 1 << 16}[idx]
	}
	require.NoError(t, pending.Commit(outputs))
	defer classify.FreeNet6(attr)
	require.EqualValues(t, 2, attr.Rows)
	require.EqualValues(t, 3, attr.Columns)
	require.EqualValues(t, 2, attr.PageCount)
	classes := classifytest.ReadNet6(attr)
	for high, row := range [][3]uint32{{}, {0, 7, 0}, {0, 7, 0}, {}, {0, 0, 1 << 16}} {
		for low, want := range row {
			key := classifytest.Net6Key{Hi: uint64(high), Lo: uint64(low)}
			require.Equal(t, want, classes.Class(key), "address %v", key)
		}
	}
}

// Test_PrepareNet6_CommonColumns verifies that the low index preserves
// every distinction made by any row, even when the other rows agree.
func Test_PrepareNet6_CommonColumns(t *testing.T) {
	answers := [][4]uint32{
		{7, 7, 9, 9},
		{3, 3, 3, 5},
		{4, 4, 4, 4},
		{7, 7, 9, 9},
	}
	var rules []classify.Net6Rule
	for high, row := range answers {
		for column := range row {
			network := net6Network(uint64(high), 64, uint64(column)<<62, 2)
			rules = append(rules, classify.Net6Rule{Networks: []classify.Net6Network{network}})
		}
	}
	memory := layOut(make([]byte, memorySize))
	attr := alloc[layout.ClassifyAttrNet6](memory)
	pending, err := classify.PrepareNet6(rules, attr, &memory.Entity, "net6")
	require.NoError(t, err)
	stage := pending.Stage()
	outputs := make([]uint32, stage.MaxValue()+1)
	for idx, group := range stage.RuleGroups() {
		outputs[stage.Group(group)[0]] = answers[idx/4][idx%4]
	}
	require.NoError(t, pending.Commit(outputs))
	defer classify.FreeNet6(attr)

	require.EqualValues(t, 2, attr.Rows)
	require.EqualValues(t, 3, attr.Columns)
	classes := classifytest.ReadNet6(attr)
	for high, row := range answers {
		for column, want := range row {
			key := classifytest.Net6Key{Hi: uint64(high), Lo: uint64(column) << 62}
			require.Equal(t, want, classes.Class(key), "address %v", key)
		}
	}
}

// Test_PrepareNet6_MergedPages verifies that each pair of rows and
// columns becomes one representative, including the last partial page.
func Test_PrepareNet6_MergedPages(t *testing.T) {
	const count = 513
	rules := make([]classify.Net6Rule, 2*count)
	for idx := range rules {
		high := uint64(idx + 1)
		low := uint64(2*(idx/2) + 1)
		rules[idx].Networks = []classify.Net6Network{
			net6Network(high, 64, low, 64),
			net6Network(high, 64, low+1, 64),
		}
	}
	memory := layOut(make([]byte, memorySize))
	memory.SplitAt(4096)
	attr := alloc[layout.ClassifyAttrNet6](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	pending, err := classify.PrepareNet6(rules, attr, &memory.Entity, "net6")
	require.NoError(t, err)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
	stage := pending.Stage()
	outputs := make([]uint32, stage.MaxValue()+1)
	for idx, group := range stage.RuleGroups() {
		outputs[stage.Group(group)[0]] = uint32(idx/2 + 1)
	}
	require.NoError(t, pending.Commit(outputs))
	require.EqualValues(t, count, attr.Rows)
	require.EqualValues(t, count+1, attr.Columns)
	require.NotZero(t, attr.PageCount)

	classes := classifytest.ReadNet6(attr)
	for idx := range rules {
		high := uint64(idx + 1)
		for low := uint64(0); low <= 2*count; low++ {
			var want uint32
			if low > 0 && (high-1)/2 == (low-1)/2 {
				want = uint32(idx/2 + 1)
			}
			if got := classes.Class(classifytest.Net6Key{Hi: high, Lo: low}); got != want {
				t.Fatalf("address (%d, %d): got class %d, want %d", high, low, got, want)
			}
		}
	}
	classify.FreeNet6(attr)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}

// Test_CompileNet6_SparseRows verifies that a host per row fits in less
// space than the full table and leaves the other columns unmatched.
func Test_CompileNet6_SparseRows(t *testing.T) {
	rules := make([]classify.Net6Rule, 2048)
	for idx := range rules {
		host := uint64(idx + 1)
		rules[idx].Networks = []classify.Net6Network{net6Network(host, 64, host, 64)}
	}
	memory := layOut(make([]byte, memorySize))
	memory.SplitAt(4096)
	attr := alloc[layout.ClassifyAttrNet6](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	// The directory fits, but the distinct pages exceed this budget.
	release := nativetest.LeaveOnly(t, &memory.Allocator, 128<<10)
	_, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	requireZeroed(t, attr, "the attribute")
	release()
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))

	nets, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
	require.NoError(t, err)
	require.Greater(t, extentCount(&attr.Comb.Words), 1)
	require.NotZero(t, attr.PageCount)
	require.Zero(t, attr.WidePages)
	require.Zero(t, attr.WideClasses)

	stage := nets.Stage()
	classes := classifytest.ReadNet6(attr)
	miss := classes.Class(classifytest.Net6Key{})
	for idx, group := range stage.RuleGroups() {
		host := uint64(idx + 1)
		hit := classes.Class(classifytest.Net6Key{Hi: host, Lo: host})
		require.Equal(t, []uint32{hit}, stage.Group(group))
		require.NotEqual(t, miss, hit)
		require.Equal(t, miss, classes.Class(classifytest.Net6Key{Hi: host, Lo: host + 1}))
	}
	classify.FreeNet6(attr)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}

// Test_CompileNet6_WideClasses verifies that a class above 65535 reaches
// its own rule with either narrow or wide page numbers.
func Test_CompileNet6_WideClasses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rows      int
		widePages byte
	}{
		{name: "many classes per page", rows: 1},
		{name: "one class per page", rows: 1 << 16, widePages: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := make([]classify.Net6Rule, 1<<16)
			for idx := range rules {
				high := uint64(idx%tc.rows + 1)
				low := uint64(idx/tc.rows + 1)
				rules[idx].Networks = []classify.Net6Network{net6Network(high, 64, low, 64)}
			}
			// A different column in the extra row creates one more
			// page without introducing another class.
			rules[0].Networks = append(rules[0].Networks, net6Network(0, 64, 2, 64))
			memory := mapMemory(t, 128<<20)
			memory.SplitAt(4096)
			attr := alloc[layout.ClassifyAttrNet6](memory)
			free := shmalloc.FreeSize(&memory.Allocator)
			nets, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
			require.NoError(t, err)
			require.NotZero(t, attr.PageCount)
			require.Equal(t, tc.widePages, attr.WidePages)
			require.EqualValues(t, 1, attr.WideClasses)
			stage := nets.Stage()
			require.EqualValues(t, 1<<16, stage.MaxValue())
			classes := classifytest.ReadNet6(attr)
			for idx, group := range stage.RuleGroups() {
				key := classifytest.Net6Key{Hi: uint64(idx%tc.rows + 1), Lo: uint64(idx/tc.rows + 1)}
				got := classes.Class(key)
				if want := stage.Group(group); len(want) != 1 || got != want[0] {
					t.Fatalf("rule %d reaches %v, got %d", idx, want, got)
				}
			}
			classify.FreeNet6(attr)
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
		})
	}
}

// Test_CompileNet6_GroupsEqualListsByContent verifies that rules holding
// one network list and rules holding copies of it, unmasked addresses
// included, fall into one group.
func Test_CompileNet6_GroupsEqualListsByContent(t *testing.T) {
	shared := []classify.Net6Network{
		net6Network(0x2001_0db8_0000_0000, 32, 0, 0),
		net6Network(0x2001_0db8_0001_0000, 64, 0xff, 120-64),
	}
	copied := append([]classify.Net6Network{}, shared...)
	copied[0].Addr[15] = 1
	rules := []classify.Net6Rule{
		{Networks: shared},
		{Networks: copied},
		{Networks: shared},
		{Networks: shared[:1]},
		{Networks: copied[:1]},
	}
	nets := requireNet6MatchesReference(t, make([]byte, memorySize), rules)
	require.Equal(t, []uint32{0, 0, 0, 1, 1}, nets.Stage().RuleGroups())
}

// Test_CompileNet6_RefusesMaskHalvesThatAreNotPrefixes verifies that a
// network a half of whose mask is not a prefix is refused as an invalid
// rule before the compile allocates anything.
func Test_CompileNet6_RefusesMaskHalvesThatAreNotPrefixes(t *testing.T) {
	cases := []struct {
		name string
		// hole is the byte of the mask cleared in a /128 mask.
		hole int
	}{
		{name: "high half", hole: 2},
		{name: "low half", hole: 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			network := net6Network(0x2001_0db8_0000_0000, 64, 1, 64)
			network.Mask[tc.hole] = 0
			rules := []classify.Net6Rule{{Networks: []classify.Net6Network{net6Network(0x2001_0db8_0000_0000, 32, 0, 0)}}, {Networks: []classify.Net6Network{network}}}
			memory := layOut(make([]byte, memorySize))
			attr := alloc[layout.ClassifyAttrNet6](memory)
			free := shmalloc.FreeSize(&memory.Allocator)

			_, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
			require.ErrorIs(t, err, classify.ErrInvalidRule)
			requireZeroed(t, attr, "the attribute")
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
		})
	}
}

// Test_CompileNet6_ExhaustedLeavesAttributeZeroed verifies that an IPv6
// network compile refused any of its allocations fails as exhausted,
// leaves the attribute zeroed and gives the allocator back every byte it
// took.
func Test_CompileNet6_ExhaustedLeavesAttributeZeroed(t *testing.T) {
	host := net6Network(0x2001_0db8_0000_0000, 64, 1, 64)
	rules := []classify.Net6Rule{{Networks: []classify.Net6Network{host}}}
	compiled := layOut(make([]byte, memorySize))
	compiledAttr := alloc[layout.ClassifyAttrNet6](compiled)
	_, err := classify.CompileNet6(rules, compiledAttr, &compiled.Entity, "net6")
	require.NoError(t, err)
	context := unsafe.Sizeof(layout.MemoryContext{})
	// One host needs a single page and one directory entry.
	require.EqualValues(t, 1, compiledAttr.PageCount)
	cells := uintptr(compiledAttr.Comb.Words.ElemLen) * unsafe.Sizeof(uint32(0))
	extent := unsafe.Sizeof(layout.ShmVmapExtent{})
	hi := uintptr(compiledAttr.Hi.Words.ElemLen) * unsafe.Sizeof(uint32(0))
	lo := uintptr(compiledAttr.Lo.Words.ElemLen) * unsafe.Sizeof(uint32(0))
	// Each of the table and both indexes takes a context, a block and
	// an extent descriptor, in that order.
	requests := []uintptr{context, cells, extent, context, hi, extent, context, lo, extent}
	// The compile takes exactly these blocks, so each case below fails at
	// the request it names.
	exact := layOut(make([]byte, memorySize))
	exactAttr := alloc[layout.ClassifyAttrNet6](exact)
	nativetest.LeaveOnly(t, &exact.Allocator, requests...)
	_, err = classify.CompileNet6(rules, exactAttr, &exact.Entity, "net6")
	require.NoError(t, err, "the compile with every request kept")
	require.Zero(t, shmalloc.FreeSize(&exact.Allocator), "the blocks the compile left")
	cases := []struct {
		name string
		// failed is the index of the request the allocator refuses.
		failed int
	}{
		{name: "no room for the table's memory context", failed: 0},
		{name: "no room for the table's cells", failed: 1},
		{name: "no room for the high context", failed: 3},
		{name: "no room for the high index", failed: 4},
		{name: "no room for the low context", failed: 6},
		{name: "no room for the low index", failed: 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := layOut(make([]byte, memorySize))
			attr := alloc[layout.ClassifyAttrNet6](memory)
			nativetest.LeaveOnly(t, &memory.Allocator, requests[:tc.failed]...)
			free := shmalloc.FreeSize(&memory.Allocator)

			_, err := classify.CompileNet6(rules, attr, &memory.Entity, "net6")
			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireZeroed(t, attr, "the attribute")
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
			require.True(t, memory.Entity.MemoryContext.FirstChild.IsNil(), "the attribute's memory contexts are unlinked")
		})
	}
}

// FuzzCompileNet6 verifies that any IPv6 network ruleset compiles to
// classes whose stage reaches exactly the rules matching each address;
// every five bytes are one network, a high half top byte and length and
// a low half top byte and length, a zero first byte ending a rule.
func FuzzCompileNet6(f *testing.F) {
	f.Add([]byte{1, 0x2a, 32, 0, 0, 1, 0x2a, 48, 0, 0, 0, 0, 0, 0, 0, 1, 0x2a, 40, 0x10, 32})
	f.Add([]byte{1, 0x20, 64, 0x80, 1, 1, 0x20, 64, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		var rules []classify.Net6Rule
		var current classify.Net6Rule
		for ; len(data) >= 5; data = data[5:] {
			if data[0] == 0 {
				rules = append(rules, current)
				current = classify.Net6Rule{Absent: data[1]&1 == 1}
				continue
			}
			hi := uint64(data[1])<<56 | uint64(data[0])<<28
			lo := uint64(data[3])<<56 | uint64(data[0])<<20
			current.Networks = append(current.Networks, net6Network(hi, int(data[2]%65), lo, int(data[4]%65)))
		}
		rules = append(rules, current)
		requireNet6MatchesReference(t, make([]byte, memorySize), rules)
	})
}

// addr6 returns the bytes of an IPv6 address.
func addr6(text string) [16]byte {
	return netip.MustParseAddr(text).As16()
}

// key6 returns the halves of an IPv6 address.
func key6(addr [16]byte) classifytest.Net6Key {
	return classifytest.Net6Key{Hi: binary.BigEndian.Uint64(addr[:8]), Lo: binary.BigEndian.Uint64(addr[8:])}
}

// net6Filter is what the destination scenarios commit: the attribute
// and the rule map of its ruleset.
type net6Filter struct {
	Dst     layout.ClassifyAttrNet6
	RuleMap layout.Vline
}

// commitNet6Filter compiles the destination networks of the rules,
// decodes every rule and returns the rule an address resolves to through
// the committed lookups; the filter is freed at the end of the test,
// which requires every byte back.
func commitNet6Filter(t *testing.T, rules []classify.Net6Rule) func(destination [16]byte) uint32 {
	t.Helper()
	memory := layOut(make([]byte, memorySize))
	filter := alloc[net6Filter](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	nets, err := classify.CompileNet6(rules, &filter.Dst, &memory.Entity, "test_net6_dst")
	require.NoError(t, err)
	members := make([]bool, len(rules))
	for rule := range members {
		members[rule] = true
	}
	require.NoError(t, nets.Stage().Decode(members, &filter.RuleMap, &memory.Entity.MemoryContext, "rule_map"))
	t.Cleanup(func() {
		classify.FreeDecode(&filter.RuleMap)
		classify.FreeNet6(&filter.Dst)
		require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
	})

	classes := classifytest.ReadNet6(&filter.Dst)
	ruleMap := classifytest.Values(&filter.RuleMap)
	return func(destination [16]byte) uint32 {
		return ruleMap[classes.Class(key6(destination))]
	}
}

// Test_CompileNet6_MaskSplit verifies that a mask spanning both halves
// matches exactly the addresses inside its intervals, with the bytes
// each half leaves unmasked free.
func Test_CompileNet6_MaskSplit(t *testing.T) {
	base := addr6("2001:db8:1100:0:55::")
	classifyDestination := commitNet6Filter(t, []classify.Net6Rule{{Networks: []classify.Net6Network{net6Network(0x2001_0db8_1100_0000, 40, 0x0055_0000_0000_0000, 24)}}})

	insideHi, insideLo, outsideHi, outsideLo := base, base, base, base
	insideHi[5], insideHi[7] = 0xff, 0x99
	insideLo[11], insideLo[15] = 0xff, 0x77
	outsideHi[4] = 0x12
	outsideLo[9] = 0x56
	require.Equal(t, uint32(0), classifyDestination(base), "the same address")
	require.Equal(t, uint32(0), classifyDestination(insideHi), "the unmasked high half bytes")
	require.Equal(t, uint32(0), classifyDestination(insideLo), "the unmasked low half bytes")
	require.Equal(t, classify.InvalidRule, classifyDestination(outsideHi), "an address outside the high interval")
	require.Equal(t, classify.InvalidRule, classifyDestination(outsideLo), "an address outside the low interval")
}

// Test_CompileNet6_ManyClasses verifies that a broad prefix still covers
// the gaps between more specific networks across class blocks.
func Test_CompileNet6_ManyClasses(t *testing.T) {
	const count = 2048
	rules := make([]classify.Net6Rule, count+1)
	for idx := range count {
		rules[idx].Networks = []classify.Net6Network{net6Network(uint64(2*idx), 64, 0, 0)}
	}
	rules[count].Networks = []classify.Net6Network{net6Network(0, 48, 0, 0)}
	lookup := commitNet6Filter(t, rules)
	for idx := range count {
		require.Equal(t, uint32(idx), lookup(net6Network(uint64(2*idx), 64, 0, 0).Addr))
		require.Equal(t, uint32(count), lookup(net6Network(uint64(2*idx+1), 64, 0, 0).Addr))
	}
}

// Test_CompileNet6_SharedNetworks verifies that a network several rules
// share is grouped once and every address resolves to the first rule
// covering it.
func Test_CompileNet6_SharedNetworks(t *testing.T) {
	first := net6Network(0xbb00_0000_0000_0000, 8, 0, 0)
	second := net6Network(0xcc00_0000_0000_0000, 8, 0, 0)
	classifyDestination := commitNet6Filter(t, []classify.Net6Rule{
		{Networks: []classify.Net6Network{first}},
		{Networks: []classify.Net6Network{first, second}},
		{Networks: []classify.Net6Network{second}},
		{Networks: []classify.Net6Network{first}},
	})

	require.Equal(t, uint32(0), classifyDestination(addr6("bb00::")))
	require.Equal(t, uint32(1), classifyDestination(addr6("cc00::")))
	require.Equal(t, classify.InvalidRule, classifyDestination(addr6("dd00::")))
}

// Test_CompileNet6_NestedNetworks verifies that nested networks split
// the address space and a network without a mask closes it, the first
// matching rule winning.
func Test_CompileNet6_NestedNetworks(t *testing.T) {
	specific := addr6("2001:db8:1::")
	broad := addr6("2001:db8::")
	classifyDestination := commitNet6Filter(t, []classify.Net6Rule{
		{Networks: []classify.Net6Network{net6Network(0x2001_0db8_0001_0000, 48, 0, 0)}},
		{Networks: []classify.Net6Network{net6Network(0x2001_0db8_0000_0000, 32, 0, 0)}},
		{Networks: []classify.Net6Network{net6Network(0x2001_0db8_0000_0000, 0, 0, 0)}},
	})

	broadOnly := broad
	broadOnly[5] = 0x99
	require.Equal(t, uint32(0), classifyDestination(specific), "inside both networks")
	require.Equal(t, uint32(1), classifyDestination(broadOnly), "inside the broad network only")
	require.Equal(t, uint32(2), classifyDestination(addr6("dd00::")), "outside every masked network")
}

// net6PairFilter is what the source and destination scenario commits:
// both attributes, their joint and the rule map of the joint.
type net6PairFilter struct {
	Src     layout.ClassifyAttrNet6
	Dst     layout.ClassifyAttrNet6
	Joint   layout.ValueTable
	RuleMap layout.Vline
}

// Test_CompileNet6_SrcDst verifies that the source and destination
// attributes join into the classes of their pairs and an unmatched pair
// resolves to no rule.
func Test_CompileNet6_SrcDst(t *testing.T) {
	sources := []classify.Net6Network{net6Network(0xbb00_0000_0000_0000, 8, 0, 0), net6Network(0xcc00_0000_0000_0000, 8, 0, 0)}
	destinations := []classify.Net6Network{net6Network(0x1100_0000_0000_0000, 8, 0, 0), net6Network(0x2200_0000_0000_0000, 8, 0, 0)}
	sourceRules := []classify.Net6Rule{{Networks: sources[:1]}, {Networks: sources[:1]}, {Networks: sources[1:]}}
	destinationRules := []classify.Net6Rule{{Networks: destinations[:1]}, {Networks: destinations[1:]}, {Networks: destinations[:1]}}

	memory := layOut(make([]byte, memorySize))
	filter := alloc[net6PairFilter](memory)
	free := shmalloc.FreeSize(&memory.Allocator)
	source, err := classify.CompileNet6(sourceRules, &filter.Src, &memory.Entity, "test_net6_src")
	require.NoError(t, err)
	destination, err := classify.CompileNet6(destinationRules, &filter.Dst, &memory.Entity, "test_net6_dst")
	require.NoError(t, err)
	pair, err := source.Stage().Join(destination.Stage(), &filter.Joint, &memory.Entity, "joint")
	require.NoError(t, err)
	require.NoError(t, pair.Decode([]bool{true, true, true}, &filter.RuleMap, &memory.Entity.MemoryContext, "rule_map"))

	sourceClasses, destinationClasses := classifytest.ReadNet6(&filter.Src), classifytest.ReadNet6(&filter.Dst)
	joint, ruleMap := classifytest.Table(&filter.Joint), classifytest.Values(&filter.RuleMap)
	classifyBoth := func(source, dest string) uint32 {
		return ruleMap[joint[sourceClasses.Class(key6(addr6(source)))][destinationClasses.Class(key6(addr6(dest)))]]
	}
	require.Equal(t, uint32(0), classifyBoth("bb00::", "1100::"))
	require.Equal(t, uint32(1), classifyBoth("bb00::", "2200::"))
	require.Equal(t, uint32(2), classifyBoth("cc00::", "1100::"))
	require.Equal(t, classify.InvalidRule, classifyBoth("cc00::", "2200::"))

	classify.FreeDecode(&filter.RuleMap)
	classify.FreeJoin(&filter.Joint)
	classify.FreeNet6(&filter.Src)
	classify.FreeNet6(&filter.Dst)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
}

// Test_CompileNet6_FailedCompileZeroesAttr verifies that a compile
// refused its first allocation fails, frees nothing it did not allocate
// and leaves an attribute that held garbage zeroed.
func Test_CompileNet6_FailedCompileZeroesAttr(t *testing.T) {
	rules := []classify.Net6Rule{{Networks: []classify.Net6Network{net6Network(0x2000_0000_0000_0000, 16, 0, 8)}}}
	memory := layOut(make([]byte, memorySize))
	attr := alloc[layout.ClassifyAttrNet6](memory)
	garbage := unsafe.Slice((*byte)(unsafe.Pointer(attr)), unsafe.Sizeof(*attr))
	for idx := range garbage {
		garbage[idx] = 0x5a
	}
	nativetest.LeaveOnly(t, &memory.Allocator)
	free := shmalloc.FreeSize(&memory.Allocator)

	_, err := classify.CompileNet6(rules, attr, &memory.Entity, "failed_compile")
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	requireZeroed(t, attr, "the attribute")
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the allocator's free bytes")
	require.Zero(t, memory.Entity.MemoryContext.BfreeCount, "the frees of the context")
}
