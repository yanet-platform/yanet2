package l3b_test

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_ModuleUpdateBase_Changed verifies that only a current, fully resolved
// replacement can be a no-op and that ordering and exact text are significant.
func Test_ModuleUpdateBase_Changed(t *testing.T) {
	ctx := t.Context()
	dp, _, publisher := sessionGatewayWithPublisher(t)
	service := func(name string) *pb.ServiceBindingT {
		t.Helper()
		permit, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: name})
		require.NoError(t, err)
		created, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{
			Name: name, Permit: permit.Permit, PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"},
		})
		require.NoError(t, err)
		ref := &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
		list, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: ref})
		require.NoError(t, err)
		return &pb.ServiceBindingT{Service: ref, MembershipRevision: list.Page.MembershipRevision}
	}
	first, second := service("Web"), service("web")
	ordered := []*pb.ServiceBindingT{first, second}
	missing, recreated, stale := pb.Clone(second, pb.GetRootAsServiceBinding), pb.Clone(first, pb.GetRootAsServiceBinding), pb.Clone(second, pb.GetRootAsServiceBinding)
	missing.Service.Name = "gone"
	recreated.Service.Incarnation = second.Service.Incarnation
	stale.MembershipRevision = []byte("old")
	base := &pb.ModuleConfigT{Name: "edge", Services: &pb.ServiceListT{Members: ordered}, Metadata: ""}
	before := pb.Pack(base)
	current := createUpdateBase(t, publisher, base)
	for _, tc := range []struct {
		name     string
		oldToken bool
		members  []*pb.ServiceBindingT
		metadata string
		changed  bool
		code     codes.Code
	}{
		{"empty equals omitted", false, ordered, "", false, codes.OK},
		{"order changed", false, []*pb.ServiceBindingT{second, first}, "", true, codes.OK},
		{"explicit unlink", false, nil, "", true, codes.OK},
		{"whitespace retained", false, ordered, " ", true, codes.OK},
		{"stale equal replay", true, ordered, "", false, codes.Aborted},
		{"token before lookup", true, ordered, "", false, codes.Aborted},
		{"duplicate before token", true, []*pb.ServiceBindingT{first, first}, "", false, codes.InvalidArgument},
		{"unavailable inventory", false, ordered, "", false, codes.Unavailable},
		{"missing second target", false, []*pb.ServiceBindingT{first, missing}, "", false, codes.NotFound},
		{"recreated target", false, []*pb.ServiceBindingT{recreated}, "", false, codes.Aborted},
		{"invalid incarnation", false, ordered, "", false, codes.Unavailable},
		{"stale membership", false, []*pb.ServiceBindingT{first, stale}, "", false, codes.Aborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &pb.UpdateModuleConfigRequestT{
				ExpectedToken: current.Token,
				Config:        &pb.ModuleConfigT{Name: base.Name, Services: &pb.ServiceListT{Members: tc.members}, Metadata: tc.metadata},
			}
			if tc.oldToken {
				request.ExpectedToken = []byte("old")
			}
			update := func() (*pb.UpdateModuleConfigResponseT, error) {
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
			stored, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: base.Name})
			require.NoError(t, err)
			changed := !bytes.Equal(current.Token, stored.Page.Accepted.Token)
			require.Equal(t, tc.changed, changed)
			require.Equal(t, before, pb.Pack(base))
			want := base
			if tc.code == codes.OK {
				require.True(t, pb.Equal(reply.Accepted, stored.Page.Accepted))
				want = request.Config
			} else {
				require.Nil(t, reply)
			}
			checkUpdateBody(t, want, stored.Page)
			if changed {
				reset, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: base, ExpectedToken: reply.Accepted.Token})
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
	base := &pb.ModuleConfigT{Name: "edge", Services: &pb.ServiceListT{}, Metadata: "previous"}
	current := createUpdateBase(t, publisher, base)
	request := &pb.UpdateModuleConfigRequestT{
		ExpectedToken: current.Token,
		Config:        &pb.ModuleConfigT{Name: "edge", Services: &pb.ServiceListT{}},
	}
	reply, err := publisher.UpdateModuleConfig(ctx, request)
	require.NoError(t, err)
	changed := !bytes.Equal(current.Token, reply.Accepted.Token)
	require.True(t, changed)
	require.Equal(t, "previous", base.Metadata)
	stored, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: base.Name})
	require.NoError(t, err)
	checkUpdateBody(t, request.Config, stored.Page)
}

func createUpdateBase(t *testing.T, publisher *l3b.ModulePublisher, base *pb.ModuleConfigT) *pb.AcceptedVersionT {
	t.Helper()
	permit, err := publisher.PrepareCreate(t.Context(), &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: base.Name})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(t.Context(), &pb.CreateModuleConfigRequestT{Config: base, Permit: permit.Permit})
	require.NoError(t, err)
	return created.Accepted
}

func checkUpdateBody(t *testing.T, config *pb.ModuleConfigT, page *pb.SnapshotPageT) {
	t.Helper()
	want := pb.Clone(config, pb.GetRootAsModuleConfig)
	want.Confirmed = &pb.BindingListT{}
	body, err := pb.EncodeModuleConfigExport(want)
	require.NoError(t, err)
	require.Equal(t, body, page.Chunk)
}

func serviceLinks(refs []*pb.ObjectRefT) *pb.ServiceListT {
	result := &pb.ServiceListT{}
	for _, ref := range refs {
		result.Members = append(result.Members, &pb.ServiceBindingT{Service: ref, MembershipRevision: []byte("revision")})
	}
	return result
}
