package l3b_test

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModuleUpdateBase_Changed verifies that only a current, fully resolved
// replacement can be a no-op and that ordering and exact text are significant.
func Test_ModuleUpdateBase_Changed(t *testing.T) {
	ctx := t.Context()
	dp, _, publisher := sessionGatewayWithPublisher(t)
	service := func(name string) *l3bpb.ServiceBinding {
		t.Helper()
		permit, err := publisher.PrepareCreate(ctx, &l3bpb.PrepareCreateRequest{Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: name})
		require.NoError(t, err)
		created, err := publisher.CreateService(ctx, &l3bpb.CreateServiceRequest{
			Name: name, Permit: permit.Permit, PolicyRef: &l3bpb.PolicyRef{Source: "test", Key: "allow"},
		})
		require.NoError(t, err)
		ref := &l3bpb.ObjectRef{Name: name, Incarnation: created.Accepted.Incarnation}
		list, err := publisher.ListVirtualServices(ctx, &l3bpb.ListVirtualServicesRequest{Parent: ref})
		require.NoError(t, err)
		return &l3bpb.ServiceBinding{Service: ref, MembershipRevision: list.Page.MembershipRevision}
	}
	first, second := service("Web"), service("web")
	ordered := []*l3bpb.ServiceBinding{first, second}
	missing, recreated, stale := proto.CloneOf(second), proto.CloneOf(first), proto.CloneOf(second)
	missing.Service.Name = "gone"
	recreated.Service.Incarnation = second.Service.Incarnation
	stale.MembershipRevision = []byte("old")
	base := &l3bpb.ModuleConfig{Name: "edge", Services: l3bpb.NewServiceList(ordered), Metadata: new("")}
	before := proto.CloneOf(base)
	current := createUpdateBase(t, publisher, base)
	for _, tc := range []struct {
		name     string
		oldToken bool
		members  []*l3bpb.ServiceBinding
		metadata *string
		changed  bool
		code     codes.Code
	}{
		{"empty equals omitted", false, ordered, nil, false, codes.OK},
		{"order changed", false, []*l3bpb.ServiceBinding{second, first}, nil, true, codes.OK},
		{"explicit unlink", false, nil, nil, true, codes.OK},
		{"whitespace retained", false, ordered, new(" "), true, codes.OK},
		{"stale equal replay", true, ordered, nil, false, codes.Aborted},
		{"token before lookup", true, ordered, nil, false, codes.Aborted},
		{"duplicate before token", true, []*l3bpb.ServiceBinding{first, first}, nil, false, codes.InvalidArgument},
		{"unavailable inventory", false, ordered, nil, false, codes.Unavailable},
		{"missing second target", false, []*l3bpb.ServiceBinding{first, missing}, nil, false, codes.NotFound},
		{"recreated target", false, []*l3bpb.ServiceBinding{recreated}, nil, false, codes.Aborted},
		{"invalid incarnation", false, ordered, nil, false, codes.Unavailable},
		{"stale membership", false, []*l3bpb.ServiceBinding{first, stale}, nil, false, codes.Aborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bpb.UpdateModuleConfigRequest{
				ExpectedToken: current.Token,
				Config:        &l3bpb.ModuleConfig{Name: base.Name, Services: l3bpb.NewServiceList(tc.members), Metadata: tc.metadata},
			}
			if tc.oldToken {
				request.ExpectedToken = []byte("old")
			}
			update := func() (*l3bpb.UpdateModuleConfigResponse, error) {
				switch tc.name {
				case "unavailable inventory", "token before lookup", "invalid incarnation":
					g, err := dp.Instance().Pin()
					require.NoError(t, err)
					defer g.Release()
					for _, entry := range g.Objects() {
						if strings.HasPrefix(entry.Name, "group-") {
							record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(g.LookupObject(entry.Type, entry.Name)))
							field := &record.MutationToken
							if tc.name == "invalid incarnation" {
								field = &record.Incarnation
							}
							saved := *field
							defer func() { *field = saved }()
							*field = [32]byte{}
							break
						}
					}
				}
				return publisher.UpdateModuleConfig(ctx, request)
			}
			reply, err := update()
			require.Equal(t, tc.code, status.Code(err))
			stored, err := publisher.GetModuleConfig(ctx, &l3bpb.GetModuleConfigRequest{Name: base.Name})
			require.NoError(t, err)
			changed := !bytes.Equal(current.Token, stored.Page.Accepted.Token)
			require.Equal(t, tc.changed, changed)
			require.True(t, proto.Equal(before, base))
			want := base
			if tc.code == codes.OK {
				require.True(t, proto.Equal(reply.Accepted, stored.Page.Accepted))
				want = request.Config
			} else {
				require.Nil(t, reply)
			}
			checkUpdateBody(t, want, stored.Page)
			if changed {
				reset, err := publisher.UpdateModuleConfig(ctx, &l3bpb.UpdateModuleConfigRequest{Config: base, ExpectedToken: reply.Accepted.Token})
				require.NoError(t, err)
				current = reset.Accepted
			}
		})
	}
}

// Test_ModuleUpdateBase_MetadataReset verifies that omission clears nonempty
// metadata even when the binding list remains empty.
func Test_ModuleUpdateBase_MetadataReset(t *testing.T) {
	ctx := t.Context()
	_, _, publisher := sessionGatewayWithPublisher(t)
	base := &l3bpb.ModuleConfig{Name: "edge", Services: l3bpb.NewServiceList(nil), Metadata: new("previous")}
	current := createUpdateBase(t, publisher, base)
	request := &l3bpb.UpdateModuleConfigRequest{
		ExpectedToken: current.Token,
		Config:        &l3bpb.ModuleConfig{Name: "edge", Services: l3bpb.NewServiceList(nil)},
	}
	reply, err := publisher.UpdateModuleConfig(ctx, request)
	require.NoError(t, err)
	changed := !bytes.Equal(current.Token, reply.Accepted.Token)
	require.True(t, changed)
	require.Equal(t, "previous", base.GetMetadata())
	stored, err := publisher.GetModuleConfig(ctx, &l3bpb.GetModuleConfigRequest{Name: base.Name})
	require.NoError(t, err)
	checkUpdateBody(t, request.Config, stored.Page)
}

func createUpdateBase(t *testing.T, publisher *l3b.ModulePublisher, base *l3bpb.ModuleConfig) *l3bpb.AcceptedVersion {
	t.Helper()
	permit, err := publisher.PrepareCreate(t.Context(), &l3bpb.PrepareCreateRequest{Kind: l3bpb.Kind_KIND_MODULE_CONFIG.Enum(), Name: base.Name})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(t.Context(), &l3bpb.CreateModuleConfigRequest{Config: base, Permit: permit.Permit})
	require.NoError(t, err)
	return created.Accepted
}

func checkUpdateBody(t *testing.T, config *l3bpb.ModuleConfig, page *l3bpb.SnapshotPage) {
	t.Helper()
	want := proto.CloneOf(config)
	want.Metadata, want.Confirmed = new(want.GetMetadata()), &l3bpb.BindingList{}
	body, err := l3bpb.EncodeModuleConfigExport(want)
	require.NoError(t, err)
	require.Equal(t, body, page.Chunk)
}

func serviceLinks(refs []*l3bpb.ObjectRef) *l3bpb.ServiceList {
	result := l3bpb.NewServiceList(nil)
	for _, ref := range refs {
		result = l3bpb.NewServiceList(append(result.Items(), &l3bpb.ServiceBinding{Service: ref, MembershipRevision: []byte("revision")}))
	}
	return result
}
