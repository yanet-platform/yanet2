package operator_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonoperator "github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/operators/generic/operator"
)

// decodeConfig uses IPv4 loopback by default so the server needs no IPv6.
func decodeConfig(t *testing.T, raw string) *operator.Config {
	t.Helper()
	cfg := operator.DefaultConfig()
	cfg.Server.Endpoint = xcfg.MustNonEmptyString("127.0.0.1:0")
	require.NoError(t, xcfg.Decode([]byte(raw), cfg))
	return cfg
}

// writeModuleConfig stores a module config file in a fresh directory and
// returns its path.
func writeModuleConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	return path
}

// dscpInstance links one DSCP configuration to a one-chain function.
func dscpInstance(path string) string {
	return moduleInstance("dscp", dscpfb.DscpService_UpdateConfig_FullMethodName, path)
}

// Equal-length updates let polling observe changes with identical file metadata.
const (
	initialMark = "config: {dscp_config: {flag: 2, mark: 1}}\n"
	updatedMark = "config: {dscp_config: {flag: 2, mark: 2}}\n"
)

// moduleInstance binds a single module to a one-chain function.
func moduleInstance(module, method, path string) string {
	return fmt.Sprintf(`
name: %[1]s
gateways:
  - name: gw0
    endpoint: "[::1]:0"
configs:
  - name: %[1]s0
    method: %[2]s
    file: %[3]s
functions:
  - name: fn:%[1]s
    chains:
      - chain:
          name: default
          modules:
            - type: %[1]s
              name: %[1]s0
        weight: 1
`, module, method, path)
}

// Test_NewOperator_BindsNameFromEntry verifies that a payload file without
// a name constructs, the entry's name bound into the request.
func Test_NewOperator_BindsNameFromEntry(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	cfg := decodeConfig(t, dscpInstance(path))
	gateway, endpoint := startPollingGateway(t)
	runnable, err := operator.NewOperator(pollConfig(cfg, endpoint), operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	require.Equal(t, "dscp0", string(waitForDSCPUpdates(t, gateway, 1)[0].Name()))
}

// Test_NewOperator_RejectsMismatchedFileName verifies that a file naming
// another config than its entry is refused, not rebound.
func Test_NewOperator_RejectsMismatchedFileName(t *testing.T) {
	path := writeModuleConfig(t, "name: dscp1\n"+initialMark)
	cfg := decodeConfig(t, dscpInstance(path))

	_, err := operator.NewOperator(cfg, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))

	require.ErrorContains(t, err, `names config "dscp1", but the entry is named "dscp0"`)
}

// Test_NewOperator_ReadsModuleNameField verifies that a request naming
// its config through module_name, the route FIB spelling, binds too.
func Test_NewOperator_ReadsModuleNameField(t *testing.T) {
	path := writeModuleConfig(t, "module_name: route1\n")
	cfg := decodeConfig(t, moduleInstance("route", routefb.RouteService_UpdateFIB_FullMethodName, path))
	_, err := operator.NewOperator(cfg, operator.WithFlatBuffers(routefb.RouteService_BinarySchema))
	require.ErrorContains(t, err, `names config "route1", but the entry is named "route0"`)
}

// Test_NewOperator_ReadsConfigNameField verifies that an external module's
// required config name comes from the entry unless the file conflicts.
func Test_NewOperator_ReadsConfigNameField(t *testing.T) {
	const schema = `
namespace external.v1;
table Config { config_name:string (required); }
rpc_service Module { UpdateConfig(Config):Config; }
`
	directory := t.TempDir()
	source := filepath.Join(directory, "module.fbs")
	require.NoError(t, os.WriteFile(source, []byte(schema), 0o600))
	compile := exec.CommandContext(t.Context(), "flatc", "-b", "--schema", "--bfbs-builtins", "-o", directory, source)
	output, err := compile.CombinedOutput()
	require.NoError(t, err, string(output))

	for _, tc := range []struct {
		name    string
		data    string
		wantErr string
	}{
		{name: "omitted config name", data: "{}"},
		{name: "matching config name", data: "config_name: module0"},
		{
			name:    "mismatched config name",
			data:    "config_name: module1",
			wantErr: `names config "module1", but the entry is named "module0"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, tc.data)
			config := decodeConfig(t, moduleInstance("module", "external.v1.Module/UpdateConfig", path))
			config.Configs[0].Descriptors = filepath.Join(directory, "module.bfbs")
			runnable, err := operator.NewOperator(config)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, runnable.Close())
		})
	}
}

// Test_NewOperator_RejectsInvalidMethod verifies that only known unary
// methods can be used to publish module configurations.
func Test_NewOperator_RejectsInvalidMethod(t *testing.T) {
	path := writeModuleConfig(t, "{}")
	for _, tc := range []struct {
		name, method, wantErr string
	}{
		{"missing slash", "ring.ReadRecords", "package.Service/Method"},
		{"unlinked service", dscpfb.DscpService_UpdateConfig_FullMethodName, "not linked into this binary"},
		{"unknown method", "objects.ring.controlplane.ringfb.v1.RingService/Replace", `has no method "Replace"`},
		{"streaming method", ringfb.RingService_ReadRecords_FullMethodName, "is streaming"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := decodeConfig(t, moduleInstance("ring", tc.method, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(ringfb.RingService_BinarySchema))
			require.ErrorContains(t, err, "configs[0]:")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// Test_NewOperator_RejectsInvalidSchemaPath verifies that a faulty explicit
// path fails at startup even when the requested method is linked.
func Test_NewOperator_RejectsInvalidSchemaPath(t *testing.T) {
	for _, tc := range []struct {
		name, file, wantErr string
	}{
		{"missing file", "missing.bfbs", "failed to read schema"},
		{"unsupported extension", "module.txt", "must have a .bfbs extension"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := decodeConfig(t, dscpInstance(writeModuleConfig(t, initialMark)))
			path := filepath.Join(t.TempDir(), tc.file)
			config.Configs[0].Descriptors = path
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
			require.ErrorContains(t, err, "configs[0]:")
			require.ErrorContains(t, err, path)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// pollingGateway records module requests and holds published functions.
type pollingGateway struct {
	ynfb.UnimplementedGatewayServer
	ynfb.UnimplementedFunctionServiceServer

	forward      forwardServer
	l3b          l3bServer
	nat64        nat64Server
	unrdup       unrdupServer
	vlan         vlanServer
	fwstate      fwstateServer
	pdump        pdumpServer
	mpls         routeMPLSServer
	route        routeServer
	mu           sync.Mutex
	aclUpdates   []aclUpdate
	decapUpdates []*decapfb.UpdateConfigRequest
	dscpUpdates  []*dscpfb.UpdateConfigRequest
	functions    map[string]*ynfb.Function
	failure      error
}

func (m *pollingGateway) Register(ctx context.Context, req *ynfb.RegisterRequest) (*xgrpc.FlatBuffer[ynfb.RegisterResponse], error) {
	return ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED), nil
}

func (m *pollingGateway) Get(ctx context.Context, req *ynfb.GetFunctionRequest) (*xgrpc.FlatBuffer[ynfb.GetFunctionResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	function, ok := m.functions[string(req.Id(nil).Name())]
	if !ok {
		return nil, status.Error(codes.NotFound, "function absent")
	}
	return xgrpc.WrapFlatBuffer[ynfb.GetFunctionResponse](function.Table().Bytes), nil
}

func (m *pollingGateway) Update(ctx context.Context, req *ynfb.UpdateFunctionRequest) (*xgrpc.FlatBuffer[ynfb.UpdateFunctionResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	function := req.Function(nil)
	m.functions[string(function.Id(nil).Name())] = function
	return ynfb.NewUpdateFunctionResponse(), nil
}

// SetFailure changes whether subsequent DSCP updates fail.
func (m *pollingGateway) SetFailure(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failure = err
}

type aclUpdate struct {
	Name   string
	Action aclfb.ActionKind
}

// aclServer records each single-rule update in publication order.
type aclServer struct {
	aclfb.ACLServiceServer
	Gateway *pollingGateway
}

func (m aclServer) UpdateConfig(
	ctx context.Context, req *aclfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.UpdateConfigResponse], error) {
	var rule aclfb.Rule
	var action aclfb.Action
	if req.RulesLength() != 1 || !req.Rules(&rule, 0) || rule.Kind() != aclfb.RuleKindL2 ||
		rule.ActionsLength() != 1 || !rule.Actions(&action, 0) {
		return nil, status.Error(codes.InvalidArgument, "expected one L2 rule with one action")
	}
	m.Gateway.RecordACL(aclUpdate{Name: string(req.Name()), Action: action.Kind()})
	builder := flatbuffers.NewBuilder(0)
	aclfb.UpdateConfigResponseStart(builder)
	builder.Finish(aclfb.UpdateConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.UpdateConfigResponse](builder), nil
}

// RecordACL remembers the name and action of the received rule.
func (m *pollingGateway) RecordACL(update aclUpdate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.aclUpdates = append(m.aclUpdates, update)
}

// ACLUpdates returns the history of ACL updates on this gateway.
func (m *pollingGateway) ACLUpdates() []aclUpdate {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.aclUpdates)
}

// decapServer keeps the verified updates so the caller can check both families.
type decapServer struct {
	decapfb.UnimplementedDecapServiceServer
	Gateway *pollingGateway
}

func (m decapServer) UpdateConfig(
	ctx context.Context, request *decapfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.UpdateConfigResponse], error) {
	m.Gateway.RecordDecap(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&decapfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[decapfb.UpdateConfigResponse](builder), nil
}

func (m *pollingGateway) RecordDecap(request *decapfb.UpdateConfigRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.decapUpdates = append(m.decapUpdates, request)
}

func (m *pollingGateway) DecapUpdates() []*decapfb.UpdateConfigRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.decapUpdates)
}

// dscpServer records the complete updates sent after each file change.
type dscpServer struct {
	dscpfb.UnimplementedDscpServiceServer
	Gateway *pollingGateway
}

func (m dscpServer) UpdateConfig(
	ctx context.Context, request *dscpfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.UpdateConfigResponse], error) {
	if err := m.Gateway.RecordDSCP(request); err != nil {
		return nil, err
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&dscpfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigResponse](builder), nil
}

// RecordDSCP keeps every attempted update, including refused ones.
func (m *pollingGateway) RecordDSCP(request *dscpfb.UpdateConfigRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dscpUpdates = append(m.dscpUpdates, request)
	return m.failure
}

func (m *pollingGateway) DSCPUpdates() []*dscpfb.UpdateConfigRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.dscpUpdates)
}

// forwardServer retains the most recent request sent by the operator.
type forwardServer struct {
	forwardfb.UnimplementedForwardServiceServer
	update atomic.Pointer[forwardfb.UpdateConfigRequest]
}

func (m *forwardServer) UpdateConfig(
	ctx context.Context, request *forwardfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.UpdateConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&forwardfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.UpdateConfigResponse](builder), nil
}

// l3bServer retains the module configuration as received over gRPC.
type l3bServer struct {
	l3bfb.UnimplementedL3bServiceServer
	update atomic.Pointer[l3bfb.UpdateModuleConfigRequest]
}

func (m *l3bServer) UpdateModuleConfig(
	ctx context.Context, request *l3bfb.UpdateModuleConfigRequest,
) (*xgrpc.FlatBuffer[l3bfb.UpdateModuleConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&l3bfb.UpdateModuleConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.UpdateModuleConfigResponse](builder), nil
}

// nat64Server records the decoded request with its ordered mappings.
type nat64Server struct {
	nat64fb.UnimplementedNAT64ServiceServer
	update atomic.Pointer[nat64fb.UpdateConfigRequest]
}

func (m *nat64Server) UpdateConfig(
	ctx context.Context, request *nat64fb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.UpdateConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&nat64fb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[nat64fb.UpdateConfigResponse](builder), nil
}

// unrdupServer records the decoded request with its ordered peers and endpoints.
type unrdupServer struct {
	unrdupfb.UnimplementedUnrdupServiceServer
	update atomic.Pointer[unrdupfb.UpdateConfigRequest]
}

func (m *unrdupServer) UpdateConfig(
	ctx context.Context, request *unrdupfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.UpdateConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&unrdupfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[unrdupfb.UpdateConfigResponse](builder), nil
}

// fwstateServer records a partial update without losing field presence.
type fwstateServer struct {
	fwstatefb.UnimplementedFWStateServiceServer
	update atomic.Pointer[fwstatefb.UpdateConfigRequest]
}

func (m *fwstateServer) UpdateConfig(
	ctx context.Context, request *fwstatefb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.UpdateConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&fwstatefb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatefb.UpdateConfigResponse](builder), nil
}

// routeMPLSServer keeps the most recent full replacement for inspection.
type routeMPLSServer struct {
	routemplsfb.UnimplementedRouteMPLSServiceServer
	request atomic.Pointer[routemplsfb.CreateConfigRequest]
}

func (m *routeMPLSServer) CreateConfig(
	ctx context.Context, request *routemplsfb.CreateConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.CreateConfigResponse], error) {
	m.request.Store(request)
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.CreateConfigResponse](builder), nil
}

// routeServer records the most recent full FIB replacement.
type routeServer struct {
	routefb.UnimplementedRouteServiceServer
	update atomic.Pointer[routefb.UpdateFIBRequest]
}

func (m *routeServer) UpdateFIB(
	ctx context.Context, request *routefb.UpdateFIBRequest,
) (*xgrpc.FlatBuffer[routefb.UpdateFIBResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routefb.UpdateFIBResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routefb.UpdateFIBResponse](builder), nil
}

// pdumpServer keeps the received patch so the caller can check presence.
type pdumpServer struct {
	pdumpfb.UnimplementedPdumpServiceServer
	update atomic.Pointer[pdumpfb.SetConfigRequest]
}

func (m *pdumpServer) SetConfig(
	ctx context.Context, request *pdumpfb.SetConfigRequest,
) (*xgrpc.FlatBuffer[pdumpfb.SetConfigResponse], error) {
	m.update.Store(request)
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&pdumpfb.SetConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[pdumpfb.SetConfigResponse](builder), nil
}

// startPollingGateway serves module and function updates on a loopback port.
func startPollingGateway(t *testing.T) (*pollingGateway, string) {
	t.Helper()
	gateway := &pollingGateway{functions: map[string]*ynfb.Function{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	ynfb.RegisterGatewayServer(server, gateway)
	ynfb.RegisterFunctionServiceServer(server, gateway)
	decapfb.RegisterDecapServiceServer(server, decapServer{Gateway: gateway})
	dscpfb.RegisterDscpServiceServer(server, dscpServer{Gateway: gateway})
	forwardfb.RegisterForwardServiceServer(server, &gateway.forward)
	l3bfb.RegisterL3bServiceServer(server, &gateway.l3b)
	nat64fb.RegisterNAT64ServiceServer(server, &gateway.nat64)
	unrdupfb.RegisterUnrdupServiceServer(server, &gateway.unrdup)
	vlanfb.RegisterVlanServiceServer(server, &gateway.vlan)
	fwstatefb.RegisterFWStateServiceServer(server, &gateway.fwstate)
	pdumpfb.RegisterPdumpServiceServer(server, &gateway.pdump)
	routemplsfb.RegisterRouteMPLSServiceServer(server, &gateway.mpls)
	routefb.RegisterRouteServiceServer(server, &gateway.route)
	aclfb.RegisterACLServiceServer(server, aclServer{Gateway: gateway})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return gateway, listener.Addr().String()
}

// pollConfig separates a short file-check interval from a long apply interval.
func pollConfig(cfg *operator.Config, endpoint string) *operator.Config {
	cfg.Gateways[0].Endpoint = xcfg.MustNonEmptyString(endpoint)
	cfg.PollInterval = 20 * time.Millisecond
	cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
	cfg.Reconcile.InitialBackoff = xcfg.MustNonZero(time.Hour)
	cfg.Reconcile.MaxBackoff = xcfg.MustNonZero(time.Hour)
	return cfg
}

// runPollingOperator starts the instance and joins its workers at cleanup.
func runPollingOperator(t *testing.T, runnable commonoperator.Runnable) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return runnable.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		err := group.Wait()
		require.True(t, err == nil || errors.Is(err, context.Canceled), "got %v", err)
		require.NoError(t, runnable.Close())
	})
}

// replaceConfig atomically replaces a file while preserving its timestamps.
func replaceConfig(t *testing.T, path, data string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	temporary := path + ".next"
	require.NoError(t, os.WriteFile(temporary, []byte(data), 0o644))
	require.NoError(t, os.Chtimes(temporary, info.ModTime(), info.ModTime()))
	require.NoError(t, os.Rename(temporary, path))
}

// waitForDSCPUpdates includes failed calls when counting attempts.
func waitForDSCPUpdates(t *testing.T, gateway *pollingGateway, count int) []*dscpfb.UpdateConfigRequest {
	t.Helper()
	require.Eventually(t, func() bool { return len(gateway.DSCPUpdates()) >= count }, 5*time.Second, 5*time.Millisecond)
	return gateway.DSCPUpdates()
}

// Test_NewOperator_PollsAtomicReplacement verifies that changing a DSCP mark
// wakes reconciliation even when the file size and timestamp stay the same.
func Test_NewOperator_PollsAtomicReplacement(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	gateway, endpoint := startPollingGateway(t)
	cfg := pollConfig(decodeConfig(t, dscpInstance(path)), endpoint)
	runnable, err := operator.NewOperator(cfg, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	initial := waitForDSCPUpdates(t, gateway, 1)[0]
	require.Equal(t, uint32(1), initial.Config(nil).DscpConfig(nil).Mark())

	replaceConfig(t, path, updatedMark)
	updated := waitForDSCPUpdates(t, gateway, 2)[1]
	require.Equal(t, "dscp0", string(updated.Name()))
	require.Equal(t, uint32(2), updated.Config(nil).DscpConfig(nil).Mark())
}

// Test_NewOperator_PollsWithLoadedDescriptors verifies that the startup
// schema still decodes replacements after its file disappears.
func Test_NewOperator_PollsWithLoadedDescriptors(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	schema := filepath.Join(t.TempDir(), "dscp.bfbs")
	require.NoError(t, os.WriteFile(schema, []byte(dscpfb.DscpService_BinarySchema), 0o600))
	config := decodeConfig(t, fmt.Sprintf(`
name: dscp
gateways:
  - name: gw0
    endpoint: "127.0.0.1:0"
configs:
  - name: dscp0
    method: %s
    file: %s
    descriptors: %s
`, dscpfb.DscpService_UpdateConfig_FullMethodName, path, schema))
	gateway, endpoint := startPollingGateway(t)
	runnable, err := operator.NewOperator(pollConfig(config, endpoint))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	waitForDSCPUpdates(t, gateway, 1)
	require.NoError(t, os.Remove(schema))

	replaceConfig(t, path, updatedMark)
	updated := waitForDSCPUpdates(t, gateway, 2)[1]
	require.Equal(t, "dscp0", string(updated.Name()))
	require.Equal(t, uint32(2), updated.Config(nil).DscpConfig(nil).Mark())
}

// Test_NewOperator_PollingSkipsEquivalentFiles verifies that unchanged bytes
// and formatting-only changes do not trigger extra gateway applies.
func Test_NewOperator_PollingSkipsEquivalentFiles(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	gateway, endpoint := startPollingGateway(t)
	cfg := pollConfig(decodeConfig(t, dscpInstance(path)), endpoint)
	runnable, err := operator.NewOperator(cfg, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	waitForDSCPUpdates(t, gateway, 1)

	for _, data := range []string{initialMark, "# Formatting only.\n" + initialMark} {
		replaceConfig(t, path, data)
		require.Never(t, func() bool { return len(gateway.DSCPUpdates()) > 1 }, 5*cfg.PollInterval, 5*time.Millisecond)
	}
}

// Test_NewOperator_PollingDisabled verifies that the default keeps applying
// the startup request after the file changes.
func Test_NewOperator_PollingDisabled(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	gateway, endpoint := startPollingGateway(t)
	cfg := decodeConfig(t, dscpInstance(path))
	cfg.Gateways[0].Endpoint = xcfg.MustNonEmptyString(endpoint)
	cfg.Reconcile.Interval = xcfg.MustNonZero(20 * time.Millisecond)
	runnable, err := operator.NewOperator(cfg, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
	require.NoError(t, err)
	replaceConfig(t, path, updatedMark)
	runPollingOperator(t, runnable)

	for _, request := range waitForDSCPUpdates(t, gateway, 4) {
		require.Equal(t, uint32(1), request.Config(nil).DscpConfig(nil).Mark())
	}
}

// Test_NewOperator_PollingPreservesSnapshotOnFailure verifies that a bad file
// preserves all prior requests, and fixing it admits the whole new snapshot.
func Test_NewOperator_PollingPreservesSnapshotOnFailure(t *testing.T) {
	cases := []struct {
		name string
		data string
	}{
		{name: "malformed YAML", data: "config: ["},
		{name: "invalid DSCP mark", data: "config: {dscp_config: {mark: invalid}}"},
		{name: "different config name", data: "name: another\n"},
		{name: "file absent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := writeModuleConfig(t, initialMark)
			second := writeModuleConfig(t, initialMark)
			gateway, endpoint := startPollingGateway(t)
			cfg := pollConfig(decodeConfig(t, dscpInstance(first)), endpoint)
			cfg.Reconcile.Interval = xcfg.MustNonZero(20 * time.Millisecond)
			cfg.Configs = append(cfg.Configs, operator.ModuleConfig{
				Name: xcfg.MustNonEmptyString("dscp1"), Method: cfg.Configs[0].Method, File: xcfg.MustNonEmptyString(second),
			})
			core, observed := observer.New(zap.WarnLevel)
			runnable, err := operator.NewOperator(
				cfg, operator.WithLog(zap.New(core)), operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema),
			)
			require.NoError(t, err)
			replaceConfig(t, first, updatedMark)
			if tc.data == "" {
				require.NoError(t, os.Remove(second))
			} else {
				replaceConfig(t, second, tc.data)
			}
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool { return observed.Len() > 0 }, 5*time.Second, 5*time.Millisecond)
			for _, request := range waitForDSCPUpdates(t, gateway, 4) {
				require.Equal(t, uint32(1), request.Config(nil).DscpConfig(nil).Mark())
			}

			require.NoError(t, os.WriteFile(second+".next", []byte(updatedMark), 0o644))
			require.NoError(t, os.Rename(second+".next", second))
			require.Eventually(t, func() bool {
				changed := map[string]bool{}
				for _, request := range gateway.DSCPUpdates() {
					if request.Config(nil).DscpConfig(nil).Mark() == 2 {
						changed[string(request.Name())] = true
					}
				}
				return changed["dscp0"] && changed["dscp1"]
			}, 5*time.Second, 5*time.Millisecond)
		})
	}
}

// Test_NewOperator_PollingPreemptsGatewayBackoff verifies that a file update
// reaches a recovered gateway without waiting for its scheduled retry.
func Test_NewOperator_PollingPreemptsGatewayBackoff(t *testing.T) {
	path := writeModuleConfig(t, initialMark)
	gateway, endpoint := startPollingGateway(t)
	gateway.SetFailure(status.Error(codes.Unavailable, "gateway unavailable"))
	cfg := pollConfig(decodeConfig(t, dscpInstance(path)), endpoint)
	core, observed := observer.New(zap.WarnLevel)
	runnable, err := operator.NewOperator(
		cfg, operator.WithLog(zap.New(core)), operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema),
	)
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	waitForDSCPUpdates(t, gateway, 1)
	require.Eventually(t, func() bool { return observed.Len() > 0 }, 5*time.Second, 5*time.Millisecond)

	gateway.SetFailure(nil)
	replaceConfig(t, path, updatedMark)
	requests := waitForDSCPUpdates(t, gateway, 2)
	require.Equal(t, uint32(2), requests[1].Config(nil).DscpConfig(nil).Mark())
}

// Test_NewOperator_DecapPrefixes verifies that polling accepts CIDR strings
// for both families and preserves the previous update on a family mismatch.
func Test_NewOperator_DecapPrefixes(t *testing.T) {
	path := writeModuleConfig(t, "prefixes4: [192.0.2.1/24]\nprefixes6: ['::ffff:192.0.2.9/120']\n")
	gateway, endpoint := startPollingGateway(t)
	config := decodeConfig(t, moduleInstance("decap", decapfb.DecapService_UpdateConfig_FullMethodName, path))
	core, observed := observer.New(zap.WarnLevel)
	runnable, err := operator.NewOperator(
		pollConfig(config, endpoint), operator.WithLog(zap.New(core)), operator.WithFlatBuffers(decapfb.DecapService_BinarySchema),
	)
	require.NoError(t, err)
	runPollingOperator(t, runnable)

	checkUpdate := func(count int, network4, network6 string) {
		t.Helper()
		require.Eventually(t, func() bool { return len(gateway.DecapUpdates()) == count }, 5*time.Second, 5*time.Millisecond)
		request := gateway.DecapUpdates()[count-1]
		require.Equal(t, "decap0", string(request.Name()))
		prefixes4, prefixes6, err := decapfb.ReadPrefixes(request)
		require.NoError(t, err)
		require.Equal(t, []netip.Prefix{netip.MustParsePrefix(network4)}, prefixes4)
		require.Equal(t, []netip.Prefix{netip.MustParsePrefix(network6)}, prefixes6)
	}
	checkUpdate(1, "192.0.2.0/24", "::ffff:192.0.2.0/120")
	replaceConfig(t, path, "prefixes4: ['::ffff:192.0.2.1/128']\n")
	require.Eventually(t, func() bool { return observed.Len() > 0 }, 5*time.Second, 5*time.Millisecond)
	require.Len(t, gateway.DecapUpdates(), 1)
	replaceConfig(t, path, "name: decap0\nprefixes4: [10.0.0.0/8]\nprefixes6: [2001:db8:1::ab/48]\n")
	checkUpdate(2, "10.0.0.0/8", "2001:db8:1::/48")
}

// Test_NewOperator_DecapInvalidPrefixes verifies that malformed entries
// cannot silently turn into default routes during startup.
func Test_NewOperator_DecapInvalidPrefixes(t *testing.T) {
	for _, tc := range []struct {
		name, data, field string
	}{
		{"empty mapping", "prefixes4: [{}]", "prefixes4"},
		{"IPv4 in IPv6 list", "prefixes6: [192.0.2.0/24]", "prefixes6"},
		{"IPv6 without length", "prefixes6: [2001:db8::1]", "prefixes6"},
		{"prefix length too large", "prefixes4: [192.0.2.0/33]", "prefixes4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, tc.data)
			config := decodeConfig(t, moduleInstance("decap", decapfb.DecapService_UpdateConfig_FullMethodName, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(decapfb.DecapService_BinarySchema))
			require.ErrorContains(t, err, tc.field+": [0]")
		})
	}
}

// Test_NewOperator_DSCPPrefixes verifies that both schema sources accept
// legacy and explicit destination names and ignore unknown YAML keys.
func Test_NewOperator_DSCPPrefixes(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			path := writeModuleConfig(t, `
future: true
config:
  source_prefixes4: [10.0.0.1/8]
  source_prefixes6: [2001:db8:1::1/48]
  prefixes4: [192.0.2.1/24]
  destination_prefixes6: ['::ffff:192.0.2.1/120']
  future: {prefixes: [198.51.100.0/24]}
  dscp_config: {flag: 2, mark: 46, future: null}
`)
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("dscp", dscpfb.DscpService_UpdateConfig_FullMethodName, path))
			var options []operator.Option
			if source == "external" {
				schema := filepath.Join(t.TempDir(), "dscp.bfbs")
				require.NoError(t, os.WriteFile(schema, []byte(dscpfb.DscpService_BinarySchema), 0o600))
				config.Configs[0].Descriptors = schema
			} else {
				options = append(options, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
			}
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)

			waitForUpdate := func(count int) dscpfb.Settings {
				t.Helper()
				require.Eventually(t, func() bool { return len(gateway.DSCPUpdates()) == count }, 5*time.Second, 5*time.Millisecond)
				request := gateway.DSCPUpdates()[count-1]
				require.Equal(t, "dscp0", string(request.Name()))
				settings, err := dscpfb.ReadConfig(request.Config(nil))
				require.NoError(t, err)
				return settings
			}
			first := waitForUpdate(1)
			require.Equal(t, dscpfb.Settings{
				SourcePrefixes4:      []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
				SourcePrefixes6:      []netip.Prefix{netip.MustParsePrefix("2001:db8:1::/48")},
				DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
				DestinationPrefixes6: []netip.Prefix{netip.MustParsePrefix("::ffff:192.0.2.0/120")},
				Flag:                 2, Mark: 46,
			}, first)
			replaceConfig(t, path, `
name: dscp0
config:
  destination_prefixes4: [198.51.100.0/24]
  prefixes6: [2001:db8:2::/48]
`)
			second := waitForUpdate(2)
			require.Empty(t, second.SourcePrefixes4)
			require.Empty(t, second.SourcePrefixes6)
			require.Equal(t, []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}, second.DestinationPrefixes4)
			require.Equal(t, []netip.Prefix{netip.MustParsePrefix("2001:db8:2::/48")}, second.DestinationPrefixes6)
			require.Zero(t, second.Flag)
			require.Zero(t, second.Mark)
		})
	}
}

// Test_NewOperator_DSCPInvalidAliases verifies that destination keys
// cannot overlap, even with empty values, or bypass CIDR validation.
func Test_NewOperator_DSCPInvalidAliases(t *testing.T) {
	for _, tc := range []struct {
		name, fields, message string
	}{
		{
			"empty explicit destination", "prefixes4: [192.0.2.0/24], destination_prefixes4: []",
			`both "prefixes4" and "destination_prefixes4" are specified`,
		},
		{
			"null legacy destination", "prefixes6: null, destination_prefixes6: [2001:db8::/32]",
			`both "prefixes6" and "destination_prefixes6" are specified`,
		},
		{"IPv6 in IPv4 alias", "prefixes4: [2001:db8::/32]", "destination_prefixes4: [0]"},
		{"IPv4 in IPv6 alias", "prefixes6: [192.0.2.0/24]", "destination_prefixes6: [0]"},
		{"scalar as list", "prefixes4: 17", "destination_prefixes4: expected a sequence"},
		{"null in list", "prefixes6: [null]", "config.prefixes6[0] is null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, "config: {"+tc.fields+"}\n")
			config := decodeConfig(t, moduleInstance("dscp", dscpfb.DscpService_UpdateConfig_FullMethodName, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// Test_NewOperator_ForwardNetworks verifies that both schema sources
// preserve host, CIDR and explicit mask syntax in the YAML rule list.
func Test_NewOperator_ForwardNetworks(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			path := writeModuleConfig(t, `
defaults: &action {target: port1, mode: OUT}
rules:
  - action: {<<: *action, counter: picked}
    sources4: [192.0.2.9/24, 198.51.100.1]
    sources6: ["2001:db8:0:0:1234::/ffff:ffff:0:0:ffff::"]
    destinations4: [10.1.1.1/255.0.0.0]
    destinations6: ["::/0"]
  - action: {mode: 1}
`)
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("forward", forwardfb.ForwardService_UpdateConfig_FullMethodName, path))
			var options []operator.Option
			if source == "external" {
				schema := filepath.Join(t.TempDir(), "forward.bfbs")
				require.NoError(t, os.WriteFile(schema, []byte(forwardfb.ForwardService_BinarySchema), 0o600))
				config.Configs[0].Descriptors = schema
			} else {
				options = append(options, operator.WithFlatBuffers(forwardfb.ForwardService_BinarySchema))
			}
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool {
				return gateway.forward.update.Load() != nil
			}, 5*time.Second, 5*time.Millisecond)

			request := gateway.forward.update.Load().UnPack()
			require.Equal(t, "forward0", request.Name)
			require.Len(t, request.Rules, 2)
			rule := request.Rules[0]
			require.Equal(t, &forwardfb.ActionT{
				Target: "port1", Mode: forwardfb.ForwardModeOUT, Counter: "picked",
			}, rule.Action)
			require.Len(t, rule.Sources4, 2)
			require.Equal(t, uint32(0xc0000200), rule.Sources4[0].Addr.Addr)
			require.Equal(t, uint32(0xffffffff), rule.Sources4[1].Mask.Addr)
			require.Len(t, rule.Sources6, 1)
			require.Equal(t, uint64(0xffff000000000000), rule.Sources6[0].Mask.Lo)
			require.Len(t, rule.Destinations4, 1)
			require.Equal(t, uint32(0xff000000), rule.Destinations4[0].Mask.Addr)
			require.Len(t, rule.Destinations6, 1)
			require.Zero(t, rule.Destinations6[0].Mask.Hi)
			require.Equal(t, forwardfb.ForwardModeIN, request.Rules[1].Action.Mode)
		})
	}
}

// Test_NewOperator_L3BNestedRules checks service bindings with either schema source.
func Test_NewOperator_L3BNestedRules(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			path := writeModuleConfig(t, `
config:
  name: l3b0
  services:
    members:
      - service: {name: frontend, incarnation: [1, 2]}
        membership_revision: [3, 4]
        future: true
  excluded_vips:
    - address: [192, 0, 2, 1]
    - address: [32, 1, 13, 184, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1]
expected_token: [5, 6]
`)
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("l3b", l3bfb.L3bService_UpdateModuleConfig_FullMethodName, path))
			var options []operator.Option
			if source == "external" {
				schema := filepath.Join(t.TempDir(), "l3b.bfbs")
				require.NoError(t, os.WriteFile(schema, []byte(l3bfb.L3bService_BinarySchema), 0o600))
				config.Configs[0].Descriptors = schema
			} else {
				options = append(options, operator.WithFlatBuffers(l3bfb.L3bService_BinarySchema))
			}
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool {
				return gateway.l3b.update.Load() != nil
			}, 5*time.Second, 5*time.Millisecond)

			request := gateway.l3b.update.Load()
			require.NoError(t, request.Validate())
			module := request.Config(nil).UnPack()
			require.Equal(t, "l3b0", module.Name)
			require.Len(t, module.Services.Members, 1)
			link := module.Services.Members[0]
			require.Equal(t, "frontend", link.Service.Name)
			require.Equal(t, []byte{1, 2}, link.Service.Incarnation)
			require.Equal(t, []byte{3, 4}, link.MembershipRevision)
			require.Len(t, module.ExcludedVips, 2)
			require.Equal(t, []byte{192, 0, 2, 1}, module.ExcludedVips[0].Address)
			require.Equal(t, []byte{32, 1, 13, 184, 15: 1}, module.ExcludedVips[1].Address)
		})
	}
}

// Test_NewOperator_ForwardInvalidRule verifies that an empty mapping
// cannot silently turn into a match-all network.
func Test_NewOperator_ForwardInvalidRule(t *testing.T) {
	for _, tc := range []struct {
		name, rule, field string
	}{
		{"empty mapping", "sources4: [{}]", "sources4: [0]"},
		{"wrong family", "destinations6: [192.0.2.1]", "destinations6: [0]"},
		{"unknown mode", "action: {mode: 3}", "mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, "rules: [{"+tc.rule+"}]")
			config := decodeConfig(t, moduleInstance("forward", forwardfb.ForwardService_UpdateConfig_FullMethodName, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(forwardfb.ForwardService_BinarySchema))
			require.ErrorContains(t, err, tc.field)
		})
	}
}

// Test_NewOperator_MirrorNetworks verifies that all four network fields
// in the linked schema accept the text printed by the CLI.
func Test_NewOperator_MirrorNetworks(t *testing.T) {
	path := writeModuleConfig(t, `
rules:
  - action: {target: port1, mode: OUT}
    devices: [{name: port0}]
    vlan_ranges: [{from: 0, to: 4095}]
    sources4: [192.0.2.0/24]
    sources6: ["2001:db8::/ffff:ffff:ffff:0:ffff::"]
    destinations4: [0.0.0.0/0]
    destinations6: ["::/0"]
`)
	config := decodeConfig(t, moduleInstance("mirror", mirrorfb.MirrorService_UpdateConfig_FullMethodName, path))
	runnable, err := operator.NewOperator(config, operator.WithFlatBuffers(mirrorfb.MirrorService_BinarySchema))
	require.NoError(t, err)
	require.NoError(t, runnable.Close())
}

// Test_NewOperator_NAT64Mappings verifies that both schema sources
// preserve address strings, zero addresses and the explicit MTU pair.
func Test_NewOperator_NAT64Mappings(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			path := writeModuleConfig(t, `
config:
  prefixes: ["2001:db8::1/96", "64:ff9b::/96"]
  mappings:
    - {ipv4: 192.0.2.1, ipv6: "2001:db8:1:2:3:4:5:6", prefix_index: 1}
    - {ipv4: 0.0.0.0, ipv6: "::"}
  mtu: {}
  drop_unknown_mapping: true
`)
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("nat64", nat64fb.NAT64Service_UpdateConfig_FullMethodName, path))
			var options []operator.Option
			if source == "external" {
				schema := filepath.Join(t.TempDir(), "nat64.bfbs")
				require.NoError(t, os.WriteFile(schema, []byte(nat64fb.NAT64Service_BinarySchema), 0o600))
				config.Configs[0].Descriptors = schema
			} else {
				options = append(options, operator.WithFlatBuffers(nat64fb.NAT64Service_BinarySchema))
			}
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool {
				return gateway.nat64.update.Load() != nil
			}, 5*time.Second, 5*time.Millisecond)

			request := gateway.nat64.update.Load()
			require.Equal(t, "nat640", string(request.Name()))
			settings, err := nat64fb.ReadConfig(request.Config(nil))
			require.NoError(t, err)
			require.Len(t, settings.Mappings, 2)
			require.Equal(t, netip.MustParseAddr("192.0.2.1"), settings.Mappings[0].IPv4)
			require.Equal(t, netip.MustParseAddr("2001:db8:1:2:3:4:5:6"), settings.Mappings[0].IPv6)
			require.Equal(t, uint32(1), settings.Mappings[0].PrefixIndex)
			require.Equal(t, netip.IPv4Unspecified(), settings.Mappings[1].IPv4)
			require.Equal(t, netip.IPv6Unspecified(), settings.Mappings[1].IPv6)
			require.Zero(t, settings.Mappings[1].PrefixIndex)
			require.Zero(t, settings.IPv4MTU)
			require.Zero(t, settings.IPv6MTU)
			require.True(t, settings.DropUnknownMapping)
		})
	}
}

// Test_NewOperator_NAT64InvalidAddress verifies that a missing or invalid
// address cannot become the valid all-zero address in an inline mapping.
func Test_NewOperator_NAT64InvalidAddress(t *testing.T) {
	for _, tc := range []struct {
		name, mapping, field string
	}{
		{"missing IPv4", `ipv6: "::"`, "ipv4"},
		{"null IPv6", "ipv4: 192.0.2.1, ipv6: null", "ipv6"},
		{"object in place of text", `ipv4: {}, ipv6: "::"`, "ipv4"},
		{"wrong IPv4 family", `ipv4: "::ffff:192.0.2.1", ipv6: "::"`, "ipv4"},
		{"wrong IPv6 family", "ipv4: 192.0.2.1, ipv6: 192.0.2.2", "ipv6"},
		{"scoped IPv6 address", `ipv4: 192.0.2.1, ipv6: "fe80::1%eth0"`, "ipv6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, "config: {mappings: [{"+tc.mapping+"}]}")
			config := decodeConfig(t, moduleInstance("nat64", nat64fb.NAT64Service_UpdateConfig_FullMethodName, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(nat64fb.NAT64Service_BinarySchema))
			require.ErrorContains(t, err, "mappings: [0]: "+tc.field)
		})
	}
}

// Test_NewOperator_RouteMPLS verifies that both CIDR families and the
// tunnel endpoints are decoded from strings with the entry name bound.
func Test_NewOperator_RouteMPLS(t *testing.T) {
	path := writeModuleConfig(t, `
rules:
  - prefix: 10.1.2.3/8
    nexthop: {kind: ACTION_KIND_TUNNEL, source_ip: 192.0.2.1, destination_ip: 192.0.2.2, label: 1048575, weight: 1}
  - prefix: "2001:db8:1::1/48"
    nexthop: {kind: 1, source_ip: "2001:db8::1", destination_ip: "2001:db8::2", weight: 3}
`)
	gateway, endpoint := startPollingGateway(t)
	config := decodeConfig(t, moduleInstance("route-mpls", routemplsfb.RouteMPLSService_CreateConfig_FullMethodName, path))
	runnable, err := operator.NewOperator(
		pollConfig(config, endpoint), operator.WithFlatBuffers(routemplsfb.RouteMPLSService_BinarySchema),
	)
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	require.Eventually(t, func() bool { return gateway.mpls.request.Load() != nil }, 5*time.Second, 5*time.Millisecond)
	request := gateway.mpls.request.Load()
	require.Equal(t, "route-mpls0", string(request.Name()))
	require.Equal(t, 2, request.RulesLength())
	for idx, expected := range []struct {
		network, source, destination string
		label                        uint32
		weight                       uint64
	}{
		{"10.0.0.0/8", "192.0.2.1", "192.0.2.2", 1048575, 1},
		{"2001:db8:1::/48", "2001:db8::1", "2001:db8::2", 0, 3},
	} {
		var rule routemplsfb.Rule
		require.True(t, request.Rules(&rule, idx))
		prefix, err := rule.Prefix(nil).ToPrefix()
		require.NoError(t, err)
		require.Equal(t, netip.MustParsePrefix(expected.network), prefix)
		path := rule.Nexthop(nil)
		source, destination, err := path.TunnelEndpoints()
		require.NoError(t, err)
		require.Equal(t, netip.MustParseAddr(expected.source), source)
		require.Equal(t, netip.MustParseAddr(expected.destination), destination)
		require.Equal(t, routemplsfb.ActionKindACTION_KIND_TUNNEL, path.Kind())
		require.Equal(t, expected.label, path.Label())
		require.Equal(t, expected.weight, path.Weight())
	}
}

// Test_NewOperator_RouteMPLSInvalidPrefix verifies that a non-CIDR value
// cannot silently produce a rule with no selected address family.
func Test_NewOperator_RouteMPLSInvalidPrefix(t *testing.T) {
	path := writeModuleConfig(t, "rules: [{prefix: 192.0.2.1/33}]")
	config := decodeConfig(t, moduleInstance("route-mpls", routemplsfb.RouteMPLSService_CreateConfig_FullMethodName, path))
	_, err := operator.NewOperator(config, operator.WithFlatBuffers(routemplsfb.RouteMPLSService_BinarySchema))
	require.ErrorContains(t, err, "prefix")
}

// Test_NewOperator_RouteFIB verifies that both default ranges and a
// direct host reach the gateway with their MAC addresses in network order.
func Test_NewOperator_RouteFIB(t *testing.T) {
	path := writeModuleConfig(t, `
module_name: route0
entries:
  - range: {start: '0.0.0.0', end: '255.255.255.255'}
    nexthops:
      - &drop
        device: blackhole
        counter: nexthop_blackhole
        src_mac: '02:00:00:00:00:01'
        dst_mac: '02:00:00:00:00:02'
  - range: {start: '::', end: 'ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff'}
    nexthops: [*drop]
hosts:
  - address: '2001:db8::1'
    nexthop: {device: eth0, src_mac: '02:00:00:00:00:01', dst_mac: '02:00:00:00:00:03'}
`)
	gateway, endpoint := startPollingGateway(t)
	config := decodeConfig(t, moduleInstance("route", routefb.RouteService_UpdateFIB_FullMethodName, path))
	runnable, err := operator.NewOperator(pollConfig(config, endpoint), operator.WithFlatBuffers(routefb.RouteService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	require.Eventually(t, func() bool { return gateway.route.update.Load() != nil }, 5*time.Second, 5*time.Millisecond)
	request := gateway.route.update.Load()
	require.NoError(t, request.Validate())
	require.Equal(t, "route0", string(request.ModuleName()))
	require.Equal(t, 2, request.EntriesLength())
	for idx, bounds := range [][2]string{{"0.0.0.0", "255.255.255.255"}, {"::", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}} {
		var entry routefb.FIBEntry
		require.True(t, request.Entries(&entry, idx))
		start, end, err := entry.Range(nil).ToRange()
		require.NoError(t, err)
		require.Equal(t, bounds, [2]string{start.String(), end.String()})
		var hop routefb.FIBNexthop
		require.True(t, entry.Nexthops(&hop, 0))
		require.Equal(t, "blackhole", string(hop.Device()))
		require.Equal(t, "nexthop_blackhole", string(hop.Counter()))
		require.Equal(t, [6]byte{2, 0, 0, 0, 0, 1}, hop.SrcMac(nil).EUI48())
		require.Equal(t, [6]byte{2, 0, 0, 0, 0, 2}, hop.DstMac(nil).EUI48())
	}
	var host routefb.FIBHost
	require.True(t, request.Hosts(&host, 0))
	address, err := host.Address(nil).ToAddr()
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddr("2001:db8::1"), address)
	hop := host.Nexthop(nil)
	require.Equal(t, "eth0", string(hop.Device()))
	require.Equal(t, [6]byte{2, 0, 0, 0, 0, 1}, hop.SrcMac(nil).EUI48())
	require.Equal(t, [6]byte{2, 0, 0, 0, 0, 3}, hop.DstMac(nil).EUI48())
	require.Empty(t, hop.Counter())
}

// Test_NewOperator_PdumpPartialUpdate verifies that a patch clears the
// filter and rate while keeping the ring binding and packet length.
func Test_NewOperator_PdumpPartialUpdate(t *testing.T) {
	path := writeModuleConfig(t, `config: {filter: "", mode: 0, rate_pps: 0}`)
	gateway, endpoint := startPollingGateway(t)
	config := decodeConfig(t, moduleInstance("pdump", pdumpfb.PdumpService_SetConfig_FullMethodName, path))
	runnable, err := operator.NewOperator(pollConfig(config, endpoint), operator.WithFlatBuffers(pdumpfb.PdumpService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	require.Eventually(t, func() bool {
		return gateway.pdump.update.Load() != nil
	}, 5*time.Second, 5*time.Millisecond)

	request := gateway.pdump.update.Load()
	require.NoError(t, request.Validate())
	require.Equal(t, "pdump0", string(request.Name()))
	patch := request.Config(nil)
	require.NotNil(t, patch.Filter())
	require.Empty(t, patch.Filter())
	require.Equal(t, new(uint32(0)), patch.Mode())
	require.Nil(t, patch.Snaplen())
	require.Nil(t, patch.RingName())
	require.Equal(t, new(uint64(0)), patch.RatePps())
}

// Test_NewOperator_FWStatePartialUpdate verifies that explicit zeroes
// and empty map names survive alongside omitted settings.
func Test_NewOperator_FWStatePartialUpdate(t *testing.T) {
	path := writeModuleConfig(t, `
map_name_v4: ""
sync_config:
  endpoints:
    - {src_addr: "2001:db8::1", dst_addr: "ff02::1", port: 9999}
  listeners:
    - {dst_addr: "2001:db8::2", port: 10000}
  tcp: 0
  udp: 60000000000
  default: 10
  sync_mtu: 0
`)
	gateway, endpoint := startPollingGateway(t)
	config := decodeConfig(t, moduleInstance("fwstate", fwstatefb.FWStateService_UpdateConfig_FullMethodName, path))
	runnable, err := operator.NewOperator(pollConfig(config, endpoint), operator.WithFlatBuffers(fwstatefb.FWStateService_BinarySchema))
	require.NoError(t, err)
	runPollingOperator(t, runnable)
	require.Eventually(t, func() bool {
		return gateway.fwstate.update.Load() != nil
	}, 5*time.Second, 5*time.Millisecond)

	request := gateway.fwstate.update.Load()
	require.NoError(t, request.Validate())
	require.Equal(t, "fwstate0", string(request.Name()))
	require.NotNil(t, request.MapNameV4())
	require.Empty(t, request.MapNameV4())
	require.Nil(t, request.MapNameV6())
	settings := request.SyncConfig(nil)
	require.Equal(t, new(uint64(0)), settings.Tcp())
	require.Equal(t, new(uint64(60e9)), settings.Udp())
	require.Equal(t, new(uint64(10)), settings.Default())
	require.Equal(t, new(uint32(0)), settings.SyncMtu())
	require.Nil(t, settings.SyncSuppressTimeout())
	var destination fwstatefb.SyncEndpoint
	require.True(t, settings.Endpoints(&destination, 0))
	require.Equal(t, netip.MustParseAddr("2001:db8::1"), destination.SrcAddr(nil).ToAddr())
	require.Equal(t, netip.MustParseAddr("ff02::1"), destination.DstAddr(nil).ToAddr())
	require.Equal(t, uint32(9999), destination.Port())
	var listener fwstatefb.SyncListenEndpoint
	require.True(t, settings.Listeners(&listener, 0))
	require.Equal(t, netip.MustParseAddr("2001:db8::2"), listener.DstAddr(nil).ToAddr())
	require.Equal(t, uint32(10000), listener.Port())
}

// Test_NewOperator_UnrdupServices verifies that linked and external schemas
// preserve the order of mixed-family peers and the selected transports.
func Test_NewOperator_UnrdupServices(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			path := writeModuleConfig(t, `
config:
  source_v4: 10.0.0.1/32
  source_v6: "2001:db8:a::1/128"
  services:
    - vip: 192.0.2.1
      ingress: port0
      module_incarnation: [1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1]
      fanout_rate: 1
      fanout_burst: 2
      locals: []
      peers: [10.0.0.10, "2001:db8:b::11"]
      endpoints: [{port: 443, vs_incarnation: [1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1], protocol: PROTOCOL_TCP}, {port: 53, vs_incarnation: [1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1], protocol: 2}]
`)
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("unrdup", unrdupfb.UnrdupService_UpdateConfig_FullMethodName, path))
			var options []operator.Option
			if source == "external" {
				schema := filepath.Join(t.TempDir(), "unrdup.bfbs")
				require.NoError(t, os.WriteFile(schema, []byte(unrdupfb.UnrdupService_BinarySchema), 0o600))
				config.Configs[0].Descriptors = schema
			} else {
				options = append(options, operator.WithFlatBuffers(unrdupfb.UnrdupService_BinarySchema))
			}
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool {
				return gateway.unrdup.update.Load() != nil
			}, 5*time.Second, 5*time.Millisecond)

			request := gateway.unrdup.update.Load()
			require.Equal(t, "unrdup0", string(request.Name()))
			settings, err := unrdupfb.ReadConfig(request.Config(nil))
			require.NoError(t, err)
			require.Equal(t, "10.0.0.1/32", settings.SourceV4.String())
			require.Equal(t, "2001:db8:a::1/128", settings.SourceV6.String())
			require.Len(t, settings.Services, 1)
			service := settings.Services[0]
			require.Equal(t, netip.MustParseAddr("192.0.2.1"), service.VIP)
			require.Equal(t, []netip.Addr{
				netip.MustParseAddr("10.0.0.10"), netip.MustParseAddr("2001:db8:b::11"),
			}, service.Peers)
			require.Equal(t, []*unrdupfb.EndpointT{
				{VsIncarnation: []byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, Port: 443, Protocol: unrdupfb.ProtocolPROTOCOL_TCP}, {VsIncarnation: []byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, Port: 53, Protocol: unrdupfb.ProtocolPROTOCOL_UDP},
			}, request.Config(nil).UnPack().Services[0].Endpoints)
		})
	}
}

// Test_NewOperator_UnrdupInvalidService verifies that invalid address
// strings and unknown transports fail at the offending field.
func Test_NewOperator_UnrdupInvalidService(t *testing.T) {
	for _, tc := range []struct {
		name, service, field string
	}{
		{"scoped VIP", `vip: "fe80::1%eth0"`, "vip"},
		{"object in place of text", `vip: {addr: [192, 0, 2, 1]}`, "vip"},
		{"invalid peer", `peers: [10.0.0.1, 123]`, "peers: [1]"},
		{"prefix instead of address", `peers: [192.0.2.1/24]`, "peers: [0]"},
		{"unknown transport", `endpoints: [{port: 443, protocol: 257}]`, "endpoints: [0]: protocol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, "config: {services: [{"+tc.service+"}]}")
			config := decodeConfig(t, moduleInstance("unrdup", unrdupfb.UnrdupService_UpdateConfig_FullMethodName, path))
			_, err := operator.NewOperator(config, operator.WithFlatBuffers(unrdupfb.UnrdupService_BinarySchema))
			require.ErrorContains(t, err, "services: [0]: "+tc.field)
		})
	}
}

// Test_NewOperator_IncompatibleAddress verifies that a different address
// type with the same name cannot use the built-in byte vector encoder.
func Test_NewOperator_IncompatibleAddress(t *testing.T) {
	data := []byte(unrdupfb.UnrdupService_BinarySchema)
	schema := reflection.GetRootAsSchema(data, 0)
	var address reflection.Object
	require.True(t, schema.ObjectsByKey(&address, "common.commonfb.v1.IPAddress"))
	var field reflection.Field
	require.True(t, address.FieldsByKey(&field, "addr"))
	require.True(t, field.Type(nil).MutateElement(reflection.BaseTypeByte))
	path := writeModuleConfig(t, "config: {services: [{vip: 192.0.2.1}]}")
	config := decodeConfig(t, moduleInstance("unrdup", unrdupfb.UnrdupService_UpdateConfig_FullMethodName, path))
	_, err := operator.NewOperator(config, operator.WithFlatBuffers(string(data)))
	require.ErrorContains(t, err, "incompatible IP address layout")
}

// Test_NewOperator_ACLNetworkMapping verifies that the shared network
// struct still accepts mappings on fields without a YAML string attribute.
func Test_NewOperator_ACLNetworkMapping(t *testing.T) {
	path := writeModuleConfig(t, `
rules:
  - kind: L3
    actions: [{kind: Pass}]
    sources4: [{addr: {addr: 3221225984}, mask: {addr: 4294967040}}]
`)
	config := decodeConfig(t, moduleInstance("acl", aclfb.ACLService_UpdateConfig_FullMethodName, path))
	runnable, err := operator.NewOperator(config, operator.WithFlatBuffers(aclfb.ACLService_BinarySchema))
	require.NoError(t, err)
	require.NoError(t, runnable.Close())
}

// Test_NewOperator_MultipleSchemas verifies that a conflicting ACL name
// holds back a DSCP change until both updates can be published together.
func Test_NewOperator_MultipleSchemas(t *testing.T) {
	for _, source := range []string{"linked", "external"} {
		t.Run(source, func(t *testing.T) {
			first := writeModuleConfig(t, initialMark)
			second := writeModuleConfig(t, "rules: [{kind: L2, actions: [{kind: Deny}]}]\n")
			gateway, endpoint := startPollingGateway(t)
			cfg := pollConfig(decodeConfig(t, dscpInstance(first)), endpoint)
			config := operator.ModuleConfig{
				Name:   xcfg.MustNonEmptyString("edge"),
				Method: xcfg.MustNonEmptyString(aclfb.ACLService_UpdateConfig_FullMethodName),
				File:   xcfg.MustNonEmptyString(second),
			}
			core, observed := observer.New(zap.WarnLevel)
			options := []operator.Option{
				operator.WithLog(zap.New(core)),
				operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema),
			}
			if source == "external" {
				config.Descriptors = filepath.Join(t.TempDir(), "acl.bfbs")
				require.NoError(t, os.WriteFile(config.Descriptors, []byte(aclfb.ACLService_BinarySchema), 0o600))
			} else {
				options = append(options, operator.WithFlatBuffers(aclfb.ACLService_BinarySchema))
			}
			cfg.Configs = append(cfg.Configs, config)
			runnable, err := operator.NewOperator(cfg, options...)
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool {
				return len(gateway.DSCPUpdates()) == 1 && len(gateway.ACLUpdates()) == 1
			}, 5*time.Second, 5*time.Millisecond)
			initial := aclUpdate{Name: "edge", Action: aclfb.ActionKindDeny}
			require.Equal(t, []aclUpdate{initial}, gateway.ACLUpdates())
			require.Equal(t, uint32(1), gateway.DSCPUpdates()[0].Config(nil).DscpConfig(nil).Mark())

			const updated = "rules: [{kind: L2, actions: [{kind: Pass}]}]\n"
			replaceConfig(t, second, "name: other\n"+updated)
			replaceConfig(t, first, updatedMark)
			require.Eventually(t, func() bool {
				return observed.Len() >= 2
			}, 5*time.Second, 5*time.Millisecond)
			require.Len(t, gateway.DSCPUpdates(), 1)
			require.Equal(t, []aclUpdate{initial}, gateway.ACLUpdates())
			replaceConfig(t, second, "name: edge\n"+updated)
			require.Eventually(t, func() bool {
				return len(gateway.DSCPUpdates()) == 2 && len(gateway.ACLUpdates()) == 2
			}, 5*time.Second, 5*time.Millisecond)
			require.Equal(t, []aclUpdate{initial, {Name: "edge", Action: aclfb.ActionKindPass}}, gateway.ACLUpdates())
			require.Equal(t, uint32(2), gateway.DSCPUpdates()[1].Config(nil).DscpConfig(nil).Mark())
		})
	}
}

// Test_NewOperator_ExternalSchemaWins verifies that an explicit schema
// cannot silently fall back to a linked method.
func Test_NewOperator_ExternalSchemaWins(t *testing.T) {
	cfg := decodeConfig(t, dscpInstance(writeModuleConfig(t, "{}")))
	path := filepath.Join(t.TempDir(), "external.bfbs")
	cfg.Configs[0].Descriptors = path
	require.NoError(t, os.WriteFile(path, []byte(aclfb.ACLService_BinarySchema), 0o600))
	_, err := operator.NewOperator(cfg, operator.WithFlatBuffers(dscpfb.DscpService_BinarySchema))
	require.ErrorContains(t, err, "not in schema")
	cfg.Configs[0].Method = xcfg.MustNonEmptyString(aclfb.ACLService_UpdateConfig_FullMethodName)
	require.NoError(t, os.WriteFile(path, []byte("truncated"), 0o600))
	_, err = operator.NewOperator(cfg, operator.WithFlatBuffers(aclfb.ACLService_BinarySchema))
	require.ErrorContains(t, err, "invalid FlatBuffers binary schema")
}

// vlanServer records the default and overrides received by the gateway.
type vlanServer struct {
	vlanfb.UnimplementedVlanServiceServer
	update atomic.Pointer[vlanfb.UpdateConfigRequestT]
}

func (m *vlanServer) UpdateConfig(
	ctx context.Context, request *vlanfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[vlanfb.UpdateConfigResponse], error) {
	m.update.Store(request.UnPack())
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&vlanfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.UpdateConfigResponse](builder), nil
}

// Test_NewOperator_VLANDeviceTags verifies that a linked schema preserves
// explicit stripping and distinguishes it from an omitted default.
func Test_NewOperator_VLANDeviceTags(t *testing.T) {
	for _, tc := range []struct {
		name, defaults string
		want           *uint16
	}{
		{"pass unmatched", "", nil},
		{"strip unmatched", "tci: 0\n", new(uint16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeModuleConfig(t, tc.defaults+"devices: [{device: blue, tci: 65535}, {device: red, tci: 0}]")
			gateway, endpoint := startPollingGateway(t)
			config := decodeConfig(t, moduleInstance("vlan", vlanfb.VlanService_UpdateConfig_FullMethodName, path))
			runnable, err := operator.NewOperator(pollConfig(config, endpoint), operator.WithFlatBuffers(vlanfb.VlanService_BinarySchema))
			require.NoError(t, err)
			runPollingOperator(t, runnable)
			require.Eventually(t, func() bool { return gateway.vlan.update.Load() != nil }, 5*time.Second, 5*time.Millisecond)
			require.Equal(t, &vlanfb.UpdateConfigRequestT{
				Name: "vlan0", Tci: tc.want, Devices: []*vlanfb.DeviceTagT{{Device: "blue", Tci: 65535}, {Device: "red"}},
			}, gateway.vlan.update.Load())
		})
	}
}
