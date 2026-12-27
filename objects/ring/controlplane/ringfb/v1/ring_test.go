package ringfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// Test_ValidateRingName verifies that errors identify the invalid field.
func Test_ValidateRingName(t *testing.T) {
	cases := []struct {
		name     string
		field    string
		ringName string
		message  string
	}{
		{name: "empty", field: "name", message: "name is required"},
		{name: "invalid UTF-8", field: "name", ringName: "\xff", message: "name must be valid UTF-8"},
		{name: "contains NUL", field: "name", ringName: "a\x00b", message: "name must not contain NUL"},
		{
			name:     "at byte limit",
			field:    "name",
			ringName: strings.Repeat("a", ringfb.MaxRingNameLen),
			message:  "name must be shorter than 80 bytes",
		},
		{name: "longest accepted", field: "name", ringName: strings.Repeat("a", ringfb.MaxRingNameLen-1)},
		{name: "caller's field", field: "ring_name", message: "ring_name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ringfb.ValidateRingName(tc.field, []byte(tc.ringName))
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_CreateRingRequest_Validate verifies that a capacity cannot truncate
// to a smaller ring and the batch stays within the writer's limits.
func Test_CreateRingRequest_Validate(t *testing.T) {
	cases := []struct {
		name     string
		ringName string
		capacity uint64
		batch    uint32
		message  string
	}{
		{name: "bad name", ringName: "a\x00b", capacity: 64, message: "name must not contain NUL"},
		{name: "zero capacity", capacity: 0, message: "capacity 0 must be at least 8"},
		{name: "below one record frame", capacity: 4, message: "capacity 4 must be at least 8"},
		{name: "not a power of two", capacity: 12, message: "capacity 12 must be a power of two"},
		{
			name:     "beyond 32 bits",
			capacity: 1 << 32,
			message:  "capacity 4294967296 exceeds the maximum representable value 4294967295",
		},
		{
			name:     "invalid request",
			ringName: "truncated",
			capacity: 1<<32 | 64,
			message:  "capacity 4294967360 exceeds the maximum representable value 4294967295",
		},
		{name: "exactly one record frame", capacity: 8},
		{name: "large power of two", capacity: 1 << 30},
		{name: "unset publish batch", capacity: 64, batch: 0},
		{name: "one record batch", capacity: 64, batch: 1},
		{name: "maximum publish batch", capacity: 64, batch: ringfb.MaxPublishBatch},
		{
			name:     "publish batch above maximum",
			capacity: 64,
			batch:    ringfb.MaxPublishBatch + 1,
			message:  "publish_batch 1025 must be at most 1024 records",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ringName := tc.ringName
			if ringName == "" {
				ringName = "ring0"
			}
			request := fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: ringName, Capacity: tc.capacity, PublishBatch: tc.batch,
			}))
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_CreateRingRequest_PublishBatchOrDefault verifies that an unset publish
// batch becomes the default and a set one is kept.
func Test_CreateRingRequest_PublishBatchOrDefault(t *testing.T) {
	unset := fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{}))
	explicit := fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{PublishBatch: 32}))
	require.Equal(t, uint32(ringfb.DefaultPublishBatch), unset.PublishBatchOrDefault())
	require.Equal(t, uint32(32), explicit.PublishBatchOrDefault())
}

// Test_ShowAndDeleteRequests_ValidateName verifies that show and delete apply
// the name rules to their name field.
func Test_ShowAndDeleteRequests_ValidateName(t *testing.T) {
	require.EqualError(t, fbtest.Receive(ringfb.NewShowRingRequest("a\x00b")).Validate(), "name must not contain NUL")
	require.EqualError(t, fbtest.Receive(ringfb.NewDeleteRingRequest("a\x00b")).Validate(), "name must not contain NUL")
}

// Test_ReadRecordsRequest_ValidateName verifies that reading a ring applies
// the name rules to its name field.
func Test_ReadRecordsRequest_ValidateName(t *testing.T) {
	require.EqualError(t, fbtest.Receive(ringfb.NewReadRecordsRequest("")).Validate(), "name is required")
	require.EqualError(t, fbtest.Receive(ringfb.NewReadRecordsRequest("a\x00b")).Validate(), "name must not contain NUL")
	require.NoError(t, fbtest.Receive(ringfb.NewReadRecordsRequest("captures")).Validate())
}
