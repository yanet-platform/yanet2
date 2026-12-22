//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type cliGatewayBackend struct {
	l3b.BackendV2
	changeToken  atomic.Bool
	changeParent atomic.Bool
	mutations    atomic.Int32
	runtimeReads atomic.Int32
}

func (m *cliGatewayBackend) UpdateRealServerState(ctx context.Context, req *pb.UpdateRealServerStateRequest) (*pb.UpdateRealServerStateResponse, error) {
	m.mutations.Add(1)
	return m.BackendV2.UpdateRealServerState(ctx, req)
}

func (m *cliGatewayBackend) ListSessions(ctx context.Context, req *pb.ListSessionsRequest) (*pb.ListSessionsResponse, error) {
	m.runtimeReads.Add(1)
	if m.changeParent.Load() {
		req.Limit = 1
	}
	reply, err := m.BackendV2.ListSessions(ctx, req)
	if err == nil && m.changeParent.Load() && len(req.Cursor) != 0 {
		reply.Page.Batches[0].Service.Incarnation = []byte("changed")
	}
	if err == nil && m.changeToken.Load() {
		reply.Page.Batches[0].Accepted.Token = []byte("changed")
	}
	return reply, err
}

func (m *cliGatewayBackend) CreateService(ctx context.Context, req *pb.CreateServiceRequest) (*pb.CreateServiceResponse, error) {
	resp, err := m.BackendV2.CreateService(ctx, req)
	if err == nil && req.Name == "lost" {
		return nil, status.Error(codes.Unavailable, "reply lost after acceptance")
	}
	return resp, err
}

func (m *cliGatewayBackend) GetVirtualServiceStatus(ctx context.Context, req *pb.GetVirtualServiceStatusRequest) (*pb.GetVirtualServiceStatusResponse, error) {
	if req.Name == "vs" && req.Limit == 0 {
		req.Limit = 1
	}
	m.runtimeReads.Add(1)
	reply, err := m.BackendV2.GetVirtualServiceStatus(ctx, req)
	if err == nil && len(req.Cursor) != 0 && m.changeToken.Load() {
		reply.Page.AcceptedToken = []byte("changed")
	}
	return reply, err
}

type readinessPages struct {
	l3b.BackendV2
	readyParent atomic.Pointer[pb.ObjectRef]
	readyEnd    atomic.Pointer[pb.PageEnd]
}

func (m *readinessPages) ListVirtualServices(_ context.Context, req *pb.ListVirtualServicesRequest) (*pb.ListVirtualServicesResponse, error) {
	page := &pb.InventoryPage{End: &pb.PageEnd{}, Scope: &pb.ListScope{Service: req.Parent}}
	switch string(req.Cursor) {
	case "":
		page.Members = []*pb.InventoryRow{{Name: "failed", Incarnation: []byte{1}}, {Name: "ready", Incarnation: []byte{2}}}
		if req.Limit == 1 {
			page.Members = page.Members[:1]
		}
		page.End.NextCursor = []byte("second")
	case "second":
		if req.Limit == 1 {
			return nil, status.Error(codes.Unavailable, "second page failed")
		}
		page.Members = []*pb.InventoryRow{{Name: "unknown", Incarnation: []byte{3}}, {Name: "down", Incarnation: []byte{4}}}
		page.End.Complete = true
	default:
		return nil, status.Error(codes.InvalidArgument, "unexpected cursor")
	}
	for _, row := range page.Members {
		row.AcceptedToken = []byte{1}
		if req.Limit == 2 {
			row.AcceptedToken = []byte{2}
		}
		row.Service = &pb.ObjectRef{Name: "parent", Incarnation: []byte{1}}
	}
	return &pb.ListVirtualServicesResponse{Page: page}, nil
}

func (m *readinessPages) GetVirtualServiceStatus(_ context.Context, req *pb.GetVirtualServiceStatusRequest) (*pb.GetVirtualServiceStatusResponse, error) {
	group := &pb.ReadinessGroup{Scope: pb.ReadinessScope_READINESS_SCOPE_SERVING, Availability: pb.Availability_AVAILABILITY_AVAILABLE, Ready: new(req.Name == "ready")}
	parent := &pb.ObjectRef{Name: "parent", Incarnation: []byte{1}}
	end := &pb.PageEnd{Complete: true}
	if req.Name == "ready" {
		parent = m.readyParent.Load()
		end = m.readyEnd.Load()
	}
	if req.Name == "unknown" {
		group.Availability = pb.Availability_AVAILABILITY_UNAVAILABLE
	}
	return &pb.GetVirtualServiceStatusResponse{Page: &pb.VsStatusPage{
		Vs: &pb.ObjectRef{Name: req.Name, Incarnation: req.Incarnation}, AcceptedToken: []byte{1},
		Parent: parent, End: end, VsState: &pb.VsRuntime{Readiness: []*pb.ReadinessGroup{group}},
	}}, nil
}

func Test_L3BModule_UnreadyPages(t *testing.T) {
	binary := os.Getenv("YANET_L3B_CLI")
	if binary == "" {
		t.Skip("run just dtest-l3b-cli to build the client")
	}
	pages := &readinessPages{}
	pages.readyEnd.Store(&pb.PageEnd{NextCursor: []byte("more")})
	pages.readyParent.Store(&pb.ObjectRef{Name: "parent", Incarnation: []byte{1}})
	_, _, _, endpoint := sessionGatewayWithBackend(t, l3b.PolicyConfig{}, func(b l3b.BackendV2) l3b.BackendV2 {
		pages.BackendV2 = b
		return pages
	})
	cmd := exec.CommandContext(t.Context(), binary, "--endpoint", "grpc://"+endpoint, "--auth", "none", "--format", "json", "vs", "list", "--unready")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	var names []string
	for line := range bytes.Lines(out) {
		var row struct{ Name string }
		require.NoError(t, json.Unmarshal(line, &row))
		names = append(names, row.Name)
	}
	require.Equal(t, []string{"failed", "down"}, names)
	failed := exec.CommandContext(t.Context(), binary, append(cmd.Args[1:], "--limit", "1")...)
	out, err = failed.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Contains(t, string(exit.Stderr), `"code":"Unavailable"`)
	require.Empty(t, out)
	stale := exec.CommandContext(t.Context(), binary, append(cmd.Args[1:], "--limit", "2")...)
	out, err = stale.Output()
	require.ErrorAs(t, err, &exit)
	require.Contains(t, string(exit.Stderr), "status revision differs from inventory")
	require.Empty(t, out)
	for _, end := range []*pb.PageEnd{nil, {}, {Complete: true, NextCursor: []byte("more")}, {NextCursor: make([]byte, 1025)}} {
		pages.readyEnd.Store(end)
		out, err = exec.CommandContext(t.Context(), binary, cmd.Args[1:]...).Output()
		require.ErrorAs(t, err, &exit)
		require.Contains(t, string(exit.Stderr), "status")
		require.Empty(t, out)
	}
	pages.readyEnd.Store(&pb.PageEnd{Complete: true})
	for _, parent := range []*pb.ObjectRef{nil, {Name: "parent", Incarnation: []byte{2}}, {Name: "other", Incarnation: []byte{1}}} {
		pages.readyParent.Store(parent)
		out, err = exec.CommandContext(t.Context(), binary, cmd.Args[1:]...).Output()
		require.ErrorAs(t, err, &exit)
		require.Contains(t, string(exit.Stderr), "status parent differs from inventory")
		require.Empty(t, out)
	}
}

func Test_L3BModule_CLIThroughGateway(t *testing.T) {
	binary := os.Getenv("YANET_L3B_CLI")
	if binary == "" {
		t.Skip("run just dtest-l3b-cli to build the client")
	}
	backend := &cliGatewayBackend{}
	dataplane, client, _, endpoint := sessionGatewayWithBackend(t, l3b.PolicyConfig{}, func(b l3b.BackendV2) l3b.BackendV2 {
		backend.BackendV2 = b
		return backend
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := func(code int, args ...string) []byte {
		t.Helper()
		var stdout, stderr bytes.Buffer
		flags := []string{"--endpoint", "grpc://" + endpoint, "--auth", "none"}
		if filepath.Base(binary) != "yanet-cli-balancer" {
			flags = append(flags, "--format", "json")
		}
		cmd := exec.CommandContext(ctx, binary, append(flags, args...)...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		require.NotNil(t, cmd.ProcessState, "%v", err)
		require.Equal(t, code, cmd.ProcessState.ExitCode(), "%v: %s %s", args, stdout.String(), stderr.String())
		if code != 0 {
			require.Empty(t, stdout.String())
			if filepath.Base(binary) != "yanet-cli-balancer" {
				require.True(t, json.Valid(stderr.Bytes()), stderr.String())
			} else {
				require.NotEmpty(t, stderr.String())
			}
			return stderr.Bytes()
		}
		require.Empty(t, stderr.String())
		return stdout.Bytes()
	}
	require.Empty(t, run(0, "vs", "list"))
	require.Empty(t, run(0, "vs", "list", "--unready"))
	require.Contains(t, string(run(3, "vs", "status", "missing")), `"code":"NotFound"`)
	require.Contains(t, string(run(3, "-vv", "vs", "status", "missing")), `"code":"NotFound"`)
	resolve := func(id string) string {
		t.Helper()
		var result struct {
			Current string `json:"current_incarnation"`
		}
		require.NoError(t, json.Unmarshal(run(0, "prepare-create", "service", "lost", "--resolve-incarnation", id), &result))
		return result.Current
	}
	var competitor struct {
		Planned string `json:"planned_incarnation"`
	}
	require.NoError(t, json.Unmarshal(run(0, "prepare-create", "service", "lost"), &competitor))
	var failure struct {
		Error struct {
			Planned string `json:"planned_incarnation"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(run(4, "service", "create", "lost"), &failure))
	require.NotEmpty(t, failure.Error.Planned)
	require.Equal(t, failure.Error.Planned, resolve(failure.Error.Planned))
	require.NotEqual(t, competitor.Planned, failure.Error.Planned)
	require.Equal(t, failure.Error.Planned, resolve(competitor.Planned))
	var receipt struct {
		Incarnation string `json:"incarnation"`
		Token       string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(run(0, "service", "create", "parent"), &receipt))
	require.NotEmpty(t, receipt.Token)
	require.NotEmpty(t, receipt.Incarnation)
	parent, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "parent"})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Page.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: service.Name})
	require.NoError(t, err)
	_, err = client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: grant.Permit, InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	var page struct {
		Token string `json:"accepted_token"`
		Ready *bool  `json:"ready"`
	}
	require.NoError(t, json.Unmarshal(run(0, "vs", "status", "vs", "--limit", "2"), &page))
	require.NotEmpty(t, page.Token)
	require.NotNil(t, page.Ready)
	require.False(t, *page.Ready)
	require.Contains(t, string(run(0, "vs", "list", "--unready")), `"name":"vs"`)
	require.Contains(t, string(run(1, "real", "enable", "vs", "192.0.2.1")), "ambiguous real address")
	backend.changeToken.Store(true)
	require.Contains(t, string(run(1, "real", "enable", "vs", "192.0.2.1", "--no-port")), `"code":"Aborted"`)
	require.Zero(t, backend.mutations.Load())
	backend.changeToken.Store(false)
	require.True(t, json.Valid(run(0, "real", "enable", "vs", "192.0.2.1", "--port", "0", "--expected-token", page.Token)))
	require.Contains(t, string(run(1, "real", "disable", "vs", "192.0.2.1", "--port", "0", "--expected-token", page.Token)), `"code":"Aborted"`)
	require.Contains(t, string(run(0, "real", "list", "vs", "--limit", "2")), `"admin_enabled":true`)
	run(0, "real", "set-weight", "vs", "192.0.2.1", "17", "--port", "0")
	run(0, "real", "enable", "vs", "192.0.2.1", "--no-port")
	var realList struct {
		Reals []*pb.RealRuntime `json:"reals"`
	}
	require.NoError(t, json.Unmarshal(run(0, "real", "list", "vs", "--limit", "2"), &realList))
	require.Len(t, realList.Reals, 2)
	weights := map[bool]uint32{}
	for _, row := range realList.Reals {
		require.Equal(t, new(true), row.AdminEnabled)
		require.NotNil(t, row.ConfiguredWeight)
		weights[row.Real.Key.Port != nil] = *row.ConfiguredWeight
	}
	require.Equal(t, map[bool]uint32{false: 1, true: 17}, weights)
	service.Name = "http"
	service.Metadata = new("Kukarekuuu")
	service.Key = &pb.VsKey{Vip: []byte{10, 0, 0, 3}, Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: new(uint32(0))}
	service.SourceBaseIpv6 = netip.MustParseAddr("2001:db8::1").AsSlice()
	service.Reals.Members = nil
	for _, ip := range []string{"2000::1", "2000::2"} {
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(ip).AsSlice(), Port: new(uint32(80))}})
	}
	grant, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: service.Name})
	require.NoError(t, err)
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: grant.Permit, InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	grant, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "balancer0"})
	require.NoError(t, err)
	config := &pb.ModuleConfig{Name: "balancer0", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{{Name: service.Name, Incarnation: created.Accepted.Incarnation}}}}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: grant.Permit})
	require.NoError(t, err)

	snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	_, _, states, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
	require.NoError(t, err)
	func() {
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		name := fmt.Sprintf("vs-%x", sha256.Sum256([]byte(service.Name)))
		table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(objectshm.SessionTableObjectType, name)))
		require.NotNil(t, table)
		front := table.Table.Head.Load()
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		for idx, state := range states {
			key := layout.L3sKey{Family: 4, Transport: 6, PortsPresent: 1, SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}}
			copy(key.DstAddr[:], service.Key.Vip)
			value := layout.L3sValue{Family: 6, PortPresent: 1, Port: 80, Sequence: 2, ExpiresAt: now + 60_000}
			copy(value.Destination[:], state.Real.Key.DestinationAddress)
			copy(value.Incarnation[:], state.Real.Incarnation)
			if idx == 1 {
				value.Incarnation[0] ^= 1
			}
			*(*layout.L3sKey)(statemap.Key(front, uint32(idx))) = key
			*(*layout.L3sValue)(statemap.Value(front, uint32(idx))) = value
		}
		front.KeyCursor = uint32(len(states))
	}()

	native := binary
	binary = filepath.Join(filepath.Dir(binary), "yanet-cli-balancer")
	t.Setenv("YANET_FORMAT", "json")
	t.Setenv("YANET_FORMAT_KEYS", "module,real_ip")
	legacy := func(command string) string {
		t.Helper()
		return string(run(0, strings.Fields(command)...))
	}
	for _, verb := range []string{"service", "state", "real"} {
		run(2, verb)
	}
	run(1, "real", "enable", "balancer0", "10.0.0.3", "tcp", "0", "2000::1", "81")
	backend.runtimeReads.Store(0)
	for _, command := range []string{"state balancer0 10.0.0.3 udp", "state balancer0 10.0.0.3 tcp 80", "real balancer0 10.0.0.3 tcp 0 2000::3"} {
		require.JSONEq(t, "null", legacy(command))
		require.Zero(t, backend.runtimeReads.Load(), command)
	}
	backend.changeToken.Store(true)
	require.Contains(t, string(run(1, "service", "any")), "virtual service changed during session scan")
	backend.changeToken.Store(false)
	backend.changeParent.Store(true)
	for _, command := range []string{"", "service any", "state balancer0"} {
		require.Contains(t, string(run(1, strings.Fields(command)...)), "virtual service changed during session scan")
	}
	backend.changeParent.Store(false)
	summary := legacy("service any")
	require.Contains(t, summary, `"connections": "2"`)
	require.Contains(t, summary, `"version": "Kukarekuuu"`)
	require.Contains(t, summary, `"virtual_ip": "10.0.0.3"`)
	require.JSONEq(t, `{"balancer0":{"":[{"services":"1","reals_enabled":"0","reals":"2","connections":"2","next_module":"n/s"}]}}`, legacy(""))
	require.JSONEq(t, "null", legacy("announce"))
	t.Setenv("YANET_FORMAT_KEYS", strings.Repeat("module,", 129))
	run(1, "real", "any")
	t.Setenv("YANET_FORMAT_KEYS", "module,module,unknown")
	require.JSONEq(t, `{"balancer0":{"":{"":[{"services":"1","reals_enabled":"0","reals":"2","connections":"2","next_module":"n/s"}]}}}`, legacy(""))
	t.Setenv("YANET_FORMAT_KEYS", "module,real_ip")
	before := legacy("real any")
	require.Equal(t, 2, strings.Count(before, `"version": "Kukarekuuu"`))
	require.Contains(t, before, `"connections": "1"`)
	require.Contains(t, before, `"connections": "0"`)
	require.Contains(t, before, `"enabled": "false"`)
	require.Empty(t, legacy("real enable balancer0 10.0.0.3 tcp 0 2000::1 80"))
	require.Empty(t, legacy("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 7"))
	require.Empty(t, legacy("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 9"))
	require.Equal(t, before, legacy("real any"))
	require.Empty(t, legacy("real flush"))
	require.JSONEq(t, `{"balancer0":{"":[{"announces":"10.0.0.3/32"}]}}`, legacy("announce"))
	after := legacy("real any")
	require.Equal(t, 2, strings.Count(after, `"enabled": "true"`))
	require.Contains(t, after, `"weight": "9"`)
	require.Empty(t, legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80"))
	require.Empty(t, legacy("real flush"))
	require.NotContains(t, legacy("real any"), `"weight": "9"`)
	require.Equal(t, 2, strings.Count(legacy("real any"), `"weight": "1"`))
	binary = native
	run(0, "real", "set-weight", "http", "2000::2", "17", "--port", "80")
	binary = filepath.Join(filepath.Dir(native), "yanet-cli-balancer")
	legacy("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 9")
	legacy("real flush")
	require.Contains(t, legacy("real any"), `"weight": "9"`)
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80")
	legacy("real flush")
	require.Contains(t, legacy("real any"), `"weight": "17"`)
	legacy("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 9")
	legacy("real flush")
	binary = native
	run(0, "real", "set-weight", "http", "2000::2", "23", "--port", "80")
	binary = filepath.Join(filepath.Dir(native), "yanet-cli-balancer")
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80")
	legacy("real flush")
	require.Contains(t, legacy("real any"), `"weight": "23"`)
	t.Setenv("YANET_FORMAT", "")
	t.Setenv("YANET_FORMAT_COLUMNS", "real_ip,enabled")
	require.Equal(t, "real_ip  enabled\n-------  -------\n2000::1  true\n2000::2  false\n", legacy("real any"))
	require.JSONEq(t, `{"balancer0":{"":[{"announces":"10.0.0.3/32"}]}}`, legacy("--format json announce"))
	t.Setenv("YANET_FORMAT_COLUMNS", "module,services,reals_enabled,reals,connections,next_module")
	require.Equal(t, `module     services  reals_enabled  reals  connections  next_module
---------  --------  -------------  -----  -----------  -----------
balancer0  1         1              2      2            n/s
`, legacy(""))
	t.Setenv("YANET_FORMAT_COLUMNS", "module,announces")
	require.Equal(t, "module     announces\n---------  -----------\nbalancer0  10.0.0.3/32\n", legacy("announce"))
	t.Setenv("YANET_FORMAT_COLUMNS", "virtual_ip,proto,virtual_port,real_ip,real_port,client_ip,client_port,created,last_seen")
	require.Equal(t, `virtual_ip  proto  virtual_port  real_ip  real_port  client_ip  client_port  created  last_seen
----------  -----  ------------  -------  ---------  ---------  -----------  -------  ---------
10.0.0.3    tcp    0             2000::2  80         10.0.0.2   0            n/s      n/s
`, legacy("state balancer0 10.0.0.3 tcp 0 2000::2 80"))
	t.Setenv("YANET_FORMAT_COLUMNS", "module,dummy_column,virtual_ip,proto,virtual_port,real_ip,real_port,client_ip,client_port")
	command := exec.CommandContext(ctx, binary, "--endpoint", "grpc://"+endpoint, "--auth", "none", "state", "balancer0")
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	output, err := command.Output()
	require.NoError(t, err)
	require.Contains(t, diagnostics.String(), "The column name 'dummy_column' in YANET_FORMAT_COLUMNS")
	require.Equal(t, `module     virtual_ip  proto  virtual_port  real_ip  real_port  client_ip  client_port
---------  ----------  -----  ------------  -------  ---------  ---------  -----------
balancer0  10.0.0.3    tcp    0             2000::1  80         10.0.0.1   0
balancer0  10.0.0.3    tcp    0             2000::2  80         10.0.0.2   0
`, string(output))

	t.Setenv("YANET_FORMAT_COLUMNS", "real_ip,enabled,weight")
	legacy("real enable balancer0 10.0.0.3 tcp 0 2000::1 80 150")
	run(1, strings.Fields("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 150")...)
	legacy("real flush")
	require.Contains(t, legacy("real any"), "true     150")
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::1 80")
	legacy("real enable balancer0 10.0.0.3 tcp 0 2000::2 80 150")
	legacy("real flush")
	require.Contains(t, legacy("real any"), "2000::2  true     150")
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80")
	detached, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "balancer0", Bindings: &pb.BindingList{}}, ExpectedToken: module.Accepted.Token})
	require.NoError(t, err)
	require.Contains(t, string(run(1, "real", "flush")), "module binding changed")
	rebound, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: detached.Accepted.Token})
	require.NoError(t, err)
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80")
	_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "balancer0", ExpectedToken: rebound.Accepted.Token})
	require.NoError(t, err)
	grant, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "balancer0"})
	require.NoError(t, err)
	module, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: grant.Permit})
	require.NoError(t, err)
	require.Contains(t, string(run(1, "real", "flush")), "module incarnation changed")
	require.Contains(t, legacy("real any"), "2000::2  true     150")
	legacy("real disable balancer0 10.0.0.3 tcp 0 2000::2 80")
	_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "balancer0", ExpectedToken: module.Accepted.Token})
	require.NoError(t, err)
	current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: service.Name, ExpectedToken: current.Page.Accepted.Token})
	require.NoError(t, err)
	grant, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: service.Name})
	require.NoError(t, err)
	replacement, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: grant.Permit, InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	require.NotEqual(t, created.Accepted.Incarnation, replacement.Accepted.Incarnation)
	require.Contains(t, string(run(1, "real", "flush")), "stale virtual service token")
	legacy("real flush")
	current, err = client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	require.Equal(t, replacement.Accepted.Token, current.Page.Accepted.Token)

}

// Test_L3BModule_BalancerFlushTraffic verifies that one flush admits TCP and UDP
// on the same VIP and reports live sessions separately from packet totals.
// Adapted from YANET1 049_balancer_tcp_udp and 049_balancer_version.
func Test_L3BModule_BalancerFlushTraffic(t *testing.T) {
	binary := os.Getenv("YANET_L3B_CLI")
	if binary == "" {
		t.Skip("run just dtest-l3b-cli to build the client")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, adaptive := range []bool{false, true} {
		t.Run(fmt.Sprintf("wlc_ops=%t", adaptive), func(t *testing.T) {
			checkBalancerTraffic(t, ctx, binary, adaptive)
		})
	}
}

func checkBalancerTraffic(t *testing.T, ctx context.Context, binary string, adaptive bool) {
	t.Helper()
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	cases := []struct {
		name      string
		transport pb.Transport
		protocol  layers.IPProtocol
		addresses []string
		metadata  *string
		version   string
	}{
		{"tcp", pb.Transport_TRANSPORT_TCP, layers.IPProtocolTCP, []string{"2000::1", "2000::2"}, new("0"), "0"},
		{"udp", pb.Transport_TRANSPORT_UDP, layers.IPProtocolUDP, []string{"2000::3", "2000::4"}, nil, "n/s"},
	}
	var assignments []l3b.HealthAssignment
	for _, tc := range cases {
		assignment := l3b.HealthAssignment{ID: tc.name, VS: tc.name, Revision: "revision", ClockDomain: domain, LeaseMs: 30000}
		for _, address := range tc.addresses {
			assignment.Checks = append(assignment.Checks, l3b.HealthCheck{Address: address, Port: new(uint16(80)), ID: address, Retries: new(uint8(0)), MaxAgeMs: 30000})
		}
		assignments = append(assignments, assignment)
	}
	dataplane, client, _, endpoint := sessionGatewayWithPublisher(t, assignments...)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	bindings := &pb.BindingList{}
	var tcp *pb.VirtualService
	for _, tc := range cases {
		service := &pb.VirtualService{Name: tc.name, Parent: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:      &pb.VsKey{Vip: []byte{10, 0, 0, 3}, Protocol: tc.transport.Enum(), Port: new(uint32(80))},
			Metadata: tc.metadata, Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), SourceBaseIpv6: netip.MustParseAddr("2001:db8::1").AsSlice(),
			MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{}}
		if adaptive {
			if tc.name == "tcp" {
				service.Scheduler = pb.Scheduler_SCHEDULER_WLC.Enum()
			} else {
				service.Ops = new(true)
			}
		}
		for _, address := range tc.addresses {
			service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(address).AsSlice(), Port: new(uint32(80))}, InitialWeight: new(uint32(1))})
		}
		if tc.name == "tcp" {
			tcp = service
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, tc.name), InitialSessionSlots: new(uint32(64))})
		require.NoError(t, err)
		ref := &pb.ObjectRef{Name: tc.name, Incarnation: created.Accepted.Incarnation}
		bindings.Members = append(bindings.Members, ref)
		status, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: tc.name})
		require.NoError(t, err)
		open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(tc.name), ActivationId: status.Page.VsState.HealthActivationId}
		stream, err := client.OpenHealthStream(ctx, open)
		require.NoError(t, err)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")}}
		for _, row := range status.Page.Reals {
			address := netip.AddrFrom16([16]byte(row.Real.Key.DestinationAddress)).String()
			view.Checks = append(view.Checks, &pb.CheckerEvidence{Vs: ref, Real: row.Real, CheckerId: []byte(address), ProbeId: []byte(address), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now})
		}
		_, err = client.SubmitHealthView(ctx, view)
		require.NoError(t, err)
	}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "test", Bindings: bindings}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test")})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	t.Setenv("YANET_FORMAT", "json")
	t.Setenv("YANET_FORMAT_KEYS", "")
	balancer := func(command string) []map[string]string {
		t.Helper()
		args := append([]string{"--endpoint", "grpc://" + endpoint, "--auth", "none"}, strings.Fields(command)...)
		output, err := exec.CommandContext(ctx, filepath.Join(filepath.Dir(binary), "yanet-cli-balancer"), args...).CombinedOutput()
		require.NoError(t, err, "%s: %s", command, output)
		var rows []map[string]string
		if len(output) > 0 {
			require.NoError(t, json.Unmarshal(output, &rows), string(output))
		}
		return rows
	}
	for _, tc := range cases {
		for _, address := range tc.addresses {
			require.Empty(t, balancer("real enable test 10.0.0.3 "+tc.name+" 80 "+address+" 80"))
		}
		frame := nativeFrame(t, false, tc.protocol, "10.0.0.1", "10.0.0.3", 12345, 80)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Len(t, result.Drop, 1)
	}
	require.Empty(t, balancer("announce"))
	require.Empty(t, balancer("real flush"))
	require.Equal(t, []map[string]string{{"module": "test", "announces": "10.0.0.3/32"}}, balancer("announce"))
	outerDestination := func(frame []byte) string {
		t.Helper()
		packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
		require.NotNil(t, packet.NetworkLayer())
		return packet.NetworkLayer().NetworkFlow().Dst().String()
	}
	for _, tc := range cases {
		frame := nativeFrame(t, false, tc.protocol, "10.0.0.1", "10.0.0.3", 12345, 80)
		result, err := dataplane.Round(0, 0, frame, frame)
		require.NoError(t, err)
		require.Len(t, result.Output, 2, tc.name)
		destination := outerDestination(result.Output[0])
		require.Contains(t, tc.addresses, destination)
		require.Equal(t, destination, outerDestination(result.Output[1]))
		sessions := balancer("state test 10.0.0.3 " + tc.name + " 80 " + destination + " 80")
		connections := "1"
		if adaptive && tc.name == "udp" {
			connections = "0"
			require.Empty(t, sessions)
		} else {
			require.Len(t, sessions, 1)
			require.Equal(t, "12345", sessions[0]["client_port"])
			require.Equal(t, "10.0.0.1", sessions[0]["client_ip"])
		}
		require.Empty(t, balancer("state test 10.0.0.3 "+tc.name+" 80 "+destination+" 81"))
		services := balancer("service test 10.0.0.3 " + tc.name + " 80")
		require.Len(t, services, 1)
		require.Equal(t, tc.version, services[0]["version"])
		require.Equal(t, connections, services[0]["connections"])
		require.Equal(t, "2", services[0]["packets"])
		require.Equal(t, fmt.Sprint(len(result.Output[0])+len(result.Output[1])), services[0]["bytes"])
		reals := balancer("real test 10.0.0.3 " + tc.name + " 80")
		require.Len(t, reals, 2)
		require.ElementsMatch(t, tc.addresses, []string{reals[0]["real_ip"], reals[1]["real_ip"]})
		for _, real := range reals {
			require.Equal(t, "true", real["enabled"])
			require.Equal(t, tc.version, real["version"])
			if real["real_ip"] == destination {
				require.Equal(t, connections, real["connections"])
				require.Equal(t, "2", real["packets"])
				require.Equal(t, fmt.Sprint(len(result.Output[0])+len(result.Output[1])), real["bytes"])
			} else {
				require.Equal(t, "0", real["connections"])
				require.Equal(t, "0", real["packets"])
			}
		}

		if adaptive && tc.name == "tcp" {
			require.Equal(t, "wlc", services[0]["scheduler"])
			snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: tc.name})
			require.NoError(t, err)
			vs, _, _, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
			require.NoError(t, err)
			vs.Metadata = new("reloaded")
			_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: vs, ExpectedToken: snapshot.Page.Accepted.Token})
			require.NoError(t, err)
			services[0]["version"] = "reloaded"
			for _, row := range reals {
				row["version"] = "reloaded"
			}
			require.Equal(t, services, balancer("service test 10.0.0.3 tcp 80"))
			require.Equal(t, reals, balancer("real test 10.0.0.3 tcp 80"))
			require.Equal(t, sessions, balancer("state test 10.0.0.3 tcp 80"))
		}
		output, err := exec.CommandContext(ctx, binary, "--endpoint", "grpc://"+endpoint, "--auth", "none", "real", "disable", tc.name, destination, "--port", "80").CombinedOutput()
		require.NoError(t, err, string(output))
		fresh := nativeFrame(t, false, tc.protocol, "10.0.0.1", "10.0.0.3", 12346, 80)
		result, err = dataplane.Round(0, 0, fresh)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		next := outerDestination(result.Output[0])
		require.Contains(t, tc.addresses, next)
		require.NotEqual(t, destination, next)
		if adaptive && tc.name == "tcp" {
			rows := balancer("service test 10.0.0.3 tcp 80")
			require.Len(t, rows, 1)
			require.Equal(t, "2", rows[0]["connections"])
			require.Equal(t, "3", rows[0]["packets"])
		}

		if !adaptive && tc.name == "tcp" {
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			transport := packet.TransportLayer().(*layers.TCP)
			transport.SYN = true
			require.NoError(t, transport.SetNetworkLayerForChecksum(packet.NetworkLayer()))
			syn := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializePacket(syn, gopacket.SerializeOptions{ComputeChecksums: true, FixLengths: true}, packet))
			for _, want := range []string{next, destination} {
				if want == destination {
					balancer("real enable test 10.0.0.3 tcp 80 " + destination + " 80")
					balancer("real flush")
				}
				batch, err := dataplane.Round(0, 0, syn.Bytes())
				require.NoError(t, err)
				require.Len(t, batch.Output, 1)
				require.Equal(t, want, outerDestination(batch.Output[0]))
				rows := balancer("state test 10.0.0.3 tcp 80 " + want + " 80")
				var ports []string
				for _, row := range rows {
					ports = append(ports, row["client_port"])
				}
				require.Contains(t, ports, "12345")
			}
		}
	}
	if adaptive {
		return
	}
	detached, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: bindings.Members[1:]}}, ExpectedToken: module.Accepted.Token,
	})
	require.NoError(t, err)
	current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "tcp"})
	require.NoError(t, err)
	_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: "tcp", ExpectedToken: current.Page.Accepted.Token})
	require.NoError(t, err)
	recreated, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: tcp, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, "tcp"), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	bindings.Members[0].Incarnation = recreated.Accepted.Incarnation
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: bindings}, ExpectedToken: detached.Accepted.Token,
	})
	require.NoError(t, err)
	for command, count := range map[string]int{"service": 1, "real": 2} {
		rows := balancer(command + " test 10.0.0.3 tcp 80")
		require.Len(t, rows, count)
		for _, row := range rows {
			require.Equal(t, "0", row["connections"])
			require.Equal(t, "0", row["packets"])
			require.Equal(t, "0", row["bytes"])
		}
	}
}

// balancerTables publishes the supplied services under one parent and runs the legacy text CLI.
func balancerTables(t *testing.T, services []*pb.VirtualService) (func(string) string, func(int, string), func(string) string) {
	t.Helper()
	binary := os.Getenv("YANET_L3B_CLI")
	if binary == "" {
		t.Skip("run just dtest-l3b-cli to build the client")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	_, client, _, endpoint := sessionGatewayWithPublisher(t)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	bindings := &pb.BindingList{}
	var tokens [][]byte
	for _, service := range services {
		service.Parent = &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64))})
		require.NoError(t, err)
		tokens = append(tokens, created.Accepted.Token)
		bindings.Members = append(bindings.Members, &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation})
	}
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "balancer0", Bindings: bindings}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "balancer0")})
	require.NoError(t, err)
	t.Setenv("YANET_FORMAT_COLUMNS", "")
	require.NoError(t, os.Unsetenv("YANET_FORMAT_COLUMNS"))
	run := func(command string, success bool) string {
		t.Helper()
		args := append([]string{"--endpoint", "grpc://" + endpoint, "--auth", "none"}, strings.Fields(command)...)
		program := filepath.Join(filepath.Dir(binary), "yanet-cli-balancer")
		if os.Getenv("YANET1_UNITS") != "" {
			program = replayDispatcher(t)
			args = append([]string{"balancer"}, args...)
		}
		cmd := exec.CommandContext(ctx, program, args...)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "YANET_FORMAT") || strings.HasPrefix(entry, "YANET_FORMAT_COLUMNS=") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if success {
			require.NoError(t, err, stderr.String())
			require.Empty(t, stderr.String())
			return string(output)
		}
		require.Error(t, err)
		require.Empty(t, output)
		return stderr.String()
	}
	table := func(command string) string { t.Helper(); return run(command, true) }
	fail := func(command string) string { t.Helper(); return run(command, false) }
	return table, func(idx int, version string) {
		t.Helper()
		services[idx].Metadata = new(version)
		updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: services[idx], ExpectedToken: tokens[idx]})
		require.NoError(t, err)
		tokens[idx] = updated.Accepted.Token
	}, fail
}

// Test_L3BModule_BalancerVersions verifies that a metadata update changes both tables,
// including column widths. YANET1 RR maps to L3B HASH with unit weights.
func Test_L3BModule_BalancerVersions(t *testing.T) {
	var services []*pb.VirtualService
	for idx, version := range []*string{new("10"), new("0"), new("Kukarekuuu"), nil} {
		service := &pb.VirtualService{Name: fmt.Sprintf("vs%d", 4-idx),
			Key:      &pb.VsKey{Vip: []byte{10, 49, 0, byte(idx + 1)}, Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: new(uint32(80))},
			Metadata: version, Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), SourceBaseIpv6: netip.MustParseAddr("2001:db8::1").AsSlice(),
			MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{}}
		for number := 1; number <= 2; number++ {
			address := netip.MustParseAddr(fmt.Sprintf("200%d:49::%d", idx, number))
			service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: address.AsSlice(), Port: new(uint32(80))}, InitialWeight: new(uint32(1))})
		}
		services = append(services, service)
	}
	table, update, fail := balancerTables(t, services)
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  connections  packets  bytes  version
---------  ----------  -----  ------------  ---------  -----------  -------  -----  ----------
balancer0  10.49.0.1   tcp    80            hash       0            0        0      10
balancer0  10.49.0.2   tcp    80            hash       0            0        0      0
balancer0  10.49.0.3   tcp    80            hash       0            0        0      Kukarekuuu
balancer0  10.49.0.4   tcp    80            hash       0            0        0      n/s
`, table("service any"))
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  real_ip     real_port  enabled  weight  connections  packets  bytes  version
---------  ----------  -----  ------------  ---------  ----------  ---------  -------  ------  -----------  -------  -----  ----------
balancer0  10.49.0.1   tcp    80            hash       2000:49::1  80         false    1       0            0        0      10
balancer0  10.49.0.1   tcp    80            hash       2000:49::2  80         false    1       0            0        0      10
balancer0  10.49.0.2   tcp    80            hash       2001:49::1  80         false    1       0            0        0      0
balancer0  10.49.0.2   tcp    80            hash       2001:49::2  80         false    1       0            0        0      0
balancer0  10.49.0.3   tcp    80            hash       2002:49::1  80         false    1       0            0        0      Kukarekuuu
balancer0  10.49.0.3   tcp    80            hash       2002:49::2  80         false    1       0            0        0      Kukarekuuu
balancer0  10.49.0.4   tcp    80            hash       2003:49::1  80         false    1       0            0        0      n/s
balancer0  10.49.0.4   tcp    80            hash       2003:49::2  80         false    1       0            0        0      n/s
`, table("real any"))
	update(0, "11")
	update(2, "Kukarek")
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  connections  packets  bytes  version
---------  ----------  -----  ------------  ---------  -----------  -------  -----  -------
balancer0  10.49.0.1   tcp    80            hash       0            0        0      11
balancer0  10.49.0.2   tcp    80            hash       0            0        0      0
balancer0  10.49.0.3   tcp    80            hash       0            0        0      Kukarek
balancer0  10.49.0.4   tcp    80            hash       0            0        0      n/s
`, table("service any"))
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  real_ip     real_port  enabled  weight  connections  packets  bytes  version
---------  ----------  -----  ------------  ---------  ----------  ---------  -------  ------  -----------  -------  -----  -------
balancer0  10.49.0.1   tcp    80            hash       2000:49::1  80         false    1       0            0        0      11
balancer0  10.49.0.1   tcp    80            hash       2000:49::2  80         false    1       0            0        0      11
balancer0  10.49.0.2   tcp    80            hash       2001:49::1  80         false    1       0            0        0      0
balancer0  10.49.0.2   tcp    80            hash       2001:49::2  80         false    1       0            0        0      0
balancer0  10.49.0.3   tcp    80            hash       2002:49::1  80         false    1       0            0        0      Kukarek
balancer0  10.49.0.3   tcp    80            hash       2002:49::2  80         false    1       0            0        0      Kukarek
balancer0  10.49.0.4   tcp    80            hash       2003:49::1  80         false    1       0            0        0      n/s
balancer0  10.49.0.4   tcp    80            hash       2003:49::2  80         false    1       0            0        0      n/s
`, table("real any"))
	update(1, "a\nb")
	require.Contains(t, table("service any"), `a\nb`)
	for idx := 1; idx <= 3; idx++ {
		table(fmt.Sprintf("real enable balancer0 10.49.0.%d tcp 80 200%d:49::1 80", idx, idx-1))
	}
	update(1, "changed")
	require.Contains(t, fail("real enable balancer0 10.49.0.2 tcp 80 2001:49::2 80"), "stale")
	require.Contains(t, fail("real flush"), `VS "vs3" after 1 completed`)
	require.Contains(t, table("real any 10.49.0.3"), "true")
	require.NotContains(t, table("real any 10.49.0.1"), "true")
	table("real flush")
	require.Contains(t, table("real any 10.49.0.1"), "true")
	require.NotContains(t, table("real any 10.49.0.2"), "true")
}

// Test_L3BModule_BalancerPureL3 verifies that absent ports and explicit zero survive
// a batch across both address families, as in YANET1 049_balancer_pure_l3.
func Test_L3BModule_BalancerPureL3(t *testing.T) {
	var services []*pb.VirtualService
	for _, tc := range []struct {
		vip, prefix string
		transport   pb.Transport
		port        *uint32
	}{
		{"10.0.0.16", "100.0.0.", pb.Transport_TRANSPORT_TCP, nil},
		{"10.0.0.16", "100.0.0.", pb.Transport_TRANSPORT_UDP, new(uint32(0))},
		{"2004:dead:beef::1", "2006::", pb.Transport_TRANSPORT_TCP, nil},
		{"2004:dead:beef::1", "2006::", pb.Transport_TRANSPORT_UDP, new(uint32(80))},
	} {
		service := &pb.VirtualService{Name: fmt.Sprintf("vs%d", len(services)), Key: &pb.VsKey{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Protocol: tc.transport.Enum(), Port: tc.port},
			Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{}}
		if netip.MustParseAddr(tc.vip).Is4() {
			service.SourceBaseIpv4 = []byte{192, 0, 2, 1}
		} else {
			service.SourceBaseIpv6 = netip.MustParseAddr("2001:db8::1").AsSlice()
		}
		for number := 1; number <= 4; number++ {
			address := netip.MustParseAddr(fmt.Sprintf("%s%d", tc.prefix, number))
			service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: address.AsSlice(), Port: tc.port}, InitialWeight: new(uint32(1))})
		}
		services = append(services, service)
	}
	table, _, _ := balancerTables(t, services)
	for _, command := range []string{
		"real enable balancer0 10.0.0.16 tcp any 100.0.0.1 any",
		"real enable balancer0 10.0.0.16 udp 0 100.0.0.1 0",
		"real enable balancer0 10.0.0.16 udp 0 100.0.0.2 0",
		"real enable balancer0 10.0.0.16 udp 0 100.0.0.3 0",
		"real enable balancer0 10.0.0.16 udp 0 100.0.0.4 0",
		"real enable balancer0 2004:dead:beef::1 tcp any 2006::1 any",
		"real enable balancer0 2004:dead:beef::1 udp 80 2006::1 80",
		"real enable balancer0 2004:dead:beef::1 udp 80 2006::2 80",
		"real enable balancer0 2004:dead:beef::1 udp 80 2006::3 80",
		"real enable balancer0 2004:dead:beef::1 udp 80 2006::4 80",
		"real flush",
	} {
		require.Empty(t, table(command))
	}
	t.Setenv("YANET_FORMAT_COLUMNS", "module,virtual_ip,proto,virtual_port,scheduler,real_ip,real_port,enabled,weight,connections,packets,bytes")
	require.Equal(t, `module     virtual_ip         proto  virtual_port  scheduler  real_ip    real_port  enabled  weight  connections  packets  bytes
---------  -----------------  -----  ------------  ---------  ---------  ---------  -------  ------  -----------  -------  -----
balancer0  10.0.0.16          tcp    n/s           hash       100.0.0.1  n/s        true     1       0            0        0
balancer0  10.0.0.16          tcp    n/s           hash       100.0.0.2  n/s        false    1       0            0        0
balancer0  10.0.0.16          tcp    n/s           hash       100.0.0.3  n/s        false    1       0            0        0
balancer0  10.0.0.16          tcp    n/s           hash       100.0.0.4  n/s        false    1       0            0        0
balancer0  10.0.0.16          udp    0             hash       100.0.0.1  0          true     1       0            0        0
balancer0  10.0.0.16          udp    0             hash       100.0.0.2  0          true     1       0            0        0
balancer0  10.0.0.16          udp    0             hash       100.0.0.3  0          true     1       0            0        0
balancer0  10.0.0.16          udp    0             hash       100.0.0.4  0          true     1       0            0        0
balancer0  2004:dead:beef::1  tcp    n/s           hash       2006::1    n/s        true     1       0            0        0
balancer0  2004:dead:beef::1  tcp    n/s           hash       2006::2    n/s        false    1       0            0        0
balancer0  2004:dead:beef::1  tcp    n/s           hash       2006::3    n/s        false    1       0            0        0
balancer0  2004:dead:beef::1  tcp    n/s           hash       2006::4    n/s        false    1       0            0        0
balancer0  2004:dead:beef::1  udp    80            hash       2006::1    80         true     1       0            0        0
balancer0  2004:dead:beef::1  udp    80            hash       2006::2    80         true     1       0            0        0
balancer0  2004:dead:beef::1  udp    80            hash       2006::3    80         true     1       0            0        0
balancer0  2004:dead:beef::1  udp    80            hash       2006::4    80         true     1       0            0        0
`, table("real balancer0 any"))
	t.Setenv("YANET_FORMAT_COLUMNS", "virtual_ip,proto,virtual_port")
	require.Equal(t, "virtual_ip         proto  virtual_port\n-----------------  -----  ------------\n10.0.0.16          tcp    n/s\n2004:dead:beef::1  tcp    n/s\n", table("service balancer0 any tcp"))
}

// Test_L3BModule_BalancerVIPFilters verifies that disabling the last real withdraws
// only its VIP, using the CLI sequence from YANET1 056_balancer_vs_ping_reply.
func Test_L3BModule_BalancerVIPFilters(t *testing.T) {
	var services []*pb.VirtualService
	for _, tc := range []struct {
		vip, real string
		transport pb.Transport
	}{
		{"10.0.0.20", "101.0.0.1", pb.Transport_TRANSPORT_TCP},
		{"10.0.0.20", "101.0.0.1", pb.Transport_TRANSPORT_UDP},
		{"10.0.0.21", "2010::1", pb.Transport_TRANSPORT_TCP},
		{"2005:dead:beef::1", "2010::2", pb.Transport_TRANSPORT_TCP},
		{"2005:dead:beef::1", "2010::2", pb.Transport_TRANSPORT_UDP},
	} {
		address := netip.MustParseAddr(tc.real)
		service := &pb.VirtualService{Name: fmt.Sprintf("vs%d", len(services)), Key: &pb.VsKey{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Protocol: tc.transport.Enum(), Port: new(uint32(80))},
			Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), MaxSessionSlots: new(uint32(1024)),
			Reals: &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: address.AsSlice(), Port: new(uint32(80))}, InitialWeight: new(uint32(1))}}}}
		if address.Is4() {
			service.SourceBaseIpv4 = []byte{192, 0, 2, 1}
		} else {
			service.SourceBaseIpv6 = netip.MustParseAddr("2001:db8::1").AsSlice()
		}
		services = append(services, service)
	}
	table, _, _ := balancerTables(t, services)
	for _, command := range []string{
		"real enable balancer0 10.0.0.20 tcp 80 101.0.0.1 80",
		"real enable balancer0 10.0.0.20 udp 80 101.0.0.1 80",
		"real enable balancer0 10.0.0.21 tcp 80 2010::1 80",
		"real enable balancer0 2005:dead:beef::1 tcp 80 2010::2 80",
		"real enable balancer0 2005:dead:beef::1 udp 80 2010::2 80",
		"real flush",
	} {
		require.Empty(t, table(command))
	}
	t.Setenv("YANET_FORMAT_COLUMNS", "module,virtual_ip,proto,virtual_port,scheduler,real_ip,real_port,enabled,weight,connections,packets,bytes")
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  real_ip    real_port  enabled  weight  connections  packets  bytes
---------  ----------  -----  ------------  ---------  ---------  ---------  -------  ------  -----------  -------  -----
balancer0  10.0.0.20   tcp    80            hash       101.0.0.1  80         true     1       0            0        0
balancer0  10.0.0.20   udp    80            hash       101.0.0.1  80         true     1       0            0        0
`, table("real balancer0 10.0.0.20"))
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  real_ip  real_port  enabled  weight  connections  packets  bytes
---------  ----------  -----  ------------  ---------  -------  ---------  -------  ------  -----------  -------  -----
balancer0  10.0.0.21   tcp    80            hash       2010::1  80         true     1       0            0        0
`, table("real balancer0 10.0.0.21"))
	require.Empty(t, table("real disable balancer0 10.0.0.21 tcp 80 2010::1 80"))
	require.Empty(t, table("real flush"))
	require.Equal(t, `module     virtual_ip  proto  virtual_port  scheduler  real_ip  real_port  enabled  weight  connections  packets  bytes
---------  ----------  -----  ------------  ---------  -------  ---------  -------  ------  -----------  -------  -----
balancer0  10.0.0.21   tcp    80            hash       2010::1  80         false    1       0            0        0
`, table("real balancer0 10.0.0.21"))
	t.Setenv("YANET_FORMAT_COLUMNS", "module,announces")
	require.Equal(t, `module     announces
---------  ---------------------
balancer0  10.0.0.20/32
balancer0  2005:dead:beef::1/128
`, table("announce"))
	t.Setenv("YANET_FORMAT_COLUMNS", "virtual_ip,proto,virtual_port")
	require.Equal(t, "virtual_ip  proto  virtual_port\n----------  -----  ------------\n10.0.0.20   tcp    80\n", table("service balancer0 10.0.0.20 tcp 80"))
	t.Setenv("YANET_FORMAT_COLUMNS", "real_ip,enabled")
	require.Equal(t, "real_ip    enabled\n---------  -------\n101.0.0.1  true\n", table("real balancer0 10.0.0.20 tcp 80 101.0.0.1"))
}
