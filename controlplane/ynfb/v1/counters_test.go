package ynfb_test

import (
	"fmt"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_CountersByTagsRequest_Validate verifies that query and tag errors use
// their repeated field paths before shared-memory access is possible.
func Test_CountersByTagsRequest_Validate(t *testing.T) {
	tags := make([]*ynfb.CounterTagT, 17)
	for idx := range tags {
		tags[idx] = &ynfb.CounterTagT{Key: fmt.Sprintf("key%d", idx)}
	}
	cases := []struct {
		name    string
		request *ynfb.CountersByTagsRequestT
		message string
	}{
		{name: "nil request"},
		{name: "empty request", request: &ynfb.CountersByTagsRequestT{}},
		{
			name:    "pattern at byte limit",
			request: &ynfb.CountersByTagsRequestT{Query: []string{strings.Repeat("x", 512)}},
		},
		{
			name:    "pattern over byte limit",
			request: &ynfb.CountersByTagsRequestT{Query: []string{strings.Repeat("x", 513)}},
			message: "query[0] must not exceed 512 bytes",
		},
		{
			name:    "malformed glob after catch all",
			request: &ynfb.CountersByTagsRequestT{Query: []string{"*", "["}},
			message: "query[1]: syntax error in pattern",
		},
		{
			name:    "invalid UTF-8 in pattern",
			request: &ynfb.CountersByTagsRequestT{Query: []string{"\xff"}},
			message: "query[0] must be valid UTF-8",
		},
		{
			name:    "duplicate tag keys",
			request: &ynfb.CountersByTagsRequestT{Tags: []*ynfb.CounterTagT{{Key: "kind"}, {Key: "kind"}}},
			message: "tags[1]: key \"kind\" appears more than once",
		},
		{
			name:    "tags at limit",
			request: &ynfb.CountersByTagsRequestT{Tags: tags[:16]},
		},
		{
			name:    "tags over limit",
			request: &ynfb.CountersByTagsRequestT{Tags: tags},
			message: "tags carries 17 predicates, at most 16 are accepted",
		},
		{
			name: "query at limit",
			request: &ynfb.CountersByTagsRequestT{
				Query: make([]string, 64),
			},
		},
		{
			name: "query over limit",
			request: &ynfb.CountersByTagsRequestT{
				Query: make([]string, 65),
			},
			message: "query carries 65 patterns, at most 64 are accepted",
		},
		{
			name: "query contains NUL at repeated index",
			request: &ynfb.CountersByTagsRequestT{
				Query: []string{"counter_*", "rx\x00*"},
			},
			message: "query[1] must not contain NUL",
		},
		{
			name: "tag key contains NUL at repeated index",
			request: &ynfb.CountersByTagsRequestT{
				Tags: []*ynfb.CounterTagT{{Key: "device\x00name"}},
			},
			message: "tags[0]: key must not contain NUL",
		},
		{
			name: "tag value reaches buffer limit",
			request: &ynfb.CountersByTagsRequestT{
				Tags: []*ynfb.CounterTagT{{
					Value: strings.Repeat("v", ynfb.MaxCounterTagValueLen),
				}},
			},
			message: "tags[0]: value must be shorter than 80 bytes",
		},
		{
			name: "valid tag at usable limits",
			request: &ynfb.CountersByTagsRequestT{
				Tags: []*ynfb.CounterTagT{{
					Key:   strings.Repeat("k", ynfb.MaxCounterTagKeyLen-1),
					Value: strings.Repeat("v", ynfb.MaxCounterTagValueLen-1),
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.CountersByTagsRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsCountersByTagsRequest(builder.FinishedBytes(), 0)
			}
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_CounterTag_Validate verifies that key and value NUL and length rules
// are reported relative to the tag message.
func Test_CounterTag_Validate(t *testing.T) {
	cases := []struct {
		name    string
		tag     *ynfb.CounterTagT
		message string
	}{
		{name: "nil tag", tag: nil},
		{name: "empty tag", tag: &ynfb.CounterTagT{}},
		{
			name:    "invalid UTF-8 in key",
			tag:     &ynfb.CounterTagT{Key: "\xff"},
			message: "key must be valid UTF-8",
		},
		{
			name:    "invalid UTF-8 in value",
			tag:     &ynfb.CounterTagT{Value: "\xff"},
			message: "value must be valid UTF-8",
		},
		{
			name:    "key contains NUL",
			tag:     &ynfb.CounterTagT{Key: "kind\x00suffix"},
			message: "key must not contain NUL",
		},
		{
			name: "key reaches buffer limit",
			tag: &ynfb.CounterTagT{
				Key: strings.Repeat("k", ynfb.MaxCounterTagKeyLen),
			},
			message: "key must be shorter than 80 bytes",
		},
		{
			name:    "value contains NUL",
			tag:     &ynfb.CounterTagT{Value: "device\x00suffix"},
			message: "value must not contain NUL",
		},
		{
			name: "value reaches buffer limit",
			tag: &ynfb.CounterTagT{
				Value: strings.Repeat("v", ynfb.MaxCounterTagValueLen),
			},
			message: "value must be shorter than 80 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tag *ynfb.CounterTag
			if tc.tag != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.tag.Pack(builder))
				tag = ynfb.GetRootAsCounterTag(builder.FinishedBytes(), 0)
			}
			err := tag.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
