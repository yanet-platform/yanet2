package yanetsnap_test

import (
	"context"
	"crypto/sha256"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// binaryACL serves one immutable rule set and records replayed wire images.
type binaryACL struct {
	aclfb.ACLServiceServer
	data   []byte
	writes chan<- string
}

func (m *binaryACL) ShowConfig(
	ctx context.Context, request *aclfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.ShowConfigResponse], error) {
	return xgrpc.WrapFlatBuffer[aclfb.ShowConfigResponse](m.data), nil
}

func (m *binaryACL) UpdateConfig(
	ctx context.Context, request *aclfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.UpdateConfigResponse], error) {
	m.writes <- string(request.Table().Bytes)
	builder := flatbuffers.NewBuilder(0)
	aclfb.UpdateConfigResponseStart(builder)
	builder.Finish(aclfb.UpdateConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.UpdateConfigResponse](builder), nil
}

// binaryForward echoes a rule with an explicit counter and records replays.
type binaryForward struct {
	forwardfb.UnimplementedForwardServiceServer
	writes chan<- string
}

func (m *binaryForward) ShowConfig(
	ctx context.Context, request *forwardfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.ShowConfigResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := forwardfb.ShowConfigResponseT{Name: string(request.Name()), Rules: []*forwardfb.RuleT{
		{Action: &forwardfb.ActionT{Target: "port1", Mode: forwardfb.ForwardModeOUT, Counter: "to_port1"}},
	}}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.ShowConfigResponse](builder), nil
}

func (m *binaryForward) UpdateConfig(
	ctx context.Context, request *forwardfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.UpdateConfigResponse], error) {
	m.writes <- string(request.Table().Bytes)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&forwardfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.UpdateConfigResponse](builder), nil
}

// binaryMirror echoes a rule with an empty counter and records replays.
type binaryMirror struct {
	mirrorfb.UnimplementedMirrorServiceServer
	writes chan<- string
}

func (m *binaryMirror) ShowConfig(
	ctx context.Context, request *mirrorfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[mirrorfb.ShowConfigResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := mirrorfb.ShowConfigResponseT{Name: string(request.Name()), Rules: []*mirrorfb.RuleT{
		{Action: &mirrorfb.ActionT{Target: "port1", Mode: mirrorfb.MirrorModeIN}},
	}}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[mirrorfb.ShowConfigResponse](builder), nil
}

func (m *binaryMirror) UpdateConfig(
	ctx context.Context, request *mirrorfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[mirrorfb.UpdateConfigResponse], error) {
	m.writes <- string(request.Table().Bytes)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&mirrorfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[mirrorfb.UpdateConfigResponse](builder), nil
}

// snapshotFWState records the map link that must precede the ACL update.
type snapshotFWState struct {
	fwstatefb.UnimplementedFWStateServiceServer
	writes chan<- string
}

func (m *snapshotFWState) ShowConfig(
	ctx context.Context, request *fwstatefb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.ShowConfigResponse], error) {
	update := fwstatefb.NewUpdateConfigRequest(string(request.Name()), new("state4"), nil, &fwstatefb.SyncConfigT{
		Tcp: new(uint64(0)), SyncMtu: new(uint32(0)),
	})
	image := fbtest.Receive(update).Merge(nil)
	return xgrpc.WrapFlatBuffer[fwstatefb.ShowConfigResponse](image.Table().Bytes), nil
}

func (m *snapshotFWState) UpdateConfig(
	ctx context.Context, request *fwstatefb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.UpdateConfigResponse], error) {
	m.writes <- string(request.Table().Bytes)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&fwstatefb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatefb.UpdateConfigResponse](builder), nil
}

// aclImage builds one rule with a shared state map link.
func aclImage(name string, action aclfb.ActionKind) []byte {
	builder := flatbuffers.NewBuilder(0)
	aclfb.RuleStartActionsVector(builder, 1)
	aclfb.CreateAction(builder, action)
	actions := builder.EndVector(1)
	aclfb.RuleStart(builder)
	aclfb.RuleAddKind(builder, aclfb.RuleKindL2)
	aclfb.RuleAddActions(builder, actions)
	rules := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{aclfb.RuleEnd(builder)})
	module := builder.CreateString(name)
	state := builder.CreateString("state4")
	aclfb.ShowConfigResponseStart(builder)
	aclfb.ShowConfigResponseAddName(builder, module)
	aclfb.ShowConfigResponseAddRules(builder, rules)
	aclfb.ShowConfigResponseAddFwtableNameV4(builder, state)
	builder.Finish(aclfb.ShowConfigResponseEnd(builder))
	return builder.FinishedBytes()
}

// Test_FlatBuffers_MixedSnapshot verifies that replay applies state before
// ACL despite the registry order and preserves every byte across replays.
func Test_FlatBuffers_MixedSnapshot(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{
			{Type: "acl", Name: "edge"}, {Type: "forward", Name: "out"},
			{Type: "mirror", Name: "copy"}, {Type: "fwstate", Name: "fw"},
		},
	}}
	image := aclImage("edge", aclfb.ActionKindDeny)
	writes := make(chan string, 4)
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		aclfb.RegisterACLServiceServer(server, &binaryACL{data: image, writes: writes})
		forwardfb.RegisterForwardServiceServer(server, &binaryForward{writes: writes})
		mirrorfb.RegisterMirrorServiceServer(server, &binaryMirror{writes: writes})
		fwstatefb.RegisterFWStateServiceServer(server, &snapshotFWState{writes: writes})
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	path := filepath.Join(directory, "configs/acl/edge.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, image, stored)
	forwardPath := filepath.Join(directory, "configs/forward/out.fb")
	forwardImage, err := os.ReadFile(forwardPath)
	require.NoError(t, err)
	mirrorImage, err := os.ReadFile(filepath.Join(directory, "configs/mirror/copy.fb"))
	require.NoError(t, err)
	stateImage, err := os.ReadFile(filepath.Join(directory, "configs/fwstate/fw.fb"))
	require.NoError(t, err)
	var update fwstatefb.UpdateConfigRequest
	require.True(t, update.InitFlatBuffer(stateImage))
	require.Equal(t, "fw", string(update.Name()))
	require.Equal(t, "state4", string(update.MapNameV4()))
	require.NotNil(t, update.MapNameV6())
	require.Empty(t, update.MapNameV6())
	require.Equal(t, new(uint64(0)), update.SyncConfig(nil).Tcp())
	require.Equal(t, new(uint32(0)), update.SyncConfig(nil).SyncMtu())

	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.True(t, snapshot.Manifest.Complete)
	require.Empty(t, snapshot.Issues)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 4, report.Applied)
		require.Len(t, writes, 4)
		require.Equal(t, stateImage, []byte(<-writes))
		require.Equal(t, image, []byte(<-writes))
		require.Equal(t, forwardImage, []byte(<-writes))
		require.Equal(t, mirrorImage, []byte(<-writes))
	}
	var config ynfb.CPConfigInfo
	require.True(t, snapshot.Instance.CpConfigs(&config, 0))
	require.Equal(t, "acl", string(config.Type()))

	other, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	options := yanetsnap.CompareOptions{Messages: true}
	require.Empty(t, yanetsnap.Compare(snapshot, other, options))
	require.NoError(t, os.WriteFile(path, aclImage("edge", aclfb.ActionKindPass), 0o600))
	other, err = yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{"config acl/edge differs"}, yanetsnap.Compare(snapshot, other, options))

	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&forwardfb.ShowConfigResponseT{Name: "other"}).Pack(builder))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated forward rule", forwardImage[:len(forwardImage)/2]},
		{"different forward name", builder.FinishedBytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(forwardPath, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/forward/out.fb")
			require.Nil(t, snapshot)
		})
	}
}

// snapshotPdump exposes one capture and records the patches sent on replay.
type snapshotPdump struct {
	pdumpfb.UnimplementedPdumpServiceServer
	filter string
	writes chan<- *pdumpfb.SetConfigRequest
}

func (m *snapshotPdump) ShowConfig(
	ctx context.Context, request *pdumpfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[pdumpfb.ShowConfigResponse], error) {
	return pdumpfb.NewShowConfigResponse(m.filter, 1, 256, "ring", 0), nil
}

func (m *snapshotPdump) SetConfig(
	ctx context.Context, request *pdumpfb.SetConfigRequest,
) (*xgrpc.FlatBuffer[pdumpfb.SetConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&pdumpfb.SetConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[pdumpfb.SetConfigResponse](builder), nil
}

// pdumpSnapshot captures a configuration whose name belongs to the manifest.
func pdumpSnapshot(t *testing.T, filter string, writes chan<- *pdumpfb.SetConfigRequest) (*yanetsnap.Snapshot, grpc.ClientConnInterface) {
	t.Helper()
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "pdump", Name: "capture0"}},
	}}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		pdumpfb.RegisterPdumpServiceServer(server, &snapshotPdump{filter: filter, writes: writes})
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot, connection
}

// Test_FlatBuffers_PdumpReplay verifies that each replay explicitly
// clears a previous filter and rate under the manifest name.
func Test_FlatBuffers_PdumpReplay(t *testing.T) {
	writes := make(chan *pdumpfb.SetConfigRequest, 1)
	snapshot, connection := pdumpSnapshot(t, "", writes)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		request := <-writes
		require.Equal(t, "capture0", string(request.Name()))
		config := request.Config(nil)
		require.NotNil(t, config.Filter())
		require.Empty(t, config.Filter())
		require.Equal(t, new(uint32(1)), config.Mode())
		require.Equal(t, new(uint32(256)), config.Snaplen())
		require.Equal(t, "ring", string(config.RingName()))
		require.Equal(t, new(uint64(0)), config.RatePps())
	}

	other, _ := pdumpSnapshot(t, "", nil)
	require.Empty(t, compare(snapshot, other, true))
	changed, _ := pdumpSnapshot(t, "udp", nil)
	require.Equal(t, []string{"config pdump/capture0 differs"}, compare(snapshot, changed, true))
}

// Test_FlatBuffers_RejectsPartialPdump verifies that replay refuses a
// patch that could silently preserve an old capture setting.
func Test_FlatBuffers_RejectsPartialPdump(t *testing.T) {
	snapshot, _ := pdumpSnapshot(t, "", nil)
	builder := flatbuffers.NewBuilder(128)
	partial := pdumpfb.ShowConfigResponseT{Config: &pdumpfb.ConfigT{
		Mode: new(uint32(1)), Snaplen: new(uint32(256)), RingName: "ring", RatePps: new(uint64(0)),
	}}
	builder.Finish(partial.Pack(builder))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"missing filter", builder.FinishedBytes()},
		{"empty ring name", fbtest.Receive(pdumpfb.NewShowConfigResponse("", 1, 256, "", 0)).Table().Bytes},
		{"truncated configuration", builder.FinishedBytes()[:12]},
		{"protobuf document", []byte(`{"config":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "configs/pdump/capture0.fb"
			require.NoError(t, os.WriteFile(filepath.Join(snapshot.Dir, path), tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, path)
			require.Nil(t, loaded)
		})
	}
}

// Test_FlatBuffers_RejectsPartialFWState verifies that loading a partial
// update cannot leave stale settings or map links on a replay target.
func Test_FlatBuffers_RejectsPartialFWState(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "fwstate", Name: "fw"}},
	}}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		fwstatefb.RegisterFWStateServiceServer(server, &snapshotFWState{})
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	image := func(name string, link *string, syncConfig *fwstatefb.SyncConfigT) []byte {
		return fbtest.Receive(fwstatefb.NewUpdateConfigRequest(name, link, new(""), syncConfig)).Table().Bytes
	}
	defaults := fwstatefb.DefaultSyncConfig()
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated configuration", image("fw", new(""), defaults)[:12]},
		{"different configuration name", image("other", new(""), defaults)},
		{"missing link", image("fw", nil, defaults)},
		{"missing sync settings", image("fw", new(""), nil)},
		{"partial sync settings", image("fw", new(""), &fwstatefb.SyncConfigT{SyncMtu: new(uint32(0))})},
		{"protobuf document", []byte(`{"name":"fw"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(directory, "configs/fwstate/fw.fb"), tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/fwstate/fw.fb")
			require.Nil(t, snapshot)
		})
	}
}

// Test_FlatBuffers_RejectsInvalidConfig verifies that an unreadable or
// misnamed ACL file leaves no snapshot available for replay.
func Test_FlatBuffers_RejectsInvalidConfig(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "acl", Name: "edge"}},
	}}
	image := aclImage("edge", aclfb.ActionKindPass)
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		aclfb.RegisterACLServiceServer(server, &binaryACL{data: image})
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated rule", image[:len(image)/2]},
		{"different name", aclImage("other", aclfb.ActionKindPass)},
		{"protobuf document", []byte(`{"name":"edge"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(directory, "configs/acl/edge.fb"), tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/acl/edge.fb")
			require.Nil(t, snapshot)
		})
	}
}

// Test_FlatBuffers_FailedRead verifies that misnamed responses are recorded
// as missing while a later route-mpls config is still captured.
func Test_FlatBuffers_FailedRead(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{
			{Type: "acl", Name: "edge"}, {Type: "blackhole", Name: "drop"}, {Type: "route-mpls", Name: "mpls"},
		},
	}}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		aclfb.RegisterACLServiceServer(server, &binaryACL{data: aclImage("other", aclfb.ActionKindPass)})
		blackholefb.RegisterBlackholeServiceServer(server, &binaryBlackhole{name: "other"})
		routemplsfb.RegisterRouteMPLSServiceServer(server, &fakeRouteMPLS{})
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	err = yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{})
	require.ErrorContains(t, err, "config acl/edge")
	require.NoFileExists(t, filepath.Join(directory, "configs/acl/edge.fb"))
	require.ErrorContains(t, err, "config blackhole/drop")
	require.NoFileExists(t, filepath.Join(directory, "configs/blackhole/drop.fb"))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.False(t, snapshot.Manifest.Complete)
	require.Len(t, snapshot.Missed(), 2)
	require.Len(t, snapshot.Configs, 1)
	require.Equal(t, "mpls", snapshot.Configs[0].Name)
	require.NotNil(t, snapshot.Configs[0].Binary)
}

// binaryBlackhole serves a fixed name and records the updates sent on replay.
type binaryBlackhole struct {
	blackholefb.UnimplementedBlackholeServiceServer
	name   string
	writes chan *blackholefb.UpdateConfigRequest
}

func (m *binaryBlackhole) ShowConfig(
	ctx context.Context, request *blackholefb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[blackholefb.ShowConfigResponse], error) {
	builder := flatbuffers.NewBuilder(64)
	response := blackholefb.ShowConfigResponseT{Name: m.name}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.ShowConfigResponse](builder), nil
}

func (m *binaryBlackhole) UpdateConfig(
	ctx context.Context, request *blackholefb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[blackholefb.UpdateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&blackholefb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.UpdateConfigResponse](builder), nil
}

// Test_FlatBuffers_Blackhole verifies that replay sends the captured bytes
// unchanged and refuses a file that would configure another module.
func Test_FlatBuffers_Blackhole(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "blackhole", Name: "drop"}},
	}}
	service := &binaryBlackhole{name: "drop", writes: make(chan *blackholefb.UpdateConfigRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		blackholefb.RegisterBlackholeServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	path := filepath.Join(directory, "configs/blackhole/drop.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, "drop", string(request.Name()))
		require.Equal(t, stored, request.Table().Bytes)
	}

	builder := flatbuffers.NewBuilder(64)
	other := blackholefb.ShowConfigResponseT{Name: "other"}
	builder.Finish(other.Pack(builder))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"different name", builder.FinishedBytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/blackhole/drop.fb")
			require.Nil(t, snapshot)
		})
	}
}

// binaryDecap returns both families without a name and records replayed writes.
type binaryDecap struct {
	decapfb.UnimplementedDecapServiceServer
	writes chan *decapfb.UpdateConfigRequest
}

func (m *binaryDecap) ShowConfig(
	ctx context.Context, request *decapfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.ShowConfigResponse], error) {
	return decapfb.NewShowConfigResponse(
		[]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		[]netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")},
	)
}

func (m *binaryDecap) UpdateConfig(
	ctx context.Context, request *decapfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.UpdateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&decapfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[decapfb.UpdateConfigResponse](builder), nil
}

// Test_FlatBuffers_Decap verifies that each replay binds the manifest
// name to both prefix sets and corrupt prefixes fail before replay.
func Test_FlatBuffers_Decap(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "decap", Name: "tunnel"}},
	}}
	service := &binaryDecap{writes: make(chan *decapfb.UpdateConfigRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		decapfb.RegisterDecapServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, "tunnel", string(request.Name()))
		prefixes4, prefixes6, err := decapfb.ReadPrefixes(request)
		require.NoError(t, err)
		require.Equal(t, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, prefixes4)
		require.Equal(t, []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")}, prefixes6)
	}

	path := filepath.Join(directory, "configs/decap/tunnel.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	var response decapfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(stored))
	var network commonfb.IPv6Prefix
	require.True(t, response.Prefixes6(&network, 0))
	require.True(t, network.MutatePrefixLen(128))
	require.NoError(t, os.WriteFile(path, stored, 0o600))
	other, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{"config decap/tunnel differs"},
		yanetsnap.Compare(snapshot, other, yanetsnap.CompareOptions{Messages: true}),
	)
	require.True(t, network.MutatePrefixLen(129))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"invalid IPv6 length", stored},
		{"obsolete protobuf document", []byte(`{"prefixes4":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/decap/tunnel.fb")
			require.Nil(t, snapshot)
		})
	}
}

// binaryDSCP returns an unnamed configuration and records replayed writes.
type binaryDSCP struct {
	dscpfb.UnimplementedDscpServiceServer
	settings dscpfb.Settings
	writes   chan *dscpfb.UpdateConfigRequest
}

func (m *binaryDSCP) ShowConfig(
	ctx context.Context, request *dscpfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.ShowConfigResponse], error) {
	return dscpfb.NewShowConfigResponse(m.settings)
}

func (m *binaryDSCP) UpdateConfig(
	ctx context.Context, request *dscpfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.UpdateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&dscpfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigResponse](builder), nil
}

// Test_FlatBuffers_DSCP verifies that replay binds the manifest name to
// both directions and the marking, and refuses invalid or missing settings.
func Test_FlatBuffers_DSCP(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "dscp", Name: "mark"}},
	}}
	settings := dscpfb.Settings{
		SourcePrefixes4:      []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		SourcePrefixes6:      []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")},
		DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
		DestinationPrefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")},
		Flag:                 2, Mark: 46,
	}
	service := &binaryDSCP{settings: settings, writes: make(chan *dscpfb.UpdateConfigRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		dscpfb.RegisterDscpServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, "mark", string(request.Name()))
		got, err := dscpfb.ReadConfig(request.Config(nil))
		require.NoError(t, err)
		require.Equal(t, settings, got)
	}

	path := filepath.Join(directory, "configs/dscp/mark.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	var response dscpfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(stored))
	marking := response.Config(nil).DscpConfig(nil)
	require.True(t, marking.MutateMark(42))
	require.NoError(t, os.WriteFile(path, stored, 0o600))
	other, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{"config dscp/mark differs"},
		yanetsnap.Compare(snapshot, other, yanetsnap.CompareOptions{Messages: true}),
	)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&dscpfb.ShowConfigResponseT{}).Pack(builder))
	require.True(t, marking.MutateMark(256))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"missing configuration", builder.FinishedBytes()},
		{"mark exceeds six bits", stored},
		{"obsolete protobuf document", []byte(`{"config":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/dscp/mark.fb")
			require.Nil(t, snapshot)
		})
	}
}

// binaryNAT64 serves an unnamed configuration and records replayed writes.
type binaryNAT64 struct {
	nat64fb.UnimplementedNAT64ServiceServer
	settings nat64config.Config
	writes   chan *nat64fb.UpdateConfigRequest
}

func (m *binaryNAT64) ShowConfig(
	ctx context.Context, request *nat64fb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.ShowConfigResponse], error) {
	return nat64fb.NewShowConfigResponse(m.settings)
}

func (m *binaryNAT64) UpdateConfig(
	ctx context.Context, request *nat64fb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.UpdateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&nat64fb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[nat64fb.UpdateConfigResponse](builder), nil
}

// Test_FlatBuffers_NAT64 verifies that the manifest name is bound on
// every replay and that a dangling prefix index blocks the entire load.
func Test_FlatBuffers_NAT64(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "nat64", Name: "edge"}},
	}}
	settings := nat64config.Config{
		Prefixes: [][12]byte{{0x20, 1, 0x0d, 0xb8}, {0, 0x64, 0xff, 0x9b}},
		Mappings: []nat64config.Mapping{
			{IPv4: netip.MustParseAddr("192.0.2.1"), IPv6: netip.MustParseAddr("2001:db8::1"), PrefixIndex: 1},
			{IPv4: netip.MustParseAddr("192.0.2.2"), IPv6: netip.MustParseAddr("2001:db8::1")},
		},
		IPv4MTU: 0, IPv6MTU: 1300, DropUnknownMapping: true,
	}
	service := &binaryNAT64{settings: settings, writes: make(chan *nat64fb.UpdateConfigRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		nat64fb.RegisterNAT64ServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, "edge", string(request.Name()))
		got, err := nat64fb.ReadConfig(request.Config(nil))
		require.NoError(t, err)
		require.Equal(t, settings, got)
	}

	path := filepath.Join(directory, "configs/nat64/edge.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	var response nat64fb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(stored))
	var mapping nat64fb.Mapping
	require.True(t, response.Config(nil).Mappings(&mapping, 0))
	require.True(t, mapping.MutatePrefixIndex(0))
	require.NoError(t, os.WriteFile(path, stored, 0o600))
	other, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{"config nat64/edge differs"},
		yanetsnap.Compare(snapshot, other, yanetsnap.CompareOptions{Messages: true}),
	)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&nat64fb.ShowConfigResponseT{}).Pack(builder))
	require.True(t, mapping.MutatePrefixIndex(2))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"missing configuration", builder.FinishedBytes()},
		{"invalid prefix index", stored},
		{"obsolete protobuf document", []byte(`{"config":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/nat64/edge.fb")
			require.Nil(t, snapshot)
		})
	}
}

// binaryUnrdup serves one named configuration and records replayed writes.
type binaryUnrdup struct {
	unrdupfb.UnimplementedUnrdupServiceServer
	settings unrdupconfig.Config
	writes   chan *unrdupfb.UpdateConfigRequest
}

func (m *binaryUnrdup) ShowConfig(
	ctx context.Context, request *unrdupfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.ShowConfigResponse], error) {
	return unrdupfb.NewShowConfigResponse(string(request.Name()), &m.settings), nil
}

func (m *binaryUnrdup) UpdateConfig(
	ctx context.Context, request *unrdupfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.UpdateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&unrdupfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[unrdupfb.UpdateConfigResponse](builder), nil
}

// Test_FlatBuffers_Unrdup verifies that the named configuration replays
// byte for byte and that corrupt or misnamed files block the entire load.
func Test_FlatBuffers_Unrdup(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "unrdup", Name: "edge"}},
	}}
	settings := unrdupconfig.Config{
		SourceV4: xnetip.MustParseNetwork4("10.0.0.1/32"),
		SourceV6: xnetip.MustParseNetwork6("2001:db8:a::1/128"),
		Services: []unrdupconfig.Service{{
			Incarnation: sha256.Sum256([]byte{192, 0, 2, 1}), ModuleIncarnation: [32]byte{1}, Ingress: "port0", FanoutRate: 1, FanoutBurst: 2, Locals: []netip.Addr{}, VIP: netip.MustParseAddr("192.0.2.1"),
			Peers:     []netip.Addr{netip.MustParseAddr("2001:db8:b::11"), netip.MustParseAddr("10.0.0.10")},
			Endpoints: []unrdupconfig.Endpoint{{VSIncarnation: [32]byte{2}, Port: 443, Proto: unix.IPPROTO_TCP}, {VSIncarnation: [32]byte{2}, Port: 443, Proto: unix.IPPROTO_UDP}},
		}},
	}
	service := &binaryUnrdup{settings: settings, writes: make(chan *unrdupfb.UpdateConfigRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		unrdupfb.RegisterUnrdupServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	path := filepath.Join(directory, "configs/unrdup/edge.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, stored, request.Table().Bytes)
		require.Equal(t, "edge", string(request.Name()))
		got, err := unrdupfb.ReadConfig(request.Config(nil))
		require.NoError(t, err)
		require.Equal(t, &settings, got)
	}

	var response unrdupfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(stored))
	var first unrdupfb.Service
	require.True(t, response.Config(nil).Services(&first, 0))
	var endpoint unrdupfb.Endpoint
	require.True(t, first.Endpoints(&endpoint, 0))
	require.True(t, endpoint.MutatePort(80))
	require.NoError(t, os.WriteFile(path, stored, 0o600))
	other, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{"config unrdup/edge differs"},
		yanetsnap.Compare(snapshot, other, yanetsnap.CompareOptions{Messages: true}),
	)
	misnamed := append([]byte(nil), stored...)
	copy(unrdupfb.GetRootAsShowConfigResponse(misnamed, 0).Name(), "west")
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&unrdupfb.ShowConfigResponseT{Name: "edge"}).Pack(builder))
	require.True(t, endpoint.MutateProtocol(unrdupfb.ProtocolPROTOCOL_UNSPECIFIED))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"different configuration name", misnamed},
		{"missing configuration", builder.FinishedBytes()},
		{"missing transport", stored},
		{"obsolete protobuf document", []byte(`{"name":"edge","config":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/unrdup/edge.fb")
			require.Nil(t, snapshot)
		})
	}
}

// Test_FlatBuffers_PlainBindings verifies that the complete device read
// is compared even when registry views agree.
func Test_FlatBuffers_PlainBindings(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0"}},
	}}
	original, problems := captureFrom(t, inspected)
	require.Empty(t, problems)
	path := filepath.Join(original.Dir, "devices/plain/port0.fb")

	bound := &commonfb.DeviceT{Output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 7}}}
	require.NoError(t, os.WriteFile(path, snaptest.Plain(bound), 0o600))
	changed, err := yanetsnap.Load(original.Dir)
	require.NoError(t, err)
	require.Empty(t, yanetsnap.Compare(original, changed, yanetsnap.CompareOptions{}))
	require.Equal(t, []string{"device plain/port0 differs"},
		yanetsnap.Compare(original, changed, yanetsnap.CompareOptions{Messages: true}),
	)
}

// Test_FlatBuffers_RejectsInvalidPlainDevice verifies that a corrupt file
// cannot silently clear a port's bindings on replay.
func Test_FlatBuffers_RejectsInvalidPlainDevice(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0"}},
	}}
	snapshot, problems := captureFrom(t, inspected)
	require.Empty(t, problems)
	path := filepath.Join(snapshot.Dir, "devices/plain/port0.fb")
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated root", []byte{4, 0, 0, 0}},
		{"absent bindings", snaptest.Plain(nil)},
		{"invalid weight", snaptest.Plain(&commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Weight: 65536}}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			_, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "devices/plain/port0.fb")
		})
	}
}

// vlanSnapshot loads a binary device with a known binding and VLAN ID.
func vlanSnapshot(t *testing.T, id uint32) *yanetsnap.Snapshot {
	t.Helper()
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		entry := yanetsnap.Entry{
			Kind: yanetsnap.KindDevice, Type: "vlan", Name: "vlan100", Path: "devices/vlan/vlan100.fb",
			Service: vlanfb.DeviceVlanService_ServiceDesc.ServiceName, Method: "ShowDevice",
		}
		device := &commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Name: "in", Weight: 1}}}
		require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry, func(ctx context.Context) ([]byte, error) {
			return vlanImage(device, id), nil
		}))
	})
	require.Len(t, snapshot.Devices, 1)
	return snapshot
}

func vlanImage(device *commonfb.DeviceT, id uint32) []byte {
	builder := flatbuffers.NewBuilder(128)
	response := vlanfb.ShowDeviceVlanResponseT{Device: device, Vlan: id}
	builder.Finish(response.Pack(builder))
	return builder.FinishedBytes()
}

// Test_FlatBuffers_RejectsInvalidVLAN verifies that a bad snapshot cannot
// silently select untagged output or clear the bindings.
func Test_FlatBuffers_RejectsInvalidVLAN(t *testing.T) {
	snapshot := vlanSnapshot(t, 0)
	const path = "devices/vlan/vlan100.fb"
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated root", []byte{4, 0, 0, 0}},
		{"absent bindings", vlanImage(nil, 100)},
		{"reserved ID", vlanImage(&commonfb.DeviceT{}, 4095)},
		{"ID beyond 16 bits", vlanImage(&commonfb.DeviceT{}, 65536)},
		{"invalid weight", vlanImage(&commonfb.DeviceT{Output: []*commonfb.DevicePipelineT{{Weight: 65536}}}, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(snapshot.Dir, path), tc.data, 0o600))
			_, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, path)
		})
	}
}

// binaryTunnel records the exact updates sent from a captured read.
type binaryTunnel struct {
	vxlanfb.UnimplementedDeviceVxlanServiceServer
	response vxlanfb.GetDeviceVxlanResponseT
	writes   chan *vxlanfb.UpdateDeviceVxlanRequest
}

func (m *binaryTunnel) GetDevice(
	ctx context.Context, request *vxlanfb.GetDeviceVxlanRequest,
) (*xgrpc.FlatBuffer[vxlanfb.GetDeviceVxlanResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(m.response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.GetDeviceVxlanResponse](builder), nil
}

func (m *binaryTunnel) UpdateDevice(
	ctx context.Context, request *vxlanfb.UpdateDeviceVxlanRequest,
) (*xgrpc.FlatBuffer[vxlanfb.UpdateDeviceVxlanResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&vxlanfb.UpdateDeviceVxlanResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.UpdateDeviceVxlanResponse](builder), nil
}

// Test_FlatBuffers_VXLAN verifies that a captured tunnel is a complete
// update, including its name, addresses and both pipeline directions.
func Test_FlatBuffers_VXLAN(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "vxlan", Name: "tun0"}},
	}}
	tunnel := &binaryTunnel{
		response: vxlanfb.GetDeviceVxlanResponseT{
			Name: "tun0",
			Device: &commonfb.DeviceT{
				Input:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 5}},
				Output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 2}},
			},
			Vni: 0xFFFFFF, DstPort: 4789,
			SrcMac: "02:00:00:00:00:01", DstMac: "02:00:00:00:00:02",
			SrcIp: "10.0.0.1", DstIp: "10.0.0.2",
		},
		writes: make(chan *vxlanfb.UpdateDeviceVxlanRequest, 1),
	}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		vxlanfb.RegisterDeviceVxlanServiceServer(server, tunnel)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Len(t, snapshot.Devices, 1)
	for _, entry := range snapshot.Manifest.Files {
		if entry.Kind == yanetsnap.KindDevice {
			require.Equal(t, "GetDevice", entry.Method)
		}
	}
	path := filepath.Join(directory, "devices/vxlan/tun0.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, tunnel.writes, 1)
		request := <-tunnel.writes
		require.Equal(t, stored, request.Table().Bytes)
		require.Equal(t, vxlanfb.UpdateDeviceVxlanRequestT(tunnel.response), *request.UnPack())
	}

	other := tunnel.response
	other.Name = "tun1"
	badPort := tunnel.response
	badPort.DstPort = 65537
	for _, tc := range []struct {
		name     string
		response vxlanfb.GetDeviceVxlanResponseT
	}{
		{"different tunnel", other},
		{"port wraps to one", badPort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(256)
			builder.Finish(tc.response.Pack(builder))
			require.NoError(t, os.WriteFile(path, builder.FinishedBytes(), 0o600))
			_, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "devices/vxlan/tun0.fb")
		})
	}
}

// Test_FlatBuffers_RouteMPLS verifies that replay submits the complete
// captured table unchanged and refuses malformed or misnamed files.
func Test_FlatBuffers_RouteMPLS(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route-mpls", Name: "edge"}},
	}}
	service := &fakeRouteMPLS{
		rules:  []*routemplsfb.RuleT{mplsRule("10.0.0.0/8", 200), mplsRule("10.0.0.0/8", 100)},
		writes: make(chan *routemplsfb.CreateConfigRequest, 1),
	}
	connection := dialFake(t, instance, func(server *grpc.Server) {
		routemplsfb.RegisterRouteMPLSServiceServer(server, service)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)

	path := filepath.Join(directory, "configs/route-mpls/edge.fb")
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		require.Len(t, service.writes, 1)
		request := <-service.writes
		require.Equal(t, stored, request.Table().Bytes)
		require.Equal(t, service.rules, request.UnPack().Rules)
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.ShowConfigResponseT{Name: "other"}).Pack(builder))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", stored[:len(stored)/2]},
		{"different name", builder.FinishedBytes()},
		{"obsolete JSON", []byte(`{"name":"edge","rules":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, "configs/route-mpls/edge.fb")
			require.Nil(t, snapshot)
		})
	}
}
