package main

import (
	"debug/elf"
	"maps"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_Rust_Release verifies that the generated consumer delegates once
// per address before releasing the extension, even for nested arrays.
func Test_Rust_Release(t *testing.T) {
	binary := buildModuleFixture(t)
	file, err := elf.Open(binary)
	require.NoError(t, err)
	defer file.Close()
	arch := map[elf.Machine]string{elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64"}[file.Machine]
	const base = "yanet_sdk::layout::Table"
	const table = base + "<u64>"
	const other = base + "<i64>"
	opts := fixtureOptions(t, binary)
	opts.PackageName = "view"
	opts.ImportPath = "example.com/view"
	opts.Language = "rust"
	opts.Constants = []string{"yanet_sdk::layout::RESOURCES", "yanet_sdk::layout::GOOD"}
	opts.Bindings = map[string]bindingRequest{}
	require.NoError(t, addRelease(opts.Bindings, "left_type"))
	require.ErrorIs(t, addRelease(opts.Bindings, "left_type"), errInvalidRootName)
	require.NoError(t, addSuffix(opts.Bindings, "left_type=metadata,release"))
	require.NoError(t, addBinding(opts.Bindings, "Object", "left_type=Owned"))
	require.NoError(t, addBinding(opts.Bindings, "Object", "right_type=Manual"))
	require.NoError(t, addBinding(opts.Bindings, "Module", "first_type=Portable"))
	require.NoError(t, addBinding(opts.Bindings, "Module", "second_type=Borrowed"))
	require.NoError(t, addRelease(opts.Bindings, "first_type"))
	require.NoError(t, addSuffix(opts.Bindings, "first_type=capacity,plain"))
	require.ErrorIs(t, addSuffix(opts.Bindings, "second_type=other,unknown"), errInvalidRootName)
	opts.Externs = map[string]externView{
		objectHeader: {Package: nativeLayout, Name: "CpObject"},
		moduleHeader: {Package: nativeLayout, Name: "CpModule"},
		base:         {Package: nativeLayout, Name: "ValueTable"},
	}
	opts.Binders = map[string]externView{}
	const binder = "example.com/adapter:" + table + "=BindTable"
	require.NoError(t, addBinder(opts.Binders, binder))
	require.NoError(t, addBinder(opts.Binders, "example.com/adapter:"+other+"=BindOther"))
	require.ErrorIs(t, addBinder(opts.Binders, binder), errExternalPackage)
	require.ErrorIs(t, addBinder(opts.Binders, "invalid:Table=private"), errExternalPackage)
	require.NoError(t, run(opts, nil))
	view, err := os.ReadFile(opts.Output)
	require.NoError(t, err)
	checks, err := os.ReadFile(opts.TestOutput)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		change func(options)
		want   string
	}{
		{"missing delegate", func(input options) { delete(input.Binders, table) }, "m.Body.Tables"},
		{"generic delegate does not cover specialization", func(input options) {
			input.Binders[base] = input.Binders[other]
			delete(input.Binders, other)
		}, "m.Body.Other"},
		{"init import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/init", Name: "BindTable"}
		}, "example.com/init has no usable Go import name"},
		{"blank import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/_", Name: "BindTable"}
		}, "example.com/_ has no usable Go import name"},
		{"import shadows root", func(input options) {
			input.Binders[table] = externView{Package: "example.com/Owned", Name: "BindTable"}
		}, "generated name Owned"},
		{"context shadows import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/ctx", Name: "BindTable"}
		}, "shadows binder package"},
		{"receiver shadows import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/m", Name: "BindTable"}
		}, "shadows binder package"},
		{"entity shadows import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/entity", Name: "BindTable"}
		}, "shadows binder package"},
		{"loop shadows import", func(input options) {
			input.Binders[table] = externView{Package: "example.com/idx1", Name: "BindTable"}
		}, "shadows binder package"},
		{"unreached delegate", func(input options) { input.Binders["other::Table"] = input.Binders[table] }, "other::Table"},
		{"path delegate of a non-generic view", func(input options) { input.Binders[base] = input.Binders[table] }, "unused -bind for " + base},
		{"unbound", func(input options) { input.Bindings["absent"] = bindingRequest{Release: true} }, "-release absent"},
		{"missing mode", func(input options) {
			input.Bindings["left_type"] = bindingRequest{Root: "Owned", Suffix: "metadata", Release: true}
		}, "-suffix left_type"},
		{"mode without release", func(input options) {
			input.Bindings["right_type"] = bindingRequest{Root: "Manual", Suffix: "metadata", SuffixMode: "plain"}
		}, "-suffix right_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := opts
			bad.Bindings = maps.Clone(opts.Bindings)
			bad.Binders = maps.Clone(opts.Binders)
			tc.change(bad)
			require.ErrorContains(t, run(bad, nil), tc.want)
			for path, want := range map[string][]byte{opts.Output: view, opts.TestOutput: checks} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}

	// The fixture headers have three and five words. Record actual addresses
	// in the latter so a copied, repeated or omitted table cannot pass.
	header := fixtureOptions(t, binary)
	header.ImportPath = nativeLayout
	require.NoError(t, os.WriteFile(header.Output, []byte(`package layout
type CpModule [3]uint64
type CpObject struct { Entity CpEntity }
type CpEntity struct { MemoryContext MemoryContext }
type MemoryContext struct { Seen [4]*ValueTable; Count uint64 }
type ValueTable struct { Value uint64 }
`), 0o600))
	adapter := fixtureOptions(t, binary)
	adapter.PackageName = "adapter"
	adapter.ImportPath = "example.com/adapter"
	const binding = `package adapter
import "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/rust/layout"
type binding struct { table *layout.ValueTable; kind uint64 }
func BindTable(table *layout.ValueTable) binding { return binding{table, 1} }
func BindOther(table *layout.ValueTable) binding { return binding{table, 2} }
func (m binding) Release(ctx *layout.MemoryContext, entity *layout.CpEntity) {
	if &entity.MemoryContext != ctx {
		panic("a release of another entity")
	}
	m.table.Value = m.kind
	ctx.Seen[ctx.Count] = m.table
	ctx.Count++
}
`
	require.NoError(t, os.WriteFile(adapter.Output, []byte(binding), 0o600))
	const plain = `type capacity struct { sizes [4]uint32 }` + "\n"
	const suffix = `type metadata struct { Calls, Before uint64 }
func (m *metadata) Release(ctx *layout.MemoryContext) { m.Calls++; m.Before = ctx.Count }
`
	require.NoError(t, os.WriteFile(opts.Output, append(view, plain+suffix...), 0o600))
	checkRustViews(t, opts, `
func TestOwnership(t *testing.T) {
	var owned layout.Owned
	var simple layout.Portable
	simple.ReleaseResources()
	for _, other := range []any{new(layout.Manual), new(layout.Borrowed)} {
		if _, ok := other.(interface{ ReleaseResources() }); ok { t.Fatalf("unexpected owner: %T", other) }
	}
	owned.ReleaseResources()
	ctx := &owned.Header.Entity.MemoryContext
	if ctx.Count != 4 || owned.Suffix.Calls != 1 || owned.Suffix.Before != 4 { t.Fatal("wrong cleanup count or order") }
	for idx := range 2 {
		other := &owned.Body.Other[1-idx]
		first := &owned.Body.Tables[0][1-idx]
		if unsafe.Pointer(ctx.Seen[idx]) != unsafe.Pointer(other) || other.Value != 2 { t.Fatal("other table or binding") }
		if ctx.Seen[2+idx] != first || first.Value != 1 { t.Fatal("first table or binding") }
	}
}`, arch, header, adapter)
	for _, tc := range []struct {
		name, declarations, want string
		runtimeOnly              bool
	}{
		{"missing hook", plain + `type metadata struct{ Count uint64 }`, "Release undefined", false},
		{"discarded result", plain + `type metadata struct{ Count uint64 }
func (*metadata) Release(*layout.MemoryContext) error { return nil }`, "cannot use (*metadata).Release", false},
		{"value receiver", plain + strings.Replace(suffix, "*metadata", "metadata", 1), "must not copy its receiver", true},
		{"resource in plain array", `type capacity struct{ Extra [1]struct{ Storage shm.Slice[byte] } }
` + suffix, "Portable.Suffix.Extra[].Storage: external type", true},
	} {
		if tc.runtimeOnly && arch != runtime.GOARCH {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(opts.Output, append(view, tc.declarations...), 0o600))
			output, err := runRustViews(t, opts, "", arch, header, adapter)
			require.Error(t, err)
			require.Contains(t, string(output), tc.want)
		})
	}
	require.NoError(t, os.WriteFile(opts.Output, append(view, plain+suffix...), 0o600))
	wrong := strings.Replace(binding, "func BindTable(table *layout.ValueTable) binding { return binding{table, 1} }", "func BindTable(table *layout.CpObject) binding { return binding{} }", 1)
	returns := strings.Replace(binding, "Release(ctx *layout.MemoryContext, entity *layout.CpEntity) {", "Release(ctx *layout.MemoryContext, entity *layout.CpEntity) error {", 1)
	returns = strings.Replace(returns, "ctx.Count++", "ctx.Count++; return nil", 1)
	for _, tc := range []struct{ name, code, want string }{
		{"wrong binder input", wrong, "in argument to adapter.BindTable"},
		{"discarded adapter result", returns, "as func(*layout.MemoryContext, *layout.CpEntity)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(adapter.Output, []byte(tc.code), 0o600))
			output, err := runRustViews(t, opts, "", arch, header, adapter)
			require.Error(t, err)
			require.Contains(t, string(output), tc.want)
		})
	}
}

// Test_Rust_ReleaseWorkerRecords verifies that the generated release frees
// a PerWorker of records that own two runs and a component bound by
// the path of its generic view, a PerWorker of the component itself, bound
// by the exact binder of its instance in place of the path's, and a
// PerWorker of plain values, so the allocator's free size returns to its
// start.
func Test_Rust_ReleaseWorkerRecords(t *testing.T) {
	binary := buildModuleFixture(t, "--cfg", "wide_header")
	file, err := elf.Open(binary)
	require.NoError(t, err)
	defer file.Close()
	arch := map[elf.Machine]string{elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64"}[file.Machine]
	const component = "yanet_sdk::layout::slab::Storage"
	opts := fixtureOptions(t, binary)
	opts.PackageName = "view"
	opts.ImportPath = "example.com/view"
	opts.Language = "rust"
	opts.Constants = []string{"yanet_sdk::layout::WORKERS"}
	opts.Bindings = map[string]bindingRequest{}
	require.NoError(t, addBinding(opts.Bindings, "Object", "left_type=FleetObject"))
	require.NoError(t, addRelease(opts.Bindings, "left_type"))
	opts.Externs = map[string]externView{
		objectHeader: {Package: nativeLayout, Name: "CpObject"},
		component:    {Package: "example.com/slab", Name: "Storage"},
	}
	opts.Binders = map[string]externView{}
	require.NoError(t, addBinder(opts.Binders, "example.com/adapter:"+component+"=Bind"))
	require.NoError(t, addBinder(opts.Binders, "example.com/adapter:"+component+"<u32>=BindWords"))
	require.NoError(t, run(opts, nil))
	view, err := os.ReadFile(opts.Output)
	require.NoError(t, err)
	for _, pattern := range []string{
		`Flows\s+shm\.PerWorker\[Flow\]\n`,
		`Peers\s+slab\.Storage\[Peer\]\n`,
		`sdk\.FreeSlots\(ctx, &m\.Body\.Counts\)\n`,
		`sdk\.FreePerWorker\(ctx, &m\.Body\.Flows, func\(ctx \*layout\.MemoryContext, record \*Flow\) \{\n`,
		`entity := &m\.Header\.Entity\n`,
		`adapter\.Bind\(&record\.Peers\)\.Release\n`,
		`_ = sdk\.FreeVSlice\(ctx, entity, &record\.Keys\)\n`,
		`_ = sdk\.FreeVSlice\(ctx, entity, &record\.Order\)\n`,
		`sdk\.FreePerWorker\(ctx, &m\.Body\.Slabs, func\(ctx \*layout\.MemoryContext, record \*slab\.Storage\[uint32\]\) \{\n`,
		`adapter\.BindWords\(record\)\.Release\n`,
	} {
		require.Regexp(t, pattern, string(view))
	}

	// The header holds a real memory context, which the SDK's builders and
	// frees take.
	header := fixtureOptions(t, binary)
	header.ImportPath = nativeLayout
	require.NoError(t, os.WriteFile(header.Output, []byte(`package layout
import (
	"unsafe"

	native "github.com/yanet-platform/yanet2/controlplane/native/layout"
)
type MemoryContext = native.MemoryContext
type CpEntity = native.CpEntity
type CpObject struct {
	Entity native.CpEntity
	_      [256 - unsafe.Sizeof(native.CpEntity{})]byte
}
`), 0o600))
	slab := fixtureOptions(t, binary)
	slab.PackageName = "slab"
	slab.ImportPath = "example.com/slab"
	require.NoError(t, os.WriteFile(slab.Output, []byte(`package slab
import "github.com/yanet-platform/yanet2/controlplane/native/shm"
type Storage[E any] struct {
	Free  uint64
	Slots shm.VSlice[E]
}
`), 0o600))
	adapter := fixtureOptions(t, binary)
	adapter.PackageName = "adapter"
	adapter.ImportPath = "example.com/adapter"
	require.NoError(t, os.WriteFile(adapter.Output, []byte(`package adapter
import (
	"github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/rust/slab"
	native "github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)
type binding[E any] struct{ view *slab.Storage[E] }
func Bind[E any](view *slab.Storage[E]) binding[E] { return binding[E]{view} }
func BindWords(view *slab.Storage[uint32]) binding[uint32] { return binding[uint32]{view} }
func (m binding[E]) Release(ctx *native.MemoryContext, entity *native.CpEntity) {
	if err := sdk.FreeVSlice(ctx, entity, &m.view.Slots); err != nil {
		panic(err)
	}
}
`), 0o600))
	output, err := runRustViews(t, opts, `
import (
	"github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/rust/slab"
	native "github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

func TestWorkerRelease(t *testing.T) {
	type memory struct {
		Allocator native.BlockAllocator
		Object    layout.FleetObject
		Arena     [1 << 16]byte
	}
	m := new(memory)
	allocator, ctx := &m.Allocator, &m.Object.Header.Entity.MemoryContext
	shmalloc.Init(allocator)
	shmalloc.ContextInit(ctx, "fleet", allocator)
	shmalloc.PutArena(allocator, unsafe.Pointer(&m.Arena[0]), uintptr(len(m.Arena)))
	start := shmalloc.FreeSize(allocator)
	body := &m.Object.Body
	// The entity has no agent, so every run takes one block.
	entity := &m.Object.Header.Entity
	err := sdk.BuildPerWorker(ctx, &body.Flows, 2, func(worker uint64, record *layout.Flow) error {
		if err := sdk.BuildZeroedVSlice(ctx, entity, &record.Order, 8); err != nil {
			return err
		}
		if err := sdk.BuildZeroedVSlice(ctx, entity, &record.Keys, 5); err != nil {
			return err
		}
		return sdk.BuildZeroedVSlice(ctx, entity, &record.Peers.Slots, 8)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sdk.BuildZeroedSlots(ctx, &body.Counts, 2); err != nil {
		t.Fatal(err)
	}
	err = sdk.BuildPerWorker(ctx, &body.Slabs, 2, func(worker uint64, record *slab.Storage[uint32]) error {
		return sdk.BuildZeroedVSlice(ctx, entity, &record.Slots, 8)
	})
	if err != nil {
		t.Fatal(err)
	}
	if shmalloc.FreeSize(allocator) == start {
		t.Fatal("nothing built")
	}
	m.Object.ReleaseResources()
	if got := shmalloc.FreeSize(allocator); got != start {
		t.Fatalf("free size %d after release, want %d", got, start)
	}
	if body.Flows.Workers != 0 || body.Counts.Workers != 0 || body.Slabs.Workers != 0 {
		t.Fatal("released slots stay installed")
	}
}`, arch, header, slab, adapter)
	require.NoError(t, err, string(output))
	if arch == runtime.GOARCH {
		require.Contains(t, string(output), "--- PASS: TestWorkerRelease")
	}
}

// Test_Release_RejectsUnclassifiedStorage verifies that a flat container
// cannot hide another owner, even in an inactive alternative, and that a
// worker's record releases only what has an ownership rule.
func Test_Release_RejectsUnclassifiedStorage(t *testing.T) {
	child := &containerType{Name: "Slice", Element: &integerType{Size: 8}}
	row := &recordType{Fields: []storageField{{Name: "row", Type: child}}}
	variant := &taggedType{Variants: []variant{{Name: "Busy", Body: row}}}
	boxed := &recordType{Fields: []storageField{{Name: "boxed", Type: &containerType{Name: "Box", Element: &integerType{Size: 8}}}}}
	unbound := &recordType{Fields: []storageField{{Name: "table", Type: &externalType{Identity: "Unbound", Size: 8}}}}
	for _, tc := range []struct {
		name string
		typ  storageType
		path string
	}{
		{"region child", &containerType{Name: "PerWorkerSlice", Element: child}, "m.Body[]"},
		{"bound external element", &containerType{Name: "Slice", Element: &externalType{Identity: "Joint", Size: 8}}, "m.Body[]"},
		{"zero-sized slice element", &containerType{Name: "Slice", Element: &arrayType{Element: &integerType{Size: 1}}}, "zero-sized"},
		{"nested slice", &containerType{Name: "Slice", Element: row}, "m.Body[].Row"},
		{"inactive payload", &containerType{Name: "VSlice", Element: variant}, "m.Body[].Busy.Row"},
		{"inactive payload of a worker", &containerType{Name: "PerWorker", Element: variant}, "m.Body[].Busy.Row"},
		{"box in a worker's record", &containerType{Name: "PerWorker", Element: boxed}, "m.Body[].Boxed"},
		{"unbound view in a worker's record", &containerType{Name: "PerWorker", Element: unbound}, "m.Body[].Table"},
		{"untyped relative address", &relativePointer{}, "m.Body"},
		{"opaque union", &opaqueType{}, "m.Body"},
		{"single box", &containerType{Name: "Box"}, "m.Body"},
		{"packed table", &recordType{Fields: []storageField{{Name: "row", Offset: 1, Type: &containerType{
			Alignment: 8, Name: "Slice", Element: &integerType{Size: 8},
		}}}}, "m.Body.Row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emitter := releaseEmitter{
				Binders: map[string]externView{"Joint": {Package: "example.com/adapter", Name: "BindJoint"}},
				Imports: map[string]string{}, Used: map[string]bool{},
			}
			_, err := emitter.walk(tc.typ, place{Code: "m.Body", Path: "m.Body"}, false, 0)
			require.ErrorIs(t, err, errUnsupportedStorage)
			require.ErrorContains(t, err, tc.path)
		})
	}
}

// Test_Release_WorkerRecords verifies that a PerWorker of plain values
// frees its slots alone, and one of a record that owns storage, or of a
// descriptor, releases each worker's record through sdk.FreePerWorker, with
// a generic view bound by its path.
func Test_Release_WorkerRecords(t *testing.T) {
	element := &integerType{Size: 8}
	run := &containerType{Name: "VSlice", Element: element}
	view := &externalType{
		Identity: "adapter::Storage<u64>", Name: "Storage", Package: "example.com/adapter",
		Base: "adapter::Storage", Arguments: []storageType{element},
	}
	record := &recordType{Identity: "Record", Name: "Record", Fields: []storageField{
		{Name: "order", Type: run},
		{Name: "count", Offset: 32, Type: element},
		{Name: "rows", Offset: 40, Type: &arrayType{Count: 2, Element: view}},
	}}
	for _, tc := range []struct {
		name string
		typ  storageType
		want string
	}{
		{"plain values", &containerType{Name: "PerWorker", Element: element}, "sdk.FreeSlots(ctx, &m.Body)\n"},
		{"descriptors", &containerType{Name: "PerWorker", Element: run},
			"sdk.FreePerWorker(ctx, &m.Body, func(ctx *layout.MemoryContext, record *shm.VSlice[uint64]) {\n" +
				"_ = sdk.FreeVSlice(ctx, entity, record)\n})\n"},
		{"records", &containerType{Name: "PerWorker", Element: record},
			"sdk.FreePerWorker(ctx, &m.Body, func(ctx *layout.MemoryContext, record *Record) {\n" +
				"for idx0 := 1; idx0 >= 0; idx0-- {\n{\n" +
				"var release func(*layout.MemoryContext, *layout.CpEntity) = adapter.Bind(&record.Rows[idx0]).Release\nrelease(ctx, entity)\n}\n}\n" +
				"_ = sdk.FreeVSlice(ctx, entity, &record.Order)\n})\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			views, err := newGoEmitter(&typeGraph{}, "layout", "")
			require.NoError(t, err)
			emitter := releaseEmitter{
				Binders: map[string]externView{view.Base: {Package: "example.com/adapter", Name: "Bind"}},
				Imports: map[string]string{}, Used: map[string]bool{}, Spell: views.expression,
			}
			got, err := emitter.walk(tc.typ, place{Code: "m.Body", Path: "m.Body"}, false, 0)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	emitter := releaseEmitter{
		Binders: map[string]externView{view.Base: {Package: "example.com/record", Name: "Bind"}},
		Imports: map[string]string{}, Used: map[string]bool{},
	}
	_, err := emitter.walk(&containerType{Name: "PerWorker", Element: view}, place{Code: "m.Body", Path: "m.Body"}, false, 0)
	require.ErrorIs(t, err, errExternalPackage)
	require.ErrorContains(t, err, "shadows binder package example.com/record")
}
