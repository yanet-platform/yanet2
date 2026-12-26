package replay_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	fwstatepb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	pdumppb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	routepb "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// The writes a stateful firewall of two VLANs takes, in the form a
// snapshot stores its documents. Every frame enters the port, whose
// classifier hands it to the device of its VLAN: the traffic of VLAN 100
// passes the access control, the stateful firewall and the router on its
// way back to the port, and the traffic of VLAN 200 bypasses them, loses
// its tag on the way out and ends at a device no port backs.
const (
	seedMap4          = `{"name":"fw4","kind":"V4","index_size":1024,"extra_bucket_count":64}`
	seedMap6          = `{"name":"fw6","kind":"V6","index_size":1024,"extra_bucket_count":64}`
	seedFirewallState = `{"name":"fw0","map_name_v4":"fw4","map_name_v6":"fw6",
		"sync_config":{"tcp_syn_ack":1000000000,"tcp_syn":2000000000,"tcp":3600000000000,"udp":60000000000}}`

	seedRoute = `{"module_name":"route0","entries":[
		{"range":{"start":"0.0.0.0","end":"255.255.255.255"},
		 "nexthops":[{"dst_mac":"52:54:00:6b:ff:a5","src_mac":"52:54:00:6b:ff:01","device":"port0"}]}]}`
	// split is the classifier of the port: the router hands what it
	// finished to the port its next hop names, and untag sends what the
	// device of VLAN 200 finished to the output of the device, which
	// strips the tag of a device of no VLAN.
	seedClassify = `{"name":"split","rules":[
		{"vlan_ranges":[{"from":100,"to":100}],"action":{"target":"vlan100","mode":"IN"}},
		{"vlan_ranges":[{"from":200,"to":200}],"action":{"target":"vlan200","mode":"IN"}}]}`
	seedUntag = `{"name":"untag","rules":[{"vlan_ranges":[{"from":0,"to":4095}],"devices":[{"name":"vlan200"}],"action":{"target":"vlan200","mode":"OUT"}}]}`

	seedPipelineClassify = `{"pipeline":{"id":{"name":"classify"},"functions":[{"name":"fn:classify"}]}}`
	seedPipelineUntag    = `{"pipeline":{"id":{"name":"untag"},"functions":[{"name":"fn:untag"}]}}`
	seedPipelineIn       = `{"pipeline":{"id":{"name":"in"},"functions":[{"name":"fn:acl"},{"name":"fn:route"}]}}`
	seedPipelineBypass   = `{"pipeline":{"id":{"name":"bypass"},"functions":[]}}`
	// egress is a pipeline of no function: an entry without a pipeline
	// drops every packet it is handed.
	seedPipelineEgress = `{"pipeline":{"id":{"name":"egress"},"functions":[]}}`

	// A device may not bind one pipeline as its input and as its output:
	// the counter storage of a bound pipeline is keyed by the device and
	// the pipeline alone.
	seedDevicePort    = `{"name":"port0","device":{"input":[{"name":"classify","weight":1}],"output":[{"name":"egress","weight":1}]}}`
	seedDeviceVLAN100 = `{"name":"vlan100","vlan":100,"device":{"input":[{"name":"in","weight":1}],"output":[]}}`
	seedDeviceVLAN200 = `{"name":"vlan200","vlan":0,"device":{"input":[{"name":"untag","weight":1}],"output":[{"name":"egress","weight":1}]}}`
)

// Test_Replay_SnapshotRoundTrip verifies that a configuration captured
// from one dataplane of this build and replayed onto another sends the
// same capture to the same verdicts and the same rule hits.
//
// The state is left out by neither side on purpose: the second dataplane
// starts empty, so the reply that the state table lets through passes
// only because the replayed firewall created the state on the earlier
// packet of the same capture.
func Test_Replay_SnapshotRoundTrip(t *testing.T) {
	ctx := t.Context()
	capture := writeFirewallCapture(t)

	original := newFirewall(t)
	seedFirewall(ctx, t, original.Connection())
	expected := forwardCapture(t, original, capture, nil)
	require.Equal(t, "PDPPD?D", string(expected.verdicts),
		"https passes, udp is denied, a stateful flow passes both ways, an unknown flow is denied, "+
			"a truncated packet is refused and a device no port backs drops what its pipelines let through;"+
			"rule hits:\n%s", expected.ruleHits)
	require.Equal(t, 3, expected.forwarded)
	// The rule hits are the file the capture is diffed by: a counter and
	// its packets per line, sorted by the counter.
	require.Equal(t, "default 1\nhttps 1\ninbound 1\noutbound 1\nudp 1\n", expected.ruleHits)

	snapshot := captureOf(t, ctx, original)

	replayed := newFirewall(t)
	report, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Positive(t, report.Applied)
	require.Empty(t, report.Unsupported)

	actual := forwardCapture(t, replayed, capture, snapshot)
	require.Equal(t, string(expected.verdicts), string(actual.verdicts))
	require.Equal(t, expected.ruleHits, actual.ruleHits,
		"the replayed access control counts the same hits per rule")

	// Everything the gateway reads back equals the capture, the maps and
	// the pipelines included.
	dumped := captureOf(t, ctx, replayed)
	require.Empty(t, yanetsnap.Compare(snapshot, dumped, yanetsnap.CompareOptions{Messages: true}))

	// A map is created, not replaced: a second replay finds the maps of
	// the first one in place and leaves them, and changes nothing else.
	again, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Empty(t, again.Failures)
	require.Empty(t, yanetsnap.CompareRegistries(snapshot.Instance, mustReadInstance(t, ctx, replayed), nil))
}

// Test_Replay_SnapshotRoundTrip_NAT64Map verifies that a snapshot holding
// a map of the NAT64 kind replays onto a dataplane that loads the object
// type of its tables, which the module types of the capture do not imply:
// the map is created with its kind and the replayed configuration equals
// the capture.
func Test_Replay_SnapshotRoundTrip_NAT64Map(t *testing.T) {
	ctx := t.Context()
	original := newFirewall(t, "nat64state_map")
	seedFirewall(ctx, t, original.Connection())
	maps := fwstatemappb.NewFWStateMapServiceClient(original.Connection())
	_, err := maps.CreateMap(ctx, &fwstatemappb.CreateMapRequest{
		Name: "nat0", Kind: fwstatemappb.Kind_NAT64, IndexSize: 1024, ExtraBucketCount: 64,
	})
	require.NoError(t, err)

	snapshot := captureOf(t, ctx, original)
	require.Len(t, snapshot.Maps, 3)

	replayed := newInstance(t, planHarness(snapshot, nil, 0), "")
	report, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Empty(t, report.Failures)
	require.Empty(t, yanetsnap.Compare(snapshot, captureOf(t, ctx, replayed),
		yanetsnap.CompareOptions{Messages: true}))
}

// Test_Replay_Restore_OtherMapFails verifies that a replay onto a gateway
// holding a map of a captured name with another sizing fails on that map
// instead of linking the configs to a map that is not the captured one.
func Test_Replay_Restore_OtherMapFails(t *testing.T) {
	ctx := t.Context()
	original := newFirewall(t)
	seedFirewall(ctx, t, original.Connection())
	snapshot := captureOf(t, ctx, original)

	other := newFirewall(t)
	maps := fwstatemappb.NewFWStateMapServiceClient(other.Connection())
	_, err := maps.CreateMap(ctx, &fwstatemappb.CreateMapRequest{
		Name: "fw4", Kind: fwstatemappb.Kind_V4, IndexSize: 4096, ExtraBucketCount: 64,
	})
	require.NoError(t, err)

	report, restoreErr := snapshot.Restore(ctx, other.Connection(), yanetsnap.RestoreOptions{})
	require.Error(t, restoreErr)
	require.Len(t, report.Failures, 1)
	require.Equal(t, "maps", report.Failures[0].Section)
	require.Equal(t, "fw4", report.Failures[0].Object)
	require.ErrorContains(t, errors.New(report.Failures[0].Err), "holds an object of that name that differs")
}

// Test_Replay_Restore_ClearsAMapLinkTheSnapshotHasNone verifies that a
// stateful firewall captured with no table of one family is replayed with
// that family unlinked on a target whose firewall of that name is linked:
// the write of a link left out keeps the link the target came with, which
// would pair the captured rules with a table the capture never named.
func Test_Replay_Restore_ClearsAMapLinkTheSnapshotHasNone(t *testing.T) {
	ctx := t.Context()

	// The captured firewall holds a table of IPv6 alone. An empty name
	// unlinks a family where an absent field would keep the link.
	original := newFirewall(t)
	seedFirewall(ctx, t, original.Connection())
	states := fwstatepb.NewFWStateServiceClient(original.Connection())
	unlinked := &fwstatepb.UpdateConfigRequest{}
	require.NoError(t, yanetsnap.Decode([]byte(seedFirewallState), unlinked))
	unlinked.MapNameV4 = new("")
	_, err := states.UpdateConfig(ctx, unlinked)
	require.NoError(t, err)
	snapshot := captureOf(t, ctx, original)

	target := newFirewall(t)
	seedFirewall(ctx, t, target.Connection())
	report, err := snapshot.Restore(ctx, target.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Empty(t, report.Unsupported)

	config, err := fwstatepb.NewFWStateServiceClient(target.Connection()).ShowConfig(ctx,
		&fwstatepb.ShowConfigRequest{Name: "fw0"})
	require.NoError(t, err)
	require.Empty(t, config.GetMapNameV4(), "the table the target came with is unlinked")
	require.Equal(t, "fw6", config.GetMapNameV6())
	require.Empty(t, yanetsnap.Compare(snapshot, captureOf(t, ctx, target),
		yanetsnap.CompareOptions{Messages: true}))
}

// Test_Replay_SnapshotRoundTrip_Generator verifies that a generator replays
// with its pipelines, its frames and its rate, and that it then runs as it
// did on the captured box; the capture passes stop it, since its frames
// would run beside those of the capture.
func Test_Replay_SnapshotRoundTrip_Generator(t *testing.T) {
	ctx := t.Context()
	frames := [][]byte{
		taggedFrame(t, 100, "10.1.2.3", "192.0.2.1", layers.IPProtocolUDP, 40000, 53, tcpFlags{}),
		taggedFrame(t, 100, "10.1.2.3", "192.0.2.2", layers.IPProtocolUDP, 40000, 53, tcpFlags{}),
	}
	original := newInstance(t, makePlan(
		[]string{"port0"}, nil, []string{"plain", "trafgen"}, nil,
		func(string) uint64 { return 0 }, 0,
	), "")
	pipelines := ynpb.NewPipelineServiceClient(original.Connection())
	_, err := pipelines.Update(ctx, &ynpb.UpdatePipelineRequest{
		Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "gen"}},
	})
	require.NoError(t, err)
	generators := trafgenpb.NewTrafgenServiceClient(original.Connection())
	_, err = generators.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{
		Name:   "tg0",
		Device: &commonpb.Device{Input: []*commonpb.DevicePipeline{{Name: "gen", Weight: 1}}},
	})
	require.NoError(t, err)
	_, err = generators.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "tg0", Pcap: captureBytes(t, frames),
	})
	require.NoError(t, err)
	_, err = generators.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "tg0", RatePps: 1000})
	require.NoError(t, err)

	snapshot := captureOf(t, ctx, original)
	require.Equal(t, frames, snapshot.FramesResponse("trafgen", "tg0").(*trafgenpb.ShowPacketsResponse).GetPackets())

	replayed := newInstance(t, planHarness(snapshot, nil, 0), "")
	// The second replay meets a target that holds the frames of the
	// generator: the capture holds frames too, so they replace them and
	// the generator is not refused.
	for range 2 {
		report, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Empty(t, report.Unsupported)
	}
	require.Empty(t, yanetsnap.Compare(snapshot, captureOf(t, ctx, replayed),
		yanetsnap.CompareOptions{Messages: true}))

	// The generator runs on the clock of the dataplane: its first round
	// anchors its pacing and emits nothing, and two milliseconds later the
	// bucket of a generator of 1000 pps pays for two frames.
	registry, err := devices(replayed.dataplane)
	require.NoError(t, err)
	port := registry[slices.IndexFunc(registry, func(device zone.Device) bool {
		return device.Type == "plain" && device.Name == "port0"
	})]
	start := time.Unix(1_700_000_000, 0)
	emitted := func(at time.Time) int {
		require.NoError(t, replayed.dataplane.SetTime(at))
		result, err := replayed.dataplane.Round(0, uint16(port.Index))
		require.NoError(t, err)
		return len(result.Output) + len(result.Drop)
	}
	require.Zero(t, emitted(start))
	require.Equal(t, 2, emitted(start.Add(2*time.Millisecond)))

	var output bytes.Buffer
	silenceGenerators(t, snapshot, replayed.Connection(), &output)
	require.Zero(t, emitted(start.Add(4*time.Millisecond)))
	require.Equal(t, "generator tg0 stopped for the capture: its frames would run beside those of the capture\n",
		output.String())
}

// Test_Replay_SnapshotRoundTrip_Ring verifies that a ring replays with the
// capacity and the publish batch it was created with, on a dataplane that
// loads no module linking rings: the replay serves the ring service on
// its own.
func Test_Replay_SnapshotRoundTrip_Ring(t *testing.T) {
	ctx := t.Context()
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		DpModules: []*ynfb.DPModuleInfoT{{Name: "acl"}},
		Devices:   []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
	}}
	snapshot := writeSnapshot(t, instance, unboundPort, snapshotEntry{
		entry:   yanetsnap.Entry{Kind: yanetsnap.KindRing, Name: "ring0", Path: "objects/ring/ring0.json"},
		message: &ringpb.ShowRingResponse{Ring: &ringpb.RingInfo{Name: "ring0", Capacity: 4096, PublishBatch: 32}},
	})

	replayed := newInstance(t, planHarness(snapshot, nil, 0), "")
	report, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Empty(t, report.Unsupported)

	response, err := ringpb.NewRingServiceClient(replayed.Connection()).ShowRing(ctx,
		&ringpb.ShowRingRequest{Name: "ring0"})
	require.NoError(t, err)
	require.Equal(t, uint64(4096), response.GetRing().GetCapacity())
	require.Equal(t, uint32(32), response.GetRing().GetPublishBatch())
	require.Empty(t, yanetsnap.Compare(snapshot, captureOf(t, ctx, replayed),
		yanetsnap.CompareOptions{Messages: true}))
}

// Test_Reproduce_HoldsOutAModuleTypeItCannotServe verifies that a config
// of a module type this tool has no control plane for is reported as not
// replayed and left out of the comparison: the rest of the configuration
// still verifies, so a capture can run through it.
func Test_Reproduce_HoldsOutAModuleTypeItCannotServe(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		DpModules: []*ynfb.DPModuleInfoT{{Name: "pdump"}},
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "pdump", Name: "capture0"}},
		Devices:   []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
	}}
	snapshot := writeSnapshot(t, instance, unboundPort, snapshotEntry{
		entry:   yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "pdump", Name: "capture0", Path: "configs/pdump/capture0.json"},
		message: &pdumppb.ShowConfigResponse{},
	})

	var output bytes.Buffer
	reproduced, _ := reproduce(t, replayOptions{Snapshot: snapshot.Dir}, &output)

	// The notes of the plan and the report of the dataplane come first.
	require.True(t, strings.HasSuffix(output.String(),
		"not replayed: config pdump/capture0: module type pdump has no control plane in this tool\n"+
			"replayed 1 objects\n"+
			"the replayed configuration matches the snapshot\n",
	), output.String())
	live, err := yanetsnap.ReadInstance(t.Context(), reproduced.Connection())
	require.NoError(t, err)
	require.Zero(t, live.CpConfigsLength(), "nothing serves the config of the packet dump")
}

// Test_Replay_Restore_FailsForAPipelineOverAHeldOutConfig verifies that
// a pipeline which runs a config the replay could not serve is not bound:
// the dataplane refuses the device, and the replay reports that instead of
// sending the capture through a pipeline that lacks the module.
func Test_Replay_Restore_FailsForAPipelineOverAHeldOutConfig(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		DpModules: []*ynfb.DPModuleInfoT{{Name: "pdump"}},
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "pdump", Name: "capture0"}},
		Functions: []*ynfb.FunctionInfoT{{Name: "fn:dump"}},
		Pipelines: []*ynfb.PipelineInfoT{{Name: "in", Functions: []string{"fn:dump"}}},
		Devices: []*ynfb.DeviceInfoT{{
			Type: "plain", Name: "port0", Index: 0,
			InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "in", Weight: 1}},
		}},
	}}
	function := firewallFunction("fn:dump", &commonfb.ModuleIdT{Type: "pdump", Name: "capture0"})
	pipeline := &ynpb.GetPipelineResponse{}
	require.NoError(t, yanetsnap.Decode([]byte(
		`{"pipeline":{"id":{"name":"in"},"functions":[{"name":"fn:dump"}]}}`,
	), pipeline))
	snapshot := writeSnapshot(t, instance,
		snapshotEntry{
			entry: yanetsnap.Entry{
				Kind: yanetsnap.KindFunction, Name: "fn:dump", Path: "functions/fn:dump.fb",
				Service: ynfb.FunctionService_ServiceDesc.ServiceName, Method: "Get",
			},
			binary: function.Table().Bytes,
		},
		snapshotEntry{
			entry:   yanetsnap.Entry{Kind: yanetsnap.KindPipeline, Name: "in", Path: "pipelines/in.json"},
			message: pipeline,
		},
		snapshotEntry{
			entry: yanetsnap.Entry{
				Kind: yanetsnap.KindDevice, Type: "plain", Name: "port0", Path: "devices/plain/port0.json",
			},
			message: &plainpb.ShowDevicePlainResponse{Device: &commonpb.Device{
				Input: []*commonpb.DevicePipeline{{Name: "in", Weight: 1}},
			}},
		},
	)

	plan := planHarness(snapshot, nil, 0)
	replayed := newInstance(t, plan, "")
	// The replay leaves the config of the packet dump out, as the tool
	// serves no control plane for it.
	serviced := map[string]bool{}
	for _, objectType := range plan.Serviced {
		serviced[objectType] = true
	}
	options := yanetsnap.RestoreOptions{ConfigTypes: serviced, DeviceTypes: serviced}
	report, err := snapshot.Restore(t.Context(), replayed.Connection(), options)

	require.Error(t, err)
	require.Len(t, report.Failures, 1)
	require.Equal(t, "devices", report.Failures[0].Section)
	require.ErrorContains(t, errors.New(report.Failures[0].Err),
		`chained module not found: module pdump:capture0 in chain "default" of function "fn:dump" in pipeline "in"`)
}

// snapshotEntry is one message a test writes into a snapshot, beside the
// entry it is stored under.
type snapshotEntry struct {
	entry   yanetsnap.Entry
	message proto.Message
	binary  []byte
}

// unboundPort is the captured configuration of a port that binds no
// pipeline.
var unboundPort = snapshotEntry{
	entry:   yanetsnap.Entry{Kind: yanetsnap.KindDevice, Type: "plain", Name: "port0", Path: "devices/plain/port0.json"},
	message: &plainpb.ShowDevicePlainResponse{Device: &commonpb.Device{}},
}

// writeSnapshot writes the snapshot of an instance description and of the
// entries given, and loads it.
func writeSnapshot(t *testing.T, instance *ynfb.InspectResponseT, entries ...snapshotEntry) *yanetsnap.Snapshot {
	t.Helper()

	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	snaptest.CaptureInstance(t, writer, instance)
	for _, captured := range entries {
		if captured.binary != nil {
			require.NoError(t, writer.ReadFlatBuffer(t.Context(), captured.entry, func(ctx context.Context) ([]byte, error) {
				return captured.binary, nil
			}))
			continue
		}
		require.NoError(t, writer.Capture(captured.entry, captured.message))
	}
	_, err = writer.Finish()
	require.NoError(t, err)
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot
}

// captureBytes returns the frames as a capture file of the classic format,
// the form a generator loads.
func captureBytes(t *testing.T, frames [][]byte) []byte {
	t.Helper()

	var file bytes.Buffer
	writer := pcapgo.NewWriter(&file)
	require.NoError(t, writer.WriteFileHeader(65535, layers.LinkTypeEthernet))
	for _, frame := range frames {
		info := gopacket.CaptureInfo{Timestamp: time.Unix(0, 0), CaptureLength: len(frame), Length: len(frame)}
		require.NoError(t, writer.WritePacket(info, frame))
	}
	return file.Bytes()
}

// mustReadInstance returns the registries a gateway of the test serves.
func mustReadInstance(t *testing.T, ctx context.Context, firewall *instance) *ynfb.InstanceInfo {
	t.Helper()
	instance, err := yanetsnap.ReadInstance(ctx, firewall.Connection())
	require.NoError(t, err)
	return instance
}

// Test_Replay_BenchmarkWindows verifies that the benchmark plans a window
// for every stretch it is asked for over the frames the parser builds,
// leaves out a frame the parser refuses, and finds the reset its rounds
// need.
func Test_Replay_BenchmarkWindows(t *testing.T) {
	ctx := t.Context()
	firewall := newFirewall(t)
	seedFirewall(ctx, t, firewall.Connection())
	options := replayOptions{Pcap: writeFirewallCapture(t), Ingress: "port0", Batch: 2, Windows: 3}

	captured := readReplayCapture(t, firewall, nil, options)
	frames, refused := buildable(firewall.dataplane, captured.Frames)
	windows := benchWindows(frames, options.Batch, options.Windows)
	// The router rewrites the frames it forwards and the device of VLAN
	// 200 strips a tag, so the rounds recycle the packets only under both
	// resets.
	reset, err := neededReset(firewall.dataplane, windows, resetPayload)
	require.NoError(t, err)
	require.Equal(t, 1, refused, "the truncated frame does not build")
	require.Equal(t, resetGeometry, reset)
	require.Len(t, windows, 3)
	for _, window := range windows {
		require.Len(t, window.Frames, 2)
	}

	// Two rounds of every window through the timed loop end without a
	// refusal.
	benchtime := flag.Lookup("test.benchtime").Value.String()
	require.NoError(t, flag.Set("test.benchtime", "2x"))
	t.Cleanup(func() { require.NoError(t, flag.Set("test.benchtime", benchtime)) })
	for _, window := range windows {
		measured := false
		result := testing.Benchmark(func(b *testing.B) {
			firewall.dataplane.Bench(b, window.Packets(), window.Config(reset))
			measured = true
		})
		require.True(t, measured, "window %d runs its rounds", window.Start)
		require.Equal(t, 2, result.N)
	}
}

// Test_Replay_ClockTimesStateOut verifies that the clock of the dataplane
// follows the capture timestamps: a reply the capture holds three seconds
// after the connection opened finds the state expired and is denied, as
// it was while the traffic was live, where a replay with the clock
// standing still finds the state and lets it pass.
func Test_Replay_ClockTimesStateOut(t *testing.T) {
	ctx := t.Context()
	// The state of a connection that opened on a SYN lives two seconds.
	capture := writeCapture(t, []captureRecord{
		{Frame: taggedFrame(t, 100, "172.16.1.1", "192.0.2.5", layers.IPProtocolTCP, 40001, 80,
			tcpFlags{SYN: true})},
		{After: 3 * time.Second, Frame: taggedFrame(t, 100, "192.0.2.5", "172.16.1.1", layers.IPProtocolTCP, 80, 40001,
			tcpFlags{SYN: true, ACK: true})},
	})
	frames, skipped, err := readCapture(capture, 0)
	require.NoError(t, err)
	require.Empty(t, skipped)

	timed := newFirewall(t)
	seedFirewall(ctx, t, timed.Connection())
	placed := placeOnPort(t, timed, frames)
	outcome, err := replayCapture(timed.dataplane, placed, 1, true)
	require.NoError(t, err)
	require.Equal(t, "PD", string(outcome.Verdicts), "the reply finds the state expired")

	still := newFirewall(t)
	seedFirewall(ctx, t, still.Connection())
	outcome, err = replayCapture(still.dataplane, placed, 1, false)
	require.NoError(t, err)
	require.Equal(t, "PP", string(outcome.Verdicts), "with the clock standing still the state has not aged")

	// A burst of the default size would hold both packets, as they enter
	// the same port: the three seconds of the capture between them split
	// it, and the reply is denied as it is with a packet per round.
	bursted := newFirewall(t)
	seedFirewall(ctx, t, bursted.Connection())
	outcome, err = replayCapture(bursted.dataplane, placed, 32, true)
	require.NoError(t, err)
	require.Equal(t, 2, outcome.Bursts)
	require.Equal(t, 1, outcome.Output, "only the request is put out")
}

// Test_ReplayCapture_SplitsBurstsByCaptureTime verifies that a burst
// covers no more than a millisecond of the capture whatever its size, so
// the clock of the dataplane reaches every packet within that time of the
// moment it was captured.
func Test_ReplayCapture_SplitsBurstsByCaptureTime(t *testing.T) {
	frame := taggedFrame(t, 200, "203.0.113.9", "192.0.2.9", layers.IPProtocolUDP, 40003, 53, tcpFlags{})
	capture := writeCapture(t, []captureRecord{
		{Frame: frame},
		{After: 400 * time.Microsecond, Frame: frame},
		{After: 800 * time.Microsecond, Frame: frame},
		{After: 1200 * time.Microsecond, Frame: frame},
		{After: 5 * time.Millisecond, Frame: frame},
	})
	frames, skipped, err := readCapture(capture, 0)
	require.NoError(t, err)
	require.Empty(t, skipped)
	firewall := newFirewall(t)
	placed := placeOnPort(t, firewall, frames)

	outcome, err := replayCapture(firewall.dataplane, placed, 32, false)

	require.NoError(t, err)
	require.Equal(t, 5, outcome.Packets)
	// The first three packets lie within a millisecond of the first; the
	// fourth and the fifth each start a burst of their own.
	require.Equal(t, 3, outcome.Bursts)
}

// Test_NeedsPayloadReset_ReadsTheDevices verifies that a device whose
// handler rewrites a packet, by a tag or an encapsulation, selects the
// payload reset as a rewriting module does, and that a port and a
// generator alone do not.
func Test_NeedsPayloadReset_ReadsTheDevices(t *testing.T) {
	cases := []struct {
		name    string
		devices []string
		modules []string
		want    bool
	}{
		{name: "a port and a generator", devices: []string{"plain", "trafgen"}},
		{name: "a device of a VLAN", devices: []string{"plain", "vlan"}, want: true},
		{name: "an overlay device", devices: []string{"plain", "vxlan"}, want: true},
		{name: "a rewriting module", devices: []string{"plain"}, modules: []string{"nat64"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := &ynfb.InstanceInfoT{}
			for _, deviceType := range tc.devices {
				instance.Devices = append(instance.Devices, &ynfb.DeviceInfoT{Type: deviceType})
			}
			for _, moduleType := range tc.modules {
				module := &ynfb.ChainModuleInfoT{Type: moduleType}
				chain := &ynfb.FunctionChainInfoT{Modules: []*ynfb.ChainModuleInfoT{module}}
				instance.Functions = append(instance.Functions, &ynfb.FunctionInfoT{Chains: []*ynfb.FunctionChainInfoT{chain}})
			}

			require.Equal(t, tc.want, needsPayloadReset(snaptest.Instance(instance)))
		})
	}
}

// Test_ReadCapture_LimitStopsBeforeWhatFollows verifies that a limit is
// checked before the next record is read: a record after the packets
// asked for, truncated or not, fails nothing, where it fails a read of
// the whole capture.
func Test_ReadCapture_LimitStopsBeforeWhatFollows(t *testing.T) {
	frame := taggedFrame(t, 200, "203.0.113.9", "192.0.2.9", layers.IPProtocolUDP, 40003, 53, tcpFlags{})
	path := writeCapture(t, []captureRecord{{Frame: frame}, {After: time.Microsecond, Frame: frame}})
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.Write([]byte{0, 0, 0, 0, 0, 0})
	require.NoError(t, err)
	require.NoError(t, file.Close())

	_, _, err = readCapture(path, 0)
	require.Error(t, err, "a record cut short fails a read of the whole capture")

	frames, skipped, err := readCapture(path, 2)
	require.NoError(t, err)
	require.Len(t, frames, 2)
	require.Empty(t, skipped)
}

// Test_Replay_Restore_RefusesAGeneratorHoldingFrames verifies that a
// generator the target loaded with frames of its own is not replayed as
// captured with no frames: the write keeps the frames of the target, which
// would then run at the captured rate beside the frames of a capture.
func Test_Replay_Restore_RefusesAGeneratorHoldingFrames(t *testing.T) {
	ctx := t.Context()
	plan := func() harnessPlan {
		return makePlan(
			[]string{"port0"}, nil, []string{"plain", "trafgen"}, nil,
			func(string) uint64 { return 0 }, 0,
		)
	}
	// The capture holds a generator bound to a pipeline, of a rate and of no frame.
	original := newInstance(t, plan(), "")
	_, err := ynpb.NewPipelineServiceClient(original.Connection()).Update(ctx, &ynpb.UpdatePipelineRequest{
		Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "gen"}},
	})
	require.NoError(t, err)
	originalGenerators := trafgenpb.NewTrafgenServiceClient(original.Connection())
	_, err = originalGenerators.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{
		Name:   "tg0",
		Device: &commonpb.Device{Input: []*commonpb.DevicePipeline{{Name: "gen", Weight: 1}}},
	})
	require.NoError(t, err)
	_, err = originalGenerators.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "tg0", RatePps: 1000})
	require.NoError(t, err)
	snapshot := captureOf(t, ctx, original)

	// The target loaded the generator with frames of its own.
	target := newInstance(t, plan(), "")
	generators := trafgenpb.NewTrafgenServiceClient(target.Connection())
	_, err = generators.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{Name: "tg0"})
	require.NoError(t, err)
	frames := [][]byte{
		taggedFrame(t, 100, "10.1.2.3", "192.0.2.1", layers.IPProtocolUDP, 40000, 53, tcpFlags{}),
	}
	_, err = generators.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{Name: "tg0", Pcap: captureBytes(t, frames)})
	require.NoError(t, err)

	report, err := snapshot.Restore(ctx, target.Connection(), yanetsnap.RestoreOptions{})

	require.Error(t, err)
	require.Len(t, report.Failures, 1)
	require.Equal(t, "trafgen/tg0", report.Failures[0].Object)
	require.ErrorContains(t, errors.New(report.Failures[0].Err),
		"the target holds frames of the generator and the capture holds none; delete the device before the replay")
	held, err := generators.ShowPackets(ctx, &trafgenpb.ShowPacketsRequest{Name: "tg0"})
	require.NoError(t, err)
	require.Equal(t, frames, held.GetPackets())
	config, err := generators.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "tg0"})
	require.NoError(t, err)
	require.Zero(t, config.GetRatePps())
	live, err := yanetsnap.ReadInstance(ctx, target.Connection())
	require.NoError(t, err)
	for device := range live.AllDevices() {
		if string(device.Type()) == "trafgen" && string(device.Name()) == "tg0" {
			require.Zero(t, device.InputPipelinesLength(), "the guard left the generator unbound")
			return
		}
	}
	t.Fatal("generator missing after refused replay")
}

// Test_PlanHarness_TurnsTheNexthopCountersOffWhereTheCaptureHeldNone
// verifies that the route service of the replay leaves the counters of its
// nexthops out only when the capture holds a route with no counter name on
// any of them: that is how a gateway running with the counters turned off
// reads, where one that counts names every nexthop. A capture without a
// route leaves them on.
func Test_PlanHarness_TurnsTheNexthopCountersOffWhereTheCaptureHeldNone(t *testing.T) {
	instance := snaptest.Instance(&ynfb.InstanceInfoT{
		DpModules: []*ynfb.DPModuleInfoT{{Name: "route"}},
		Devices:   []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
	})
	routes := func(nexthops ...*routepb.FIBNexthop) *yanetsnap.Snapshot {
		return &yanetsnap.Snapshot{
			Instance: instance,
			Configs: []yanetsnap.Config{{Type: "route", Name: "route0", Response: &routepb.ShowFIBResponse{
				Entries: []*routepb.FIBEntry{{Nexthops: nexthops}},
			}}},
		}
	}
	cases := []struct {
		name     string
		snapshot *yanetsnap.Snapshot
		off      bool
	}{
		{name: "no route in the capture", snapshot: &yanetsnap.Snapshot{Instance: instance}},
		{
			name:     "a route with no counter to a nexthop",
			snapshot: routes(&routepb.FIBNexthop{Device: "port0"}, &routepb.FIBNexthop{Device: "port1"}),
			off:      true,
		},
		{
			name: "every nexthop named",
			snapshot: routes(
				&routepb.FIBNexthop{Device: "port0", Counter: "a"},
				&routepb.FIBNexthop{Device: "port1", Counter: "b"},
			),
		},
		{
			name:     "one nexthop named",
			snapshot: routes(&routepb.FIBNexthop{Device: "port0"}, &routepb.FIBNexthop{Device: "port1", Counter: "b"}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := planHarness(tc.snapshot, nil, 0)

			require.Equal(t, tc.off, plan.NexthopCountersDisabled)
			if tc.off {
				require.Contains(t, plan.Notes,
					"the capture holds routes with no counter to a nexthop: the replay serves them with the counters of nexthops turned off")
			} else {
				require.Empty(t, plan.Notes)
			}
		})
	}
}

// Test_Replay_SnapshotRoundTrip_RoutesWithoutNexthopCounters verifies that
// routes captured from a gateway that served them with the counters of
// their nexthops turned off replay with the counters turned off. Served
// with the counters on, the route service would name every nexthop, and
// the replayed configuration would differ from the capture.
func Test_Replay_SnapshotRoundTrip_RoutesWithoutNexthopCounters(t *testing.T) {
	ctx := t.Context()
	// The captured gateway turns the counters of nexthops off.
	plan := firewallPlan()
	plan.NexthopCountersDisabled = true
	original := newInstance(t, plan, "")
	seedFirewall(ctx, t, original.Connection())

	snapshot := captureOf(t, ctx, original)
	routes, ok := snapshot.ConfigResponse("route", "route0").(*routepb.ShowFIBResponse)
	require.True(t, ok)
	require.NotEmpty(t, routes.GetEntries())
	require.Empty(t, routes.GetEntries()[0].GetNexthops()[0].GetCounter(), "the capture holds no counter to the nexthop")

	replayed := newInstance(t, planHarness(snapshot, nil, 0), "")
	report, err := snapshot.Restore(ctx, replayed.Connection(), yanetsnap.RestoreOptions{})
	require.NoError(t, err)
	require.Empty(t, report.Unsupported)
	require.Empty(t, yanetsnap.Compare(snapshot, captureOf(t, ctx, replayed),
		yanetsnap.CompareOptions{Messages: true}))
}

// Test_PlanHarness_LoadsObjectsOfTheCapture verifies that the harness
// loads the object types the capture holds beyond the ones its module
// types link: the tables of a NAT64 map, and a ring with no packet dump.
func Test_PlanHarness_LoadsObjectsOfTheCapture(t *testing.T) {
	snapshot := &yanetsnap.Snapshot{
		Instance: snaptest.Instance(&ynfb.InstanceInfoT{
			DpModules: []*ynfb.DPModuleInfoT{{Name: "acl"}, {Name: "forward"}},
			Devices:   []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
		}),
		Maps:  []yanetsnap.Map{{Name: "nat0", Kind: fwstatemappb.Kind_NAT64}},
		Rings: []*ringpb.RingInfo{{Name: "ring0"}},
	}

	plan := planHarness(snapshot, nil, 0)
	require.Equal(t, []string{"port0"}, plan.Ports)
	require.Equal(t, []string{"fwstate_map_v4", "fwstate_map_v6", "nat64state_map", "ring"}, plan.Objects)
	require.True(t, plan.Rings)
	require.Contains(t, plan.Agents, ringAgent, "the rings are served under the agent of the packet dump")
}

// Test_Replay_AutomaticIngress_FollowsTheCapturedName verifies that the
// port the captured workers poll is found by its name: the registry of the
// capture may number its devices in another order than the replay does, so
// an index of the capture can name another device there.
func Test_Replay_AutomaticIngress_FollowsTheCapturedName(t *testing.T) {
	builder := flatbuffers.NewBuilder(128)
	workers := ynfb.WorkerCountersResponseT{Workers: []*ynfb.WorkerCounterT{{
		Assignments: []*ynfb.WorkerAssignmentT{{DeviceId: 2, QueueId: 0, Weight: 1}},
	}}}
	builder.Finish(workers.Pack(builder))
	// The capture numbers a device of a VLAN first and the polled port
	// last; the replay numbers its ports first.
	snapshot := &yanetsnap.Snapshot{
		Instance: snaptest.Instance(&ynfb.InstanceInfoT{Devices: []*ynfb.DeviceInfoT{
			{Type: "vlan", Name: "vlan100", Index: 0},
			{Type: "plain", Name: "port0", Index: 1},
			{Type: "plain", Name: "port1", Index: 2},
		}}),
		Workers: ynfb.GetRootAsWorkerCountersResponse(builder.FinishedBytes(), 0),
	}
	registry := []zone.Device{
		{Type: "plain", Name: "port0", Index: 0},
		{Type: "plain", Name: "port1", Index: 1},
		{Type: "vlan", Name: "vlan100", Index: 2},
	}

	require.Equal(t, "port1", automaticIngress(snapshot, registry))
}

// Test_Replay_AssignIngress_RefusesDeviceWithoutPort verifies that a
// capture is placed on a port alone: a VLAN device, which a forward rule
// reaches, and a name the configuration does not hold both refuse to take
// the packets.
func Test_Replay_AssignIngress_RefusesDeviceWithoutPort(t *testing.T) {
	ctx := t.Context()
	firewall := newFirewall(t)
	seedFirewall(ctx, t, firewall.Connection())
	registry, err := devices(firewall.dataplane)
	require.NoError(t, err)
	frames := []frame{{Data: []byte{0}}}

	cases := []struct {
		name      string
		ingress   string
		wantError string
	}{
		{
			name:      "device no port backs",
			ingress:   "vlan100",
			wantError: "device vlan100 is a vlan device, which does not receive",
		},
		{
			name:      "unknown device",
			ingress:   "port9",
			wantError: `device "port9" is not in the replayed configuration`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := assignIngress(nil, registry, frames, tc.ingress)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

// placeOnPort puts the frames on the port of the fixture.
func placeOnPort(t *testing.T, firewall *instance, frames []frame) []frame {
	t.Helper()
	registry, err := devices(firewall.dataplane)
	require.NoError(t, err)
	placed, _, err := assignIngress(nil, registry, frames, "port0")
	require.NoError(t, err)
	return placed
}

// newFirewall creates a dataplane of the devices and the modules the
// firewall of the test needs, with its control plane, loading the object
// types given beyond the ones the modules link.
func newFirewall(t *testing.T, objects ...string) *instance {
	t.Helper()
	return newInstance(t, firewallPlan(objects...), "")
}

// firewallPlan is the plan of the stateful firewall of two VLANs the tests
// seed.
//
// The VLAN devices are created by the seed itself: a port of their name
// would collide with them.
func firewallPlan(objects ...string) harnessPlan {
	return makePlan(
		[]string{"port0"},
		[]string{"acl", "fwstate", "forward", "route"},
		[]string{"plain", "vlan"},
		append(objectsOf([]string{"acl", "fwstate", "forward", "route"}), objects...),
		func(string) uint64 { return 64 << 20 },
		0,
	)
}

// captureOf captures what the gateway of an instance serves and loads the
// snapshot.
func captureOf(t *testing.T, ctx context.Context, firewall *instance) *yanetsnap.Snapshot {
	t.Helper()

	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(ctx, firewall.Connection(), writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot
}

// firewallRules passes HTTPS, drops UDP and tracks outbound connections.
//
// HTTPS requires a TCP header. The other IP rules also match later fragments.
func firewallRules() []aclshm.ACLRule {
	devices := filter.Devices{{Name: "vlan100"}}
	clients := []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")}
	private := []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("172.16.0.0/12")}
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	all := filter.ProtoRanges{{To: 255}}
	count := aclshm.ACLAction{Kind: aclshm.ActionCount}
	allow := aclshm.ACLAction{Kind: aclshm.ActionAllow}
	deny := aclshm.ACLAction{Kind: aclshm.ActionDeny}
	return []aclshm.ACLRule{
		{
			Kind: aclshm.RuleKindL4, Devices: devices, Counter: "https",
			Src4s: clients, Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")},
			Transports:    []aclshm.Transport{{Protocol: aclshm.TransportTCP}},
			SrcPortRanges: filter.PortRanges{{To: 65535}}, DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
			Actions: []aclshm.ACLAction{count, allow},
		},
		{
			Kind: aclshm.RuleKindL3, Devices: devices, Counter: "udp", Src4s: clients, Dst4s: any4,
			ProtoRanges: filter.ProtoRanges{{From: 17, To: 17}}, Actions: []aclshm.ACLAction{count, deny},
		},
		{
			Kind: aclshm.RuleKindL3, Devices: devices, Counter: "outbound", Src4s: private, Dst4s: any4,
			ProtoRanges: all, Actions: []aclshm.ACLAction{count, {Kind: aclshm.ActionCreateState}, allow},
		},
		{
			Kind: aclshm.RuleKindL3, Devices: devices, Counter: "inbound", Src4s: any4, Dst4s: private,
			ProtoRanges: all, Actions: []aclshm.ACLAction{count, {Kind: aclshm.ActionCheckState}, deny},
		},
		{Kind: aclshm.RuleKindL2, Devices: devices, Counter: "default", Actions: []aclshm.ACLAction{count, deny}},
	}
}

// seedFirewall configures the stateful firewall of the test through the
// gateway, the way a client does.
func seedFirewall(ctx context.Context, t *testing.T, connection grpc.ClientConnInterface) {
	t.Helper()

	maps := fwstatemappb.NewFWStateMapServiceClient(connection)
	apply(t, seedMap4, &fwstatemappb.CreateMapRequest{}, func(request *fwstatemappb.CreateMapRequest) error {
		_, err := maps.CreateMap(ctx, request)
		return err
	})
	apply(t, seedMap6, &fwstatemappb.CreateMapRequest{}, func(request *fwstatemappb.CreateMapRequest) error {
		_, err := maps.CreateMap(ctx, request)
		return err
	})

	states := fwstatepb.NewFWStateServiceClient(connection)
	apply(t, seedFirewallState, &fwstatepb.UpdateConfigRequest{}, func(request *fwstatepb.UpdateConfigRequest) error {
		_, err := states.UpdateConfig(ctx, request)
		return err
	})

	snapshot, err := aclsnapshot.Build(flatbuffers.NewBuilder(0), "acl0", firewallRules(), "fw4", "fw6")
	require.NoError(t, err)
	_, err = aclfb.NewACLServiceClient(connection).UpdateConfig(ctx, snapshot.UpdateConfig())
	require.NoError(t, err)

	routes := routepb.NewRouteServiceClient(connection)
	apply(t, seedRoute, &routepb.UpdateFIBRequest{}, func(request *routepb.UpdateFIBRequest) error {
		_, err := routes.UpdateFIB(ctx, request)
		return err
	})

	forwarding := forwardpb.NewForwardServiceClient(connection)
	for _, document := range []string{seedClassify, seedUntag} {
		apply(t, document, &forwardpb.UpdateConfigRequest{}, func(request *forwardpb.UpdateConfigRequest) error {
			_, err := forwarding.UpdateConfig(ctx, request)
			return err
		})
	}

	functions := ynfb.NewFunctionServiceClient(connection)
	for _, request := range []*ynfb.UpdateFunctionRequest{
		firewallFunction("fn:classify", &commonfb.ModuleIdT{Type: "forward", Name: "split"}),
		firewallFunction("fn:untag", &commonfb.ModuleIdT{Type: "forward", Name: "untag"}),
		firewallFunction("fn:acl", &commonfb.ModuleIdT{Type: "acl", Name: "acl0"}, &commonfb.ModuleIdT{Type: "fwstate", Name: "fw0"}),
		firewallFunction("fn:route", &commonfb.ModuleIdT{Type: "route", Name: "route0"}),
	} {
		_, err := functions.Update(ctx, xgrpc.WrapFlatBuffer[ynfb.UpdateFunctionRequest](request.Table().Bytes))
		require.NoError(t, err)
	}

	pipelines := ynpb.NewPipelineServiceClient(connection)
	for _, document := range []string{seedPipelineClassify, seedPipelineUntag, seedPipelineIn, seedPipelineBypass, seedPipelineEgress} {
		apply(t, document, &ynpb.UpdatePipelineRequest{}, func(request *ynpb.UpdatePipelineRequest) error {
			_, err := pipelines.Update(ctx, request)
			return err
		})
	}

	vlans := vlanpb.NewDeviceVlanServiceClient(connection)
	for _, document := range []string{seedDeviceVLAN100, seedDeviceVLAN200} {
		apply(t, document, &vlanpb.UpdateDeviceVlanRequest{}, func(request *vlanpb.UpdateDeviceVlanRequest) error {
			_, err := vlans.UpdateDevice(ctx, request)
			return err
		})
	}

	ports := plainpb.NewDevicePlainServiceClient(connection)
	apply(t, seedDevicePort, &plainpb.UpdateDevicePlainRequest{}, func(request *plainpb.UpdateDevicePlainRequest) error {
		_, err := ports.UpdateDevice(ctx, request)
		return err
	})
}

// firewallFunction gives every module the same single processing path.
func firewallFunction(name string, modules ...*commonfb.ModuleIdT) *ynfb.UpdateFunctionRequest {
	return ynfb.NewFunctionUpdate(&ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: name},
		Chains: []*ynfb.FunctionChainT{{
			Chain: &ynfb.ChainT{Name: "default", Modules: modules}, Weight: 1,
		}},
	})
}

// apply sends one write built from a document in the form a snapshot
// stores.
func apply[Request proto.Message](
	t *testing.T,
	document string,
	request Request,
	write func(Request) error,
) {
	t.Helper()
	require.NoError(t, yanetsnap.Decode([]byte(document), request))
	require.NoError(t, write(request))
}

// captureOutcome is what one dataplane did to the capture of the test.
type captureOutcome struct {
	verdicts  []byte
	ruleHits  string
	forwarded int
}

// forwardCapture sends the capture through a dataplane, one packet per
// round. A snapshot is given for a replayed dataplane and lets the port
// be chosen from the workers of the capture; nil names the port of the
// fixture.
func forwardCapture(
	t *testing.T,
	firewall *instance,
	capture string,
	snapshot *yanetsnap.Snapshot,
) captureOutcome {
	t.Helper()

	frames, skipped, err := readCapture(capture, 0)
	require.NoError(t, err)
	require.Empty(t, skipped)
	registry, err := devices(firewall.dataplane)
	require.NoError(t, err)

	ingress := "port0"
	if snapshot != nil {
		ingress = "auto"
	}
	placed, choice, err := assignIngress(snapshot, registry, frames, ingress)
	require.NoError(t, err)
	require.Equal(t, "port port0 (registry index 0)", choice, "the packets enter on the port of the capture")

	outcome, err := replayCapture(firewall.dataplane, placed, 1, true)
	require.NoError(t, err)
	_, expanded, err := moduleCounters(firewall.dataplane.Instance(), "acl")
	require.NoError(t, err)
	return captureOutcome{
		verdicts:  outcome.Verdicts,
		ruleHits:  formatRuleHits(expanded),
		forwarded: outcome.class(verdictForwarded),
	}
}

// writeFirewallCapture writes the capture of the test and returns its path.
//
// In capture order: an HTTPS packet VLAN 100 passes, a DNS query VLAN 100
// is denied, an outbound connection VLAN 100 creates state, its reply
// passes on that state, an HTTPS packet of an unknown source is denied, a
// truncated packet VLAN 100 is refused by the parser, and a DNS query
// VLAN 200 bypasses the firewall and is dropped where its device ends.
func writeFirewallCapture(t *testing.T) string {
	t.Helper()

	return writeCapture(t, []captureRecord{
		{Frame: taggedFrame(t, 100, "10.1.2.3", "192.0.2.1", layers.IPProtocolTCP, 40000, 443, tcpFlags{})},
		{After: time.Millisecond, Frame: taggedFrame(t, 100, "10.1.2.3", "192.0.2.1", layers.IPProtocolUDP, 40000, 53, tcpFlags{})},
		{After: 2 * time.Millisecond, Frame: taggedFrame(t, 100, "172.16.1.1", "192.0.2.5", layers.IPProtocolTCP, 40001, 80, tcpFlags{})},
		{After: 3 * time.Millisecond, Frame: taggedFrame(t, 100, "192.0.2.5", "172.16.1.1", layers.IPProtocolTCP, 80, 40001, tcpFlags{})},
		{After: 4 * time.Millisecond, Frame: taggedFrame(t, 100, "203.0.113.9", "192.0.2.1", layers.IPProtocolTCP, 40002, 443, tcpFlags{})},
		{After: 5 * time.Millisecond, Frame: truncatedTaggedFrame(100)},
		{After: 6 * time.Millisecond, Frame: taggedFrame(t, 200, "203.0.113.9", "192.0.2.9", layers.IPProtocolUDP, 40003, 53, tcpFlags{})},
	})
}

// captureRecord is one packet of a capture of the tests and the time
// between the first packet of the capture and it.
type captureRecord struct {
	After time.Duration
	Frame []byte
}

// writeCapture writes the records as a capture file and returns its path.
func writeCapture(t *testing.T, records []captureRecord) string {
	t.Helper()

	timestamp := time.Unix(1_700_000_000, 0)
	path := filepath.Join(t.TempDir(), "capture.pcap")
	file, err := os.Create(path)
	require.NoError(t, err)
	defer file.Close()
	writer := pcapgo.NewWriter(file)
	require.NoError(t, writer.WriteFileHeader(65535, layers.LinkTypeEthernet))
	for _, record := range records {
		info := gopacket.CaptureInfo{
			Timestamp:     timestamp.Add(record.After),
			CaptureLength: len(record.Frame),
			Length:        len(record.Frame),
		}
		require.NoError(t, writer.WritePacket(info, record.Frame))
	}
	return path
}

// truncatedTaggedFrame builds an Ethernet frame whose 802.1Q tag is whole
// and whose IPv4 header is not: the parser refuses it.
func truncatedTaggedFrame(vlan uint16) []byte {
	frame := []byte{
		0x02, 0, 0, 0, 0, 2, 0x02, 0, 0, 0, 0, 1, 0x81, 0x00,
		byte(vlan >> 8), byte(vlan), 0x08, 0x00, 0x45, 0, 0, 0,
	}
	return frame
}

// tcpFlags are the flags the TCP segment of a frame carries; a UDP
// datagram carries none.
type tcpFlags struct {
	SYN bool
	ACK bool
}

// taggedFrame builds an Ethernet frame carrying one 802.1Q tag and an
// IPv4 packet of the transport protocol and ports given.
func taggedFrame(
	t *testing.T,
	vlan uint16,
	source, destination string,
	protocol layers.IPProtocol,
	sourcePort, destinationPort uint16,
	flags tcpFlags,
) []byte {
	t.Helper()

	var transport gopacket.SerializableLayer
	switch protocol {
	case layers.IPProtocolTCP:
		transport = &layers.TCP{
			SrcPort: layers.TCPPort(sourcePort),
			DstPort: layers.TCPPort(destinationPort),
			SYN:     flags.SYN,
			ACK:     flags.ACK,
			Seq:     1,
			Window:  65535,
		}
	case layers.IPProtocolUDP:
		transport = &layers.UDP{
			SrcPort: layers.UDPPort(sourcePort),
			DstPort: layers.UDPPort(destinationPort),
		}
	default:
		t.Fatalf("protocol %d has no transport header in this fixture", protocol)
	}
	// The transport checksum covers the addresses of the IP header.
	network := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: protocol,
		SrcIP:    net.ParseIP(source),
		DstIP:    net.ParseIP(destination),
	}
	require.NoError(t, transport.(interface {
		SetNetworkLayerForChecksum(gopacket.NetworkLayer) error
	}).SetNetworkLayerForChecksum(network))

	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 2},
			EthernetType: layers.EthernetTypeDot1Q,
		},
		&layers.Dot1Q{VLANIdentifier: vlan, Type: layers.EthernetTypeIPv4},
		network,
		transport,
		gopacket.Payload(bytes.Repeat([]byte("yanet"), 8)),
	))
	return buffer.Bytes()
}
