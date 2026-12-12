package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModuleUpdateBase_Changed verifies that only a current, fully resolved
// replacement can be a no-op and that ordering and exact text are significant.
func Test_ModuleUpdateBase_Changed(t *testing.T) {
	first := &l3bpb.ObjectRef{Name: "Web", Incarnation: []byte{1}}
	second := &l3bpb.ObjectRef{Name: "web", Incarnation: []byte{2}}
	ordered := []*l3bpb.ObjectRef{first, second}
	current := map[string][]byte{"Web": {1}, "web": {2}}
	base := l3b.ModuleUpdateBase{
		Token: []byte("current"),
		Config: &l3bpb.ModuleConfig{
			Name:     "edge",
			Bindings: &l3bpb.BindingList{Members: ordered},
			Metadata: new(""),
		},
	}
	before := proto.CloneOf(base.Config)
	for _, tc := range []struct {
		name      string
		token     string
		members   []*l3bpb.ObjectRef
		inventory map[string][]byte
		metadata  *string
		changed   bool
		code      codes.Code
	}{
		{"empty equals omitted", "current", ordered, current, nil, false, codes.OK},
		{"order changed", "current", []*l3bpb.ObjectRef{second, first}, current, nil, true, codes.OK},
		{"explicit unlink", "current", nil, nil, nil, true, codes.OK},
		{"whitespace retained", "current", ordered, current, new(" "), true, codes.OK},
		{"stale equal replay", "old", ordered, current, nil, false, codes.Aborted},
		{"token before lookup", "old", ordered, nil, nil, false, codes.Aborted},
		{"duplicate before token", "old", []*l3bpb.ObjectRef{first, first}, nil, nil, false, codes.InvalidArgument},
		{"unavailable inventory", "current", ordered, nil, nil, false, codes.Unavailable},
		{"missing second target", "current", ordered, map[string][]byte{"Web": {1}}, nil, false, codes.NotFound},
		{"recreated target", "current", ordered, map[string][]byte{"Web": {3}}, nil, false, codes.Aborted},
		{"invalid incarnation", "current", ordered, map[string][]byte{"Web": nil}, nil, false, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bpb.UpdateModuleConfigRequest{
				ExpectedToken: []byte(tc.token),
				Config: &l3bpb.ModuleConfig{
					Name:     "edge",
					Bindings: &l3bpb.BindingList{Members: tc.members},
					Metadata: tc.metadata,
				},
			}
			changed, err := base.Changed(request, tc.inventory)
			require.Equal(t, tc.code, status.Code(err))
			require.Equal(t, tc.changed, changed)
			require.True(t, proto.Equal(before, base.Config))
		})
	}
}

// Test_ModuleUpdateBase_MetadataReset verifies that omission clears nonempty
// metadata even when the binding list remains empty.
func Test_ModuleUpdateBase_MetadataReset(t *testing.T) {
	base := l3b.ModuleUpdateBase{
		Token: []byte("current"),
		Config: &l3bpb.ModuleConfig{
			Name:     "edge",
			Bindings: &l3bpb.BindingList{},
			Metadata: new("previous"),
		},
	}
	request := &l3bpb.UpdateModuleConfigRequest{
		ExpectedToken: base.Token,
		Config:        &l3bpb.ModuleConfig{Name: "edge", Bindings: &l3bpb.BindingList{}},
	}
	changed, err := base.Changed(request, nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "previous", base.Config.GetMetadata())
}
