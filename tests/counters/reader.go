package counters_test

/*
#cgo CFLAGS: -I${SRCDIR}/../..
#include "api/counter.h"
#include <stdlib.h>
*/
import "C"

import (
	"fmt"
	"slices"
	"strings"
	"unsafe"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

const (
	counterTagKeyLen   = C.COUNTER_TAG_KEY_LEN
	counterTagValueLen = C.COUNTER_TAG_VALUE_LEN
	counterNameLen     = C.COUNTER_NAME_LEN
)

// counterReader exercises the retained C API without merging its per-worker snapshots.
//
// Only these C allocation and query tests use it; functional tests read through zone.
type counterReader struct {
	instance *zone.Instance
}

func (m *counterReader) read(tags []zone.CounterTag, query []string) ([][]zone.CounterGroup, error) {
	cTags := make([]C.struct_counter_tag, len(tags))
	for idx, tag := range tags {
		if len(tag.Key) >= counterTagKeyLen || len(tag.Value) >= counterTagValueLen ||
			strings.ContainsRune(tag.Key, 0) || strings.ContainsRune(tag.Value, 0) {
			return nil, fmt.Errorf("%w: tag cannot fit the C fields", cerrors.InvalidArgument)
		}
		for pos := range len(tag.Key) {
			cTags[idx].key[pos] = C.char(tag.Key[pos])
		}
		for pos := range len(tag.Value) {
			cTags[idx].value[pos] = C.char(tag.Value[pos])
		}
	}
	patterns := make([]*C.char, len(query))
	for idx, pattern := range query {
		if strings.ContainsRune(pattern, 0) {
			return nil, fmt.Errorf("%w: pattern contains NUL", cerrors.InvalidArgument)
		}
		patterns[idx] = C.CString(pattern)
		defer C.free(unsafe.Pointer(patterns[idx]))
	}
	var compiled *C.struct_counter_query
	var cErr *C.yanet_error
	if len(patterns) != 0 {
		result := C.yanet_counter_query_compile(
			unsafe.SliceData(patterns),
			C.size_t(len(patterns)),
			&compiled,
			&cErr,
		)
		if result != C.YANET_COUNTER_QUERY_OK {
			err := cerrors.FromC(unsafe.Pointer(cErr))
			if result == C.YANET_COUNTER_QUERY_REJECTED {
				return nil, fmt.Errorf("%w: %w", cerrors.InvalidArgument, err)
			}
			return nil, fmt.Errorf("compile C counter query: %w", err)
		}
		defer C.yanet_counter_query_free(compiled)
	}
	sets := C.yanet_get_counters_by_tags_per_worker(
		(*C.struct_dp_config)(unsafe.Pointer(m.instance.Dp)),
		unsafe.SliceData(cTags),
		C.size_t(len(tags)),
		compiled,
		&cErr,
	)
	if sets == nil {
		return nil, fmt.Errorf("C counter API: %w", cerrors.FromC(unsafe.Pointer(cErr)))
	}
	defer C.yanet_counter_worker_set_list_free(sets)
	workers := make([][]zone.CounterGroup, sets.worker_count)
	for worker := range workers {
		set := C.yanet_get_counter_worker_set(sets, C.uint64_t(worker))
		groups := make([]zone.CounterGroup, set.groups.group_count)
		for idx := range groups {
			group := C.yanet_get_counter_group(set.groups, C.uint64_t(idx))
			groups[idx].Tags = make([]zone.CounterTag, group.tag_count)
			for pos, tag := range unsafe.Slice(group.tags, group.tag_count) {
				groups[idx].Tags[pos] = zone.CounterTag{
					Key:   C.GoString(&tag.key[0]),
					Value: C.GoString(&tag.value[0]),
				}
			}
			groups[idx].Counters = make([]zone.Counter, group.count)
			for pos, counter := range unsafe.Slice(group.counters, group.count) {
				values := unsafe.Slice((*uint64)(unsafe.Pointer(counter.values)), counter.size)
				groups[idx].Counters[pos] = zone.Counter{
					Name:   C.GoString(&counter.name[0]),
					Values: [][]uint64{slices.Clone(values)},
				}
			}
		}
		workers[worker] = groups
	}
	return workers, nil
}
