package ynfb

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"path"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxCounterTagKeyLen includes the terminating NUL in the native key buffer.
const MaxCounterTagKeyLen = 80

// MaxCounterTagValueLen includes the terminating NUL in the native value buffer.
const MaxCounterTagValueLen = 80

const (
	maxQueryPatterns = 64
	maxPatternBytes  = 512
	maxCounterTags   = 16
)

func NewWorkerCountersRequest() *xgrpc.FlatBuffer[WorkerCountersRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&WorkerCountersRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[WorkerCountersRequest](builder)
}

// Validate rejects invalid patterns even after a catch-all.
func (m *CountersByTagsRequest) Validate() error {
	if m == nil {
		return nil
	}
	if count := m.QueryLength(); count > maxQueryPatterns {
		return fmt.Errorf(
			"query carries %d patterns, at most %d are accepted",
			count, maxQueryPatterns,
		)
	}
	for idx := range m.QueryLength() {
		pattern := m.Query(idx)
		if bytes.IndexByte(pattern, 0) != -1 {
			return fmt.Errorf("query[%d] must not contain NUL", idx)
		}
		if len(pattern) > maxPatternBytes {
			return fmt.Errorf("query[%d] must not exceed %d bytes", idx, maxPatternBytes)
		}
		if !utf8.Valid(pattern) {
			return fmt.Errorf("query[%d] must be valid UTF-8", idx)
		}
		if _, err := path.Match(string(pattern), ""); err != nil {
			return fmt.Errorf("query[%d]: %w", idx, err)
		}
	}

	if count := m.TagsLength(); count > maxCounterTags {
		return fmt.Errorf("tags carries %d predicates, at most %d are accepted", count, maxCounterTags)
	}
	var keys [maxCounterTags][]byte
	var tag CounterTag
	for idx := range m.TagsLength() {
		m.Tags(&tag, idx)
		if err := tag.Validate(); err != nil {
			return fmt.Errorf("tags[%d]: %w", idx, err)
		}
		key := tag.Key()
		for _, previous := range keys[:idx] {
			if bytes.Equal(previous, key) {
				return fmt.Errorf("tags[%d]: key %q appears more than once", idx, key)
			}
		}
		keys[idx] = key
	}
	return nil
}

// Validate checks that both tag fields fit their native buffers.
func (m *CounterTag) Validate() error {
	if m == nil {
		return nil
	}
	key, value := m.Key(), m.Value()
	if bytes.IndexByte(key, 0) != -1 {
		return errors.New("key must not contain NUL")
	}
	if bytes.IndexByte(value, 0) != -1 {
		return errors.New("value must not contain NUL")
	}
	if len(key) >= MaxCounterTagKeyLen {
		return fmt.Errorf("key must be shorter than %d bytes", MaxCounterTagKeyLen)
	}
	if len(value) >= MaxCounterTagValueLen {
		return fmt.Errorf("value must be shorter than %d bytes", MaxCounterTagValueLen)
	}
	if !utf8.Valid(key) {
		return errors.New("key must be valid UTF-8")
	}
	if !utf8.Valid(value) {
		return errors.New("value must be valid UTF-8")
	}
	return nil
}

func (m *WorkerCountersResponse) AllWorkers() iter.Seq[WorkerCounter] {
	return tables(m.WorkersLength(), m.Workers)
}

func (m *WorkerCounter) AllAssignments() iter.Seq[WorkerAssignment] {
	return tables(m.AssignmentsLength(), m.Assignments)
}
