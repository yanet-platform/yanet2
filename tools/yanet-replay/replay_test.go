// Package replay_test reproduces a captured configuration on the
// dataplane of this build and sends a packet capture through it.
//
// It is a test package: the dataplane runs on the harness of the tests, in
// a helper process that only test code drives, so it needs no device, no
// hugepages and no privileges. Its control plane is the real gateway with
// the real module services, served on an in-memory listener, so a snapshot
// is replayed the way a live one is and every compile runs the production
// code. What stays out is the receive and the transmit of a real port: a
// pipeline round here starts where a worker deposits the batch it polled.
//
// The flags name what to replay and stay at their defaults under the test
// run of the tree:
//
//	go test ./tools/yanet-replay -run '^Test_Replay_CaptureOrder$' -v -args -snapshot ~/snapshots/fw3 -pcap kni0-0.pcap
//	go test ./tools/yanet-replay -run '^$' -bench '^Benchmark_Replay_Windows$' -args -snapshot ~/snapshots/fw3 -pcap kni0-0.pcap
//
// tools/yanet-replay.sh runs either behind one command line.
package replay_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_Replay_CaptureOrder verifies that the configuration a snapshot
// names replays onto the dataplane of this build as captured, and is the
// sequential pass of the tool: driven by the flags, it serves the replay
// where asked to until interrupted and then sends a capture through it in
// capture order.
//
// Nothing is reproduced without a snapshot, so the test run of the tree
// skips it.
func Test_Replay_CaptureOrder(t *testing.T) {
	options, err := parseOptions()
	if err != nil {
		t.Fatal(err)
	}
	if options.Snapshot == "" && options.Serve == "" {
		t.Skip("no -snapshot names a configuration to replay and -serve names no address")
	}
	if options.Snapshot == "" && options.Pcap != "" {
		t.Fatal("a capture is sent through a snapshot: pass -snapshot")
	}
	replay(t, options, os.Stdout)
}

// replay reproduces the configuration the options name, serves it where
// asked to until interrupted, and sends the capture through it.
func replay(tb testing.TB, options replayOptions, output io.Writer) {
	tb.Helper()

	replayed, snapshot := reproduce(tb, options, output)
	if options.Serve != "" {
		// The address is served by the time the first call went through.
		fmt.Fprintf(output, "serving the gateway on %s until interrupted\n", options.Serve)
		served, stop := signal.NotifyContext(tb.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		<-served.Done()
	}
	if options.Pcap == "" {
		return
	}
	silenceGenerators(tb, snapshot, replayed.Connection(), output)
	replayPcap(tb, options, snapshot, replayed, output)
}

// silenceGenerators stops every generator of the replay that runs, and
// says so for each.
//
// The capture already holds what reached the port while it was taken, the
// frames of a generator included, and a generator left running would send
// its frames beside those of the capture as the clock of the sequential
// pass moves: the counts, the verdicts and the counters would then be of
// another traffic. A generator keeps its pipelines and its frames; a rate
// of zero is what stops it, and the snapshot is left as it was captured.
func silenceGenerators(
	tb testing.TB,
	snapshot *yanetsnap.Snapshot,
	connection grpc.ClientConnInterface,
	output io.Writer,
) {
	tb.Helper()

	client := trafgenfb.NewTrafgenServiceClient(connection)
	for _, info := range snapshot.Configs {
		if info.Type != "trafgen" {
			continue
		}
		name := info.Name
		current, err := client.ShowConfig(tb.Context(), trafgenfb.NewShowConfigRequest(name))
		if err != nil {
			tb.Fatal(err)
		}
		settings := current.Settings(nil).UnPack()
		if settings.RatePps == 0 {
			continue
		}
		settings.RatePps = 0
		if _, err := client.UpdateConfig(tb.Context(), trafgenfb.NewUpdateConfigRequest(name, settings)); err != nil {
			tb.Fatalf("stop the generator %s: %v", name, err)
		}
		fmt.Fprintf(output, "generator %s stopped for the capture: its frames would run beside those of the capture\n", name)
	}
}

// reproduce creates the dataplane of this build and, when the options name
// a snapshot, replays it onto the dataplane. The snapshot is nil without
// one, and a snapshot that misses an object of the configuration is
// refused.
func reproduce(tb testing.TB, options replayOptions, output io.Writer) (*instance, *yanetsnap.Snapshot) {
	tb.Helper()

	var snapshot *yanetsnap.Snapshot
	var plan harnessPlan
	// heldOut names the objects the comparison leaves out, on both sides.
	heldOut := map[string]bool{}
	if options.Snapshot != "" {
		loaded, err := yanetsnap.Load(options.Snapshot)
		if err != nil {
			tb.Fatal(err)
		}
		snapshot = loaded
		for _, issue := range snapshot.Issues {
			fmt.Fprintln(output, "not captured: "+issue)
		}
		if err := whole(snapshot); err != nil {
			tb.Fatal(err)
		}
		plan = planHarness(snapshot, splitList(options.Devices), options.CPMemory)
		// A port the plan holds beyond the capture was added for the
		// scenario. Nothing of the snapshot describes it, so the
		// comparison leaves it out.
		captured := map[string]bool{}
		for info := range snapshot.Instance.AllDevices() {
			if info.Logical() && slices.Contains(plan.Ports, string(info.Name())) {
				tb.Fatal(fmt.Errorf("port %s conflicts with a captured logical device", info.Name()))
			}
			if string(info.Type()) == "plain" {
				captured[string(info.Name())] = true
			}
		}
		for _, port := range plan.Ports {
			if !captured[port] {
				heldOut["device plain/"+port] = true
				plan.Notes = append(plan.Notes, fmt.Sprintf(
					"port %s is not in the snapshot: it is added for the scenario and is left out of the comparison", port,
				))
			}
		}
	} else {
		plan = makePlan(
			splitList(options.Devices), splitList(options.Modules), splitList(options.Adapters),
			objectsOf(splitList(options.Modules)),
			func(string) uint64 { return 0 },
			options.CPMemory,
		)
	}
	for _, note := range plan.Notes {
		fmt.Fprintln(output, "note: "+note)
	}

	fmt.Fprintf(output, "creating the dataplane: control plane zone %s, agents %s\n",
		byteSize(plan.CPMemory), describeAgents(plan))
	var instanceOptions []instanceOption
	if options.Verbose {
		instanceOptions = append(instanceOptions, WithLog(logger()))
	}
	replayed := newInstance(tb, plan, options.Serve, instanceOptions...)
	if snapshot == nil {
		return replayed, nil
	}

	// The types without a control plane in this process are left out of
	// the replay on purpose, so the report names their objects instead of
	// a failed write per object, and the comparison holds them out: it
	// still covers the rest of the configuration.
	serviced := map[string]bool{}
	for _, objectType := range plan.Serviced {
		serviced[objectType] = true
		if objectType == "fwstate" {
			serviced["fwstate-receive"] = true
		}
	}
	for config := range snapshot.Instance.AllCpConfigs() {
		if serviced[string(config.Type())] {
			continue
		}
		object := string(config.Type()) + "/" + string(config.Name())
		fmt.Fprintf(output, "not replayed: config %s: module type %s has no control plane in this tool\n",
			object, string(config.Type()))
		heldOut["config "+object] = true
	}
	progress := func(string) {}
	if options.Verbose {
		progress = func(message string) { fmt.Fprintln(output, message) }
	}
	report, restoreErr := snapshot.Restore(tb.Context(), replayed.Connection(), yanetsnap.RestoreOptions{
		ConfigTypes: serviced,
		DeviceTypes: serviced,
		KeepGoing:   true,
		Progress:    progress,
	})
	for _, unsupported := range report.Unsupported {
		fmt.Fprintln(output, "not replayed: "+unsupported)
	}
	for _, failure := range report.Failures {
		fmt.Fprintln(output, "failed: "+failure.String())
	}
	if restoreErr != nil {
		tb.Fatalf("the configuration could not be reproduced: %v", restoreErr)
	}
	fmt.Fprintf(output, "replayed %d objects\n", report.Applied)

	verifyReplay(tb, options, snapshot, heldOut, replayed.Connection(), output)
	return replayed, snapshot
}

// verifyReplay checks the replayed configuration against the snapshot,
// holding out the objects the replay said it could not replay.
func verifyReplay(
	tb testing.TB,
	options replayOptions,
	snapshot *yanetsnap.Snapshot,
	heldOut map[string]bool,
	connection grpc.ClientConnInterface,
	output io.Writer,
) {
	tb.Helper()

	var differences []string
	if options.Verify {
		temporary := tb.TempDir()
		writer, err := yanetsnap.NewWriter(temporary, "in-process")
		if err != nil {
			tb.Fatal(err)
		}
		// A read the replay cannot serve is a difference like any other:
		// the capture records it and the comparison reports the object.
		if err := yanetsnap.Dump(tb.Context(), connection, writer, yanetsnap.DumpOptions{}); err != nil {
			if _, recorded := errors.AsType[*yanetsnap.CaptureProblem](err); !recorded {
				tb.Fatal(err)
			}
		}
		replayed, err := yanetsnap.Load(temporary)
		if err != nil {
			tb.Fatal(err)
		}
		differences = yanetsnap.Compare(snapshot, replayed, yanetsnap.CompareOptions{Messages: true, Except: heldOut})
	} else {
		live, err := yanetsnap.ReadInstance(tb.Context(), connection)
		if err != nil {
			tb.Fatal(err)
		}
		differences = yanetsnap.CompareRegistries(snapshot.Instance, live, heldOut)
	}
	for _, difference := range differences {
		fmt.Fprintln(output, "differs from the snapshot: "+difference)
	}
	if len(differences) > 0 {
		tb.Fatal("the replayed configuration differs from the snapshot")
	}
	fmt.Fprintln(output, "the replayed configuration matches the snapshot")
}

// whole reports whether the snapshot holds every object of the
// configuration the captured gateway served. A replay of one that does
// not would run another configuration: nothing vouches for what a missed
// object held. The registry views a capture keeps as a record are not
// objects of the configuration.
func whole(snapshot *yanetsnap.Snapshot) error {
	if missed := snapshot.Missed(); len(missed) > 0 {
		return fmt.Errorf("%d objects of the configuration were not captured", len(missed))
	}
	return nil
}

// Test_Whole_RefusesASnapshotThatMissesAnObject verifies that a snapshot
// the capture did not make whole is refused, by an object of the
// configuration as by a class of them and by the view of the workers,
// and that the views kept as a record are passed over.
func Test_Whole_RefusesASnapshotThatMissesAnObject(t *testing.T) {
	// The views kept as a record are missed.
	snapshot := &yanetsnap.Snapshot{
		Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
		Manifest: yanetsnap.Manifest{Files: []yanetsnap.Entry{
			{Kind: yanetsnap.KindServices, Path: "services.fb", Error: "services: away"},
			{Kind: yanetsnap.KindDevices, Path: "devices.fb", Error: "devices: away"},
		}},
	}
	require.NoError(t, whole(snapshot), "a view kept as a record is no object of the configuration")

	// A ring, the listing of the rings and the view of the workers are
	// missed on top of them.
	snapshot.Manifest.Files = append(snapshot.Manifest.Files,
		yanetsnap.Entry{Kind: yanetsnap.KindRing, Name: "ring0", Path: "objects/ring/ring0.fb",
			Error: "rings ring0: away"},
		yanetsnap.Entry{Kind: yanetsnap.KindRing, Path: "objects/ring",
			Attributes: map[string]string{"class": "rings"}, Error: "rings: away"},
		yanetsnap.Entry{Kind: yanetsnap.KindWorkers, Path: "workers.fb", Error: "workers: away"},
	)

	require.ErrorContains(t, whole(snapshot), "3 objects of the configuration were not captured")
}

// refusedTB is the testing handle of a run that is made where a test
// cannot fail: it keeps the message of the first fatal failure and ends
// its goroutine, as a failure ends a test, and hands everything else to
// the test that made it.
type refusedTB struct {
	testing.TB
	message string
}

func (m *refusedTB) Fatal(arguments ...any) {
	m.message = fmt.Sprint(arguments...)
	runtime.Goexit()
}

func (m *refusedTB) Fatalf(format string, arguments ...any) {
	m.message = fmt.Sprintf(format, arguments...)
	runtime.Goexit()
}

// countingInspect answers the instance description of an empty gateway
// and counts the calls it is asked.
type countingInspect struct {
	ynfb.UnimplementedInspectServiceServer
	calls atomic.Int64
}

func (m *countingInspect) Inspect(
	ctx context.Context,
	request *ynfb.InspectRequest,
) (*xgrpc.FlatBuffer[ynfb.InspectResponse], error) {
	m.calls.Add(1)
	return xgrpc.WrapFlatBuffer[ynfb.InspectResponse](snaptest.Inspect(&ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})), nil
}

// gatewayScopeName is the scope of the gateway as the gateway spells it,
// which the fake below answers and no other.
const gatewayScopeName = "gateway"

// servingReadiness is the readiness service of a fake gateway: it answers
// the scope of the gateway as not ready for as many calls as the test
// says, then as ready or with the status the test says. A scope it is not
// asked for, or any scope at all when mute, it leaves out.
type servingReadiness struct {
	ynfb.ReadinessServiceServer
	notReady atomic.Int64
	// ending is the status the service answers once it waits no more; nil
	// has it answer ready.
	ending error
	// mute has the service answer no scope at all.
	mute  bool
	calls atomic.Int64
}

func (m *servingReadiness) Ready(
	ctx context.Context,
	request *readinessfb.ReadyRequest,
) (*xgrpc.FlatBuffer[readinessfb.ReadyResponse], error) {
	m.calls.Add(1)
	state := readinessfb.StateSTATE_READY
	if m.notReady.Add(-1) >= 0 {
		state = readinessfb.StateSTATE_NOT_READY
	} else if m.ending != nil {
		return nil, m.ending
	}
	response := &readinessfb.ReadyResponseT{}
	if !m.mute {
		for _, name := range request.UnPack().Scopes {
			if name == gatewayScopeName {
				response.Scopes = append(response.Scopes, &readinessfb.ScopeT{Name: name, State: state})
			}
		}
	}
	return response.Encode()
}

// Test_WaitReady_WaitsForTheGatewayToSaySo verifies that the wait for a
// gateway ends when it reports its scope ready and not before: the gateway
// serves before the services it hosts have registered, so a call made
// earlier can meet one it does not know. A gateway that never turns ready
// ends the wait with the context, and so does a call that reports the end
// of the context, which it does a moment before the context itself. An
// answer that names no scope of the gateway fails the wait at once: there
// is nothing there to wait for.
func Test_WaitReady_WaitsForTheGatewayToSaySo(t *testing.T) {
	dial := func(t *testing.T, readiness *servingReadiness) *grpc.ClientConn {
		t.Helper()

		listener := bufconn.Listen(1 << 20)
		server := grpc.NewServer()
		ynfb.RegisterReadinessServiceServer(server, readiness)
		served := make(chan error, 1)
		go func() { served <- server.Serve(listener) }()
		t.Cleanup(func() {
			server.Stop()
			<-served
		})
		connection, err := yanetsnap.Dial(yanetsnap.Endpoint{
			Target: "passthrough:///fake",
			Dialer: func(ctx context.Context, _ string) (net.Conn, error) {
				return listener.DialContext(ctx)
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		return connection
	}

	// The gateway turns ready after three answers that say it is not.
	notYet := &servingReadiness{}
	notYet.notReady.Store(3)
	require.NoError(t, waitReady(t.Context(), dial(t, notYet)))
	require.GreaterOrEqual(t, notYet.calls.Load(), int64(4), "the wait asks until the gateway is ready")

	// One that never does ends the wait with the context.
	never := &servingReadiness{}
	never.notReady.Store(1 << 62)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, waitReady(ctx, dial(t, never)), context.DeadlineExceeded)

	// An answer that names no scope of the gateway is not waited out.
	mute := &servingReadiness{mute: true}
	require.ErrorContains(t, waitReady(t.Context(), dial(t, mute)),
		`the gateway reports no scope "gateway" of its own`)
	require.Equal(t, int64(1), mute.calls.Load(), "the wait stops at the first such answer")

	// A call that reports the end of its context ends the wait with it.
	cases := []struct {
		name   string
		status error
		want   error
	}{
		{name: "cancelled", status: status.Error(codes.Canceled, "stopped"), want: context.Canceled},
		{name: "past its deadline", status: status.Error(codes.DeadlineExceeded, "late"), want: context.DeadlineExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ended := &servingReadiness{ending: tc.status}
			ended.notReady.Store(2)

			require.ErrorIs(t, waitReady(t.Context(), dial(t, ended)), tc.want)
			require.Equal(t, int64(3), ended.calls.Load(), "the wait asks until the call reports the end")
		})
	}
}

// Test_NewInstance_CostsLittleHeap verifies that an instance leaves little
// in the heap once it is closed. The connection of the harness once took
// two buffers of a gigabyte each, which a repeated test piled up until the
// machine ran out of memory.
func Test_NewInstance_CostsLittleHeap(t *testing.T) {
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	t.Run("instance", func(t *testing.T) {
		instance := newInstance(t, planHarness(&yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}, nil, 0), "")
		_, err := yanetsnap.ReadInstance(t.Context(), instance.Connection())
		require.NoError(t, err)
	})

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	left := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	require.Less(t, left, int64(heapBudget), "bytes of heap an instance leaves behind")
}

// Test_NewInstance_RefusesAnAddressAnotherServerHolds verifies that an
// instance asked to serve an address another server holds is refused
// before it is created. The replay makes its own calls to the address it
// serves, so a listener bound after the first call would carry the writes
// of a snapshot to that server.
func Test_NewInstance_RefusesAnAddressAnotherServerHolds(t *testing.T) {
	// A server of another gateway holds the address and counts the calls
	// it is asked.
	foreign := grpc.NewServer()
	inspected := &countingInspect{}
	ynfb.RegisterInspectServiceServer(foreign, inspected)
	holding, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- foreign.Serve(holding) }()
	t.Cleanup(func() {
		foreign.Stop()
		<-served
	})
	address := holding.Addr().String()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)

	cases := []struct {
		name   string
		listen string
	}{
		{name: "the address itself", listen: address},
		{name: "the wildcard address over it", listen: "0.0.0.0:" + port},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failed := &refusedTB{TB: t, message: "the instance was created"}
			var created *instance
			done := make(chan struct{})
			go func() {
				defer close(done)
				created = newInstance(failed, planHarness(&yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
				}, nil, 0), tc.listen)
			}()
			<-done

			require.ErrorContains(t, errors.New(failed.message), "address already in use")
			if created == nil {
				// Nothing was created, so nothing could call.
				require.Zero(t, inspected.calls.Load())
				return
			}
			// Only an instance that was not refused gets here. One call
			// through its connection shows where the calls of a replay go.
			_, err := yanetsnap.ReadInstance(t.Context(), created.Connection())
			require.NoError(t, err)
			require.Zero(t, inspected.calls.Load(),
				"the calls of the replay reached the server that holds the address")
		})
	}
}

// Test_Replay_AddsAPortTheCaptureLacks verifies that a port the plan
// holds beyond the capture is created and left out of the comparison, by
// names and by whole messages: nothing of the snapshot describes it.
func Test_Replay_AddsAPortTheCaptureLacks(t *testing.T) {
	cases := []struct {
		name     string
		devices  string   // the ports added on the command line
		captured []string // the ports of the capture
		added    string   // the port the plan holds beyond the capture
	}{
		{
			name:     "a port beside the captured one",
			devices:  "port1",
			captured: []string{"port0"},
			added:    "port1",
		},
		{
			name:  "the port of a capture that holds none",
			added: "port0",
		},
	}
	for _, tc := range cases {
		for _, verify := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, whole messages %t", tc.name, verify), func(t *testing.T) {
				instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
				if len(tc.captured) > 0 {
					instance.InstanceInfo.Devices = []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}}
				}
				snapshot := writeSnapshot(t, instance, unboundPort)
				var output bytes.Buffer

				replayed, _ := reproduce(t, replayOptions{
					Snapshot: snapshot.Dir, Devices: tc.devices, Verify: verify,
				}, &output)

				require.Contains(t, output.String(), "note: port "+tc.added+
					" is not in the snapshot: it is added for the scenario and is left out of the comparison\n")
				live, err := yanetsnap.ReadInstance(t.Context(), replayed.Connection())
				require.NoError(t, err)
				var ports []string
				for device := range live.AllDevices() {
					if string(device.Type()) == "plain" {
						ports = append(ports, string(device.Name()))
					}
				}
				require.Equal(t, append(tc.captured, tc.added), ports)
			})
		}
	}
}

// Test_Reproduce_RejectsLogicalPortCollision verifies that neither a requested
// port nor the fallback port can give a captured logical device a physical exit.
func Test_Reproduce_RejectsLogicalPortCollision(t *testing.T) {
	for _, tc := range []struct {
		name, device, ports string
	}{
		{name: "explicit port conflicts with a logical device", device: "tenant0", ports: "tenant0"},
		{name: "fallback port conflicts with a logical device", device: "port0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := writeSnapshot(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
				Devices: []*ynfb.DeviceInfoT{{Type: "plain", Name: tc.device, Logical: true}},
			}}, unboundPort)
			failed := &refusedTB{TB: t, message: "the replay was not refused"}
			done := make(chan struct{})
			go func() {
				defer close(done)
				reproduce(failed, replayOptions{Snapshot: snapshot.Dir, Devices: tc.ports, Verify: true}, io.Discard)
			}()
			<-done
			require.Equal(t, "port "+tc.device+" conflicts with a captured logical device", failed.message)
		})
	}
}

// Test_Reproduce_RefusesASnapshotThatMissesAnObject verifies that the
// replay refuses a snapshot that misses an object of the configuration,
// before it creates a dataplane, and lists what the capture missed.
func Test_Reproduce_RefusesASnapshotThatMissesAnObject(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	writer.Fail(yanetsnap.Entry{
		Kind: yanetsnap.KindRing, Name: "ring0", Path: yanetsnap.ObjectPath(yanetsnap.KindRing, "", "ring0"),
	}, errors.New("rings ring0: away"))
	_, err = writer.Finish()
	require.NoError(t, err)

	failed := &refusedTB{TB: t, message: "the replay was not refused"}
	var output bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		reproduce(failed, replayOptions{Snapshot: directory}, &output)
	}()
	<-done

	require.Equal(t, "1 objects of the configuration were not captured", failed.message)
	require.Contains(t, output.String(), "not captured: rings ring0: away")
}

// Test_VerdictOf_ClassifiesARound verifies that a packet of a round of
// its own takes one character: forwarded when the round put anything out,
// dropped when it put nothing out but dropped something, and retained
// when it left neither list.
func Test_VerdictOf_ClassifiesARound(t *testing.T) {
	cases := []struct {
		name      string
		forwarded int
		dropped   int
		want      byte
	}{
		{name: "forwarded", forwarded: 1, want: 'P'},
		{name: "put out twice", forwarded: 2, want: 'P'},
		{name: "dropped", dropped: 1, want: 'D'},
		{name: "retained", want: 'K'},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, verdictOf(tc.forwarded, tc.dropped))
		})
	}
}

// splitList reads a comma separated flag.
func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

// logger logs to the standard error at the debug level.
func logger() *zap.Logger {
	configuration := zap.NewDevelopmentEncoderConfig()
	configuration.EncodeLevel = zapcore.CapitalLevelEncoder
	return zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(configuration),
		zapcore.Lock(os.Stderr),
		zap.NewAtomicLevelAt(zap.DebugLevel),
	))
}

func byteSize(bytes uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	value := float64(bytes)
	unit := 0
	for unit < len(units)-1 && value >= 1024 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d %s", bytes, units[0])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

// capture is what a capture file holds for the replay.
type capture struct {
	// Frames are the packets of the capture, placed on the port they
	// enter.
	Frames []frame
	// Skipped says why a packet of the capture is left out.
	Skipped []error
	// Choice describes the port the packets enter on.
	Choice string
}

// readReplayCapture reads the capture the options name and places its
// packets on the port they enter.
func readReplayCapture(
	tb testing.TB,
	replayed *instance,
	snapshot *yanetsnap.Snapshot,
	options replayOptions,
) capture {
	tb.Helper()

	frames, skipped, err := readCapture(options.Pcap, options.Limit)
	if err != nil {
		tb.Fatal(err)
	}
	registry, err := devices(replayed.dataplane)
	if err != nil {
		tb.Fatal(err)
	}
	frames, choice, err := assignIngress(snapshot, registry, frames, options.Ingress)
	if err != nil {
		tb.Fatal(err)
	}
	return capture{Frames: frames, Skipped: skipped, Choice: choice}
}

// replayPcap sends a capture through the replayed dataplane in capture
// order and writes what it did next to the capture.
func replayPcap(tb testing.TB, options replayOptions, snapshot *yanetsnap.Snapshot, replayed *instance, output io.Writer) {
	tb.Helper()

	captured := readReplayCapture(tb, replayed, snapshot, options)
	for _, problem := range captured.Skipped {
		fmt.Fprintln(output, "skipped: "+problem.Error())
	}
	if len(captured.Frames) == 0 {
		tb.Fatal("the capture holds no packet")
	}
	registry, err := devices(replayed.dataplane)
	if err != nil {
		tb.Fatal(err)
	}
	describeIngress(registry, output)
	fmt.Fprintf(output, "ingress: %s; %d packets enter\n", captured.Choice, len(captured.Frames))
	prefix := filepath.Join(options.Out, filepath.Base(options.Pcap))

	burst := options.Burst
	if options.PerPacket {
		burst = 1
	}
	outcome, err := replayCapture(replayed.dataplane, captured.Frames, burst, true)
	if err != nil {
		tb.Fatal(err)
	}
	fmt.Fprintf(output, "sequential replay: %d packets in %d rounds of at most %d\n",
		outcome.Packets, outcome.Bursts, burst,
	)
	if outcome.Verdicts == nil {
		// A round of several packets cannot say which of them a frame it
		// put out or dropped came from: its frames are counted, not its
		// packets sorted.
		fmt.Fprintf(output, "  %d frames put out, %d frames dropped, %d packets refused by the parser; %s in %s\n",
			outcome.Output, outcome.Drop, outcome.Refused,
			byteSize(uint64(outcome.Bytes)), outcome.Wall.Round(time.Millisecond),
		)
	} else {
		fmt.Fprintf(output, "  forwarded %d, dropped %d, retained %d, refused %d; %s in %s\n",
			outcome.class(verdictForwarded), outcome.class(verdictDropped),
			outcome.class(verdictRetained), outcome.Refused,
			byteSize(uint64(outcome.Bytes)), outcome.Wall.Round(time.Millisecond),
		)
	}
	if err := os.MkdirAll(filepath.Dir(prefix), 0o755); err != nil {
		tb.Fatalf("create the output directory: %v", err)
	}
	if outcome.Verdicts != nil {
		if err := os.WriteFile(prefix+".verdicts", outcome.Verdicts, 0o644); err != nil {
			tb.Fatalf("write the verdicts: %v", err)
		}
		fmt.Fprintf(output, "  verdicts are in %s.verdicts\n", prefix)
	}
	written, err := writeCounters(prefix, replayed.dataplane.Instance(), snapshot.Instance)
	if err != nil {
		tb.Fatal(err)
	}
	fmt.Fprintf(output, "  counters are in %s\n", written)
}

// The verdicts the per-packet replay writes, one character per packet in
// capture order.
const (
	verdictForwarded = 'P'
	verdictDropped   = 'D'
	verdictRetained  = 'K'
	verdictRefused   = '?'
)

// replayOutcome is what a sequential replay of a capture counted.
type replayOutcome struct {
	Packets int
	Bursts  int
	// Output and Drop count the frames the rounds put out and dropped.
	Output int
	Drop   int
	// Refused counts the frames the packet parser rejected.
	Refused int
	Bytes   int
	Wall    time.Duration
	// Verdicts holds one character per packet, nil unless one packet ran
	// per round. A round of one packet classifies that packet; a round of
	// several does not sort its packets, since a module may put one packet
	// out twice, or hand one packet to a device and to a port.
	Verdicts []byte
}

// class counts the packets the verdicts classifies as the character.
func (m replayOutcome) class(verdict byte) int {
	return bytes.Count(m.Verdicts, []byte{verdict})
}

// verdictOf is the character a packet takes from a round of its own.
func verdictOf(output, dropped int) byte {
	switch {
	case output > 0:
		return verdictForwarded
	case dropped > 0:
		return verdictDropped
	default:
		return verdictRetained
	}
}

// burstSpan bounds the capture time one burst covers.
//
// The clock of the dataplane takes the timestamp of the first packet of a
// burst and stands still for the rest of the round. A burst that spanned
// seconds would run a reply seconds after its request at one moment and
// keep a state alive that the capture saw time out. A millisecond is below
// any timeout of a stateful module and above the time the poll of a worker
// takes, so a capture of a busy link still fills its bursts.
const burstSpan = time.Millisecond

// replayCapture sends the frames through the dataplane, capture order and
// burst by burst.
//
// A burst is a run of frames entering the same device within a span of the
// capture, as a worker deposits the batch it polled. With the clock on,
// the time of the dataplane follows the capture timestamps, so a stateful
// module times its state out as it did while the traffic was live. A frame
// the parser refuses is counted and left out: a receive drops such a frame
// before the pipeline.
func replayCapture(
	dataplane *nativetest.Dataplane,
	frames []frame,
	burst int,
	withClock bool,
) (replayOutcome, error) {
	started := time.Now()
	m := replayOutcome{}
	if burst == 1 {
		m.Verdicts = make([]byte, 0, len(frames))
	}
	for start := 0; start < len(frames); {
		end := start + 1
		for end < len(frames) && end-start < burst && frames[end].DeviceID == frames[start].DeviceID &&
			frames[end].Captured.Sub(frames[start].Captured) <= burstSpan {
			end++
		}
		if err := m.replayBurst(dataplane, frames[start:end], withClock); err != nil {
			return m, err
		}
		start = end
	}
	m.Wall = time.Since(started)
	return m, nil
}

// replayBurst runs one burst, or its frames one by one when the burst as
// a whole fails to build.
//
// Only a frame the parser refuses is counted as refused: a failure of the
// helper ends the replay, as every later round would fail the same way.
func (m *replayOutcome) replayBurst(dataplane *nativetest.Dataplane, run []frame, withClock bool) error {
	output, dropped, err := runBurst(dataplane, run, withClock)
	switch {
	case err == nil:
		m.Bursts++
		m.Output += output
		m.Drop += dropped
		for _, item := range run {
			m.Packets++
			m.Bytes += len(item.Data)
		}
		if len(run) == 1 && m.Verdicts != nil {
			m.Verdicts = append(m.Verdicts, verdictOf(output, dropped))
		}
	case len(run) == 1:
		if !errors.Is(err, nativetest.ErrRefused) {
			return err
		}
		m.Refused++
		if m.Verdicts != nil {
			m.Verdicts = append(m.Verdicts, verdictRefused)
		}
	default:
		// The parser refused a frame of the burst, which fails the build of
		// the whole list; the frames run alone to find it and keep the rest.
		for _, item := range run {
			if err := m.replayBurst(dataplane, []frame{item}, withClock); err != nil {
				return err
			}
		}
	}
	return nil
}

// runBurst runs one round over a run of frames entering the same device
// and returns the frames the round put out and the frames it dropped.
func runBurst(dataplane *nativetest.Dataplane, run []frame, withClock bool) (int, int, error) {
	if withClock {
		if err := dataplane.SetTime(run[0].Captured); err != nil {
			return 0, 0, err
		}
	}
	data := make([][]byte, len(run))
	for idx := range run {
		data[idx] = run[idx].Data
	}
	result, err := dataplane.Round(0, run[0].DeviceID, data...)
	if err != nil {
		return 0, 0, err
	}
	return len(result.Output), len(result.Drop), nil
}

// assignIngress decides the port every frame enters and reports the
// choice.
//
// A device name enters every frame on that port. "auto" takes the port
// the first worker of the capture polls, then the only port of the
// instance and then the first device with an input pipeline. Only a port
// receives: the harness takes a batch as a worker does, and a config
// reaches any other device through a forward rule.
func assignIngress(
	snapshot *yanetsnap.Snapshot,
	registry []zone.Device,
	frames []frame,
	name string,
) ([]frame, string, error) {
	if name == "auto" {
		name = automaticIngress(snapshot, registry)
	}
	if name == "" {
		return nil, "", errors.New("the captured configuration names no port to receive on; pass -ingress PORT")
	}
	for _, info := range registry {
		if info.Name != name {
			continue
		}
		if info.Logical || info.Type != "plain" {
			return nil, "", fmt.Errorf(
				"device %s has no backing port: a config reaches it through a forward rule from a port",
				name,
			)
		}
		for idx := range frames {
			frames[idx].DeviceID = uint16(info.Index)
		}
		return frames, fmt.Sprintf("port %s (registry index %d)", name, info.Index), nil
	}
	return nil, "", fmt.Errorf("device %q is not in the replayed configuration", name)
}

// automaticIngress is the port "auto" resolves to.
//
// A worker polls the ports of the topology, and the packets of a port
// enter the plain device of its name: that device is where the capture
// was taken. The worker counters name that device by its registry index
// in the capture, which the replay need not repeat, so the index is read
// through the name of the device it named. Without worker counters a
// capture is taken on the only port of an instance, as a box of one port
// has nowhere else to listen.
func automaticIngress(snapshot *yanetsnap.Snapshot, registry []zone.Device) string {
	captured := map[uint32]string{}
	for info := range snapshot.Instance.AllDevices() {
		if string(info.Type()) == "plain" && !info.Logical() {
			captured[info.Index()] = string(info.Name())
		}
	}
	replayed := map[string]bool{}
	for _, info := range registry {
		replayed[info.Type+"/"+info.Name] = true
	}
	if snapshot.Workers != nil {
		for worker := range snapshot.Workers.AllWorkers() {
			for assignment := range worker.AllAssignments() {
				if name := captured[assignment.DeviceId()]; replayed["plain/"+name] {
					return name
				}
			}
		}
	}
	var ports []string
	for info := range snapshot.Instance.AllDevices() {
		if string(info.Type()) == "plain" && !info.Logical() {
			ports = append(ports, string(info.Name()))
		}
	}
	if len(ports) == 1 {
		return ports[0]
	}
	for info := range snapshot.Instance.AllDevices() {
		if string(info.Type()) == "plain" && !info.Logical() && info.InputPipelinesLength() > 0 {
			return string(info.Name())
		}
	}
	return ""
}

// counterValues is one counter summed over the positions and the workers
// of a module.
type counterValues struct {
	Packets uint64
	Bytes   uint64
}

// moduleCounters sums the counters of every position a module type sits
// at, by module name and then counter name: the ones the module declares
// and the ones its rules expanded.
//
// A module has its counters per position: a device, a pipeline, a
// function and a chain. The same ruleset bound to seven devices keeps
// seven sets, so a rule's hits are the sum.
func moduleCounters(
	instance *zone.Instance,
	moduleType string,
) (declared, expanded map[string]map[string]counterValues, err error) {
	declared, expanded = map[string]map[string]counterValues{}, map[string]map[string]counterValues{}
	sum := func(modules map[string]map[string]counterValues, moduleName string, counters []zone.Counter) {
		module := modules[moduleName]
		if module == nil {
			module = map[string]counterValues{}
			modules[moduleName] = module
		}
		for _, counter := range counters {
			values := module[counter.Name]
			for _, worker := range counter.Values {
				if len(worker) > 0 {
					values.Packets += worker[0]
				}
				if len(worker) > 1 {
					values.Bytes += worker[1]
				}
			}
			module[counter.Name] = values
		}
	}
	pinned, err := instance.Pin()
	if err != nil {
		return nil, nil, fmt.Errorf("pin the published generation: %w", err)
	}
	defer pinned.Release()
	for position := range pinned.ModulePositions(moduleType) {
		module, err := pinned.ModuleCounters(position, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("read the counters of %s: %w", position.ModuleName, err)
		}
		sum(declared, position.ModuleName, module)
		// The counters a config's rules expanded are the runtime kind of
		// its position's storage.
		runtime, err := pinned.CountersByTags([]zone.CounterTag{
			{Key: "device", Value: position.Device},
			{Key: "pipeline", Value: position.Pipeline},
			{Key: "function", Value: position.Function},
			{Key: "chain", Value: position.Chain},
			{Key: "module_type", Value: position.ModuleType},
			{Key: "module_name", Value: position.ModuleName},
			{Key: "kind", Value: "runtime"},
		}, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("read the rule counters of %s: %w", position.ModuleName, err)
		}
		for _, group := range runtime {
			sum(expanded, position.ModuleName, group.Counters)
		}
	}
	return declared, expanded, nil
}

func moduleTypesOf(instance *ynfb.InstanceInfo) []string {
	types := make([]string, 0, instance.DpModulesLength())
	for module := range instance.AllDpModules() {
		types = append(types, string(module.Name()))
	}
	sort.Strings(types)
	return types
}

// formatRuleHits renders the counters the access control rules expanded,
// one counter per line sorted by name, as `<counter> <packets>`: the form
// the rule hits of a replay are diffed in.
//
// A ruleset bound at several positions counts its hits at each, so a
// counter is the sum over the positions of its config.
func formatRuleHits(modules map[string]map[string]counterValues) string {
	type hit struct {
		Config, Counter string
		Values          counterValues
	}
	hits := make([]hit, 0)
	for config, counters := range modules {
		for counter, values := range counters {
			hits = append(hits, hit{Config: config, Counter: counter, Values: values})
		}
	}
	sort.Slice(hits, func(left, right int) bool {
		if hits[left].Counter != hits[right].Counter {
			return hits[left].Counter < hits[right].Counter
		}
		return hits[left].Config < hits[right].Config
	})
	var builder strings.Builder
	for _, item := range hits {
		fmt.Fprintf(&builder, "%s %d\n", item.Counter, item.Values.Packets)
	}
	return builder.String()
}

// formatCounters renders the counters of every module of a type, sorted.
func formatCounters(modules map[string]map[string]counterValues, withModule bool) string {
	var builder strings.Builder
	moduleNames := sortedKeys(modules)
	for _, moduleName := range moduleNames {
		for _, counterName := range sortedKeys(modules[moduleName]) {
			values := modules[moduleName][counterName]
			if withModule {
				fmt.Fprintf(&builder, "%s\t%s\t%d\t%d\n", moduleName, counterName, values.Packets, values.Bytes)
			} else {
				fmt.Fprintf(&builder, "%s\t%d\t%d\n", counterName, values.Packets, values.Bytes)
			}
		}
	}
	return builder.String()
}

// writeCounters writes the counters of every module and the rule hits of
// the access control after a sequential replay, and names the files.
//
// The rule hits are their own file in the form they are diffed in; the
// table of every counter holds the bytes and the names of the configs.
func writeCounters(prefix string, instance *zone.Instance, captured *ynfb.InstanceInfo) (string, error) {
	var counters, rules strings.Builder
	for _, moduleType := range moduleTypesOf(captured) {
		module, runtime, err := moduleCounters(instance, moduleType)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&counters, "# module type %s: module, counter, packets, bytes\n", moduleType)
		counters.WriteString(formatCounters(module, true))
		if moduleType == "acl" {
			rules.WriteString(formatRuleHits(runtime))
		}
	}
	if err := os.WriteFile(prefix+".counters", []byte(counters.String()), 0o644); err != nil {
		return "", fmt.Errorf("write the counters: %w", err)
	}
	written := prefix + ".counters"
	if rules.Len() > 0 {
		if err := os.WriteFile(prefix+".rulehits", []byte(rules.String()), 0o644); err != nil {
			return "", fmt.Errorf("write the rule hits: %w", err)
		}
		written += " and " + prefix + ".rulehits"
	}
	return written, nil
}

// rewritingModules are the module types that change the bytes of a packet
// in place, so a benchmark over them restores the payload between rounds.
var rewritingModules = []string{"route", "route-mpls", "nat64", "nat64s", "decap", "dscp", "vlan", "vxlan"}

// needsPayloadReset reports whether anything of the instance rewrites a
// packet: a module a function runs.
func needsPayloadReset(instance *ynfb.InstanceInfo) bool {
	for function := range instance.AllFunctions() {
		for chain := range function.AllChains() {
			for module := range chain.AllModules() {
				if slices.Contains(rewritingModules, string(module.Type())) {
					return true
				}
			}
		}
	}
	return false
}

func sortedKeys[Value any](objects map[string]Value) []string {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
