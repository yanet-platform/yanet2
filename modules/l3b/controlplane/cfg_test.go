package l3b_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// Test_Config_AttachmentYAML verifies that flat attachment keys retain the
// module's defaults, overrides, and required instance selection.
func Test_Config_AttachmentYAML(t *testing.T) {
	cases := []struct {
		name       string
		document   string
		instance   uint32
		memoryPath string
		memory     datasize.ByteSize
		endpoint   string
		errorPath  string
		lineError  bool
	}{
		{
			name:       "explicit zero instance preserves defaults",
			document:   "instance_id: 0",
			memoryPath: "/dev/hugepages/yanet",
			memory:     64 * datasize.MB,
			endpoint:   "[::1]:0",
		},
		{
			name:       "flat keys override defaults",
			document:   "instance_id: 3\nmemory_path: /tmp/l3b\nmemory_requirements: 128MB\nendpoint: '[::1]:9000'",
			instance:   3,
			memoryPath: "/tmp/l3b",
			memory:     128 * datasize.MB,
			endpoint:   "[::1]:9000",
		},
		{name: "missing instance is rejected", document: "{}", errorPath: "instance_id"},
		{name: "empty memory path is rejected", document: "instance_id: 0\nmemory_path: ''", lineError: true},
		{name: "zero arena is rejected", document: "instance_id: 0\nmemory_requirements: 0", lineError: true},
		{name: "empty endpoint is rejected", document: "instance_id: 0\nendpoint: ''", lineError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := l3b.DefaultConfig()
			err := xcfg.Decode([]byte(tc.document), config)
			if tc.lineError {
				var lineError *xcfg.LineError
				require.ErrorAs(t, err, &lineError)
				return
			}
			if tc.errorPath != "" {
				var pathError *xcfg.PathError
				require.ErrorAs(t, err, &pathError)
				require.Equal(t, tc.errorPath, pathError.Path)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.instance, config.InstanceID.Unwrap())
			require.Equal(t, tc.memoryPath, config.MemoryPath.Unwrap())
			require.Equal(t, tc.memory, config.MemoryRequirements.Unwrap())
			require.Equal(t, tc.endpoint, config.Endpoint.Unwrap())
			config.Default()
			require.Equal(t, l3b.DefaultConfig(), config)
		})
	}
}

// Test_Config_PolicyYAML verifies that omitted and null duration settings
// default, and only in-range integer overrides are accepted.
func Test_Config_PolicyYAML(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yaml        string
		permit, wlc uint32
	}{
		{"omitted", "", 300000, 20},
		{"null policy", "policy: null\n", 300000, 20},
		{"null durations", "policy: {create_permit_lifetime_ms: null, wlc_recompute_interval_ms: null}\n", 300000, 20},
		{"minimum settings", "policy: {create_permit_lifetime_ms: 1, wlc_recompute_interval_ms: 10}\n", 1, 10},
		{"maximum settings", "policy: {create_permit_lifetime_ms: 4294967295, wlc_recompute_interval_ms: 20}\n", 4294967295, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := l3b.DefaultConfig()
			require.NoError(t, xcfg.Decode([]byte("instance_id: 0\n"+tc.yaml), cfg))
			permit, wlc := cfg.Policy.Milliseconds()
			require.Equal(t, tc.permit, permit)
			require.Equal(t, tc.wlc, wlc)
		})
	}
	for _, setting := range []string{
		"create_permit_lifetime_ms: 0", "create_permit_lifetime_ms: -1",
		"create_permit_lifetime_ms: 4294967296", "create_permit_lifetime_ms: 1.5",
		"create_permit_lifetime_ms: '1'", "wlc_recompute_interval_ms: 9",
		"wlc_recompute_interval_ms: 21", "wlc_recompute_interval_ms: 10.0",
	} {
		t.Run(setting, func(t *testing.T) {
			cfg := l3b.DefaultConfig()
			require.Error(t, xcfg.Decode([]byte("instance_id: 0\npolicy:\n  "+setting), cfg))
		})
	}
}
