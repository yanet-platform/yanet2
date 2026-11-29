package trafgen

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
)

// recordingBackend captures the payload of the most recent update call and,
// like the dataplane, reports a delete of a device it does not run as not
// found.
type recordingBackend struct {
	packets [][]byte
	ratePps uint64
	input   []commonpb.Pipeline
	output  []commonpb.Pipeline
	calls   int
	err     error

	running      map[string]bool
	deletedNames []string
	deleteErr    error
}

func (m *recordingBackend) Delete(name string) error {
	if !m.running[name] {
		return ffi.ErrNotFound
	}
	m.deletedNames = append(m.deletedNames, name)
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.running, name)
	return nil
}

func (m *recordingBackend) Update(name string, payload *DeviceState) (crud.Handle, error) {
	m.calls++
	m.packets = payload.Packets
	m.ratePps = payload.RatePps
	m.input = payload.Input
	m.output = payload.Output
	if m.err != nil {
		return nil, m.err
	}

	if m.running == nil {
		m.running = map[string]bool{}
	}
	m.running[name] = true
	return nil, nil
}

// buildPcap encodes the given ethernet frames into an in-memory pcap file.
func buildPcap(t *testing.T, frames [][]byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	writer := pcapgo.NewWriter(&buf)
	require.NoError(t, writer.WriteFileHeader(65535, layers.LinkTypeEthernet))

	for _, frame := range frames {
		ci := gopacket.CaptureInfo{
			Timestamp:     time.Unix(0, 0),
			CaptureLength: len(frame),
			Length:        len(frame),
		}
		require.NoError(t, writer.WritePacket(ci, frame))
	}

	return buf.Bytes()
}

func newTestService() (*TrafgenService, *recordingBackend) {
	backend := &recordingBackend{}
	return NewTrafgenService(backend), backend
}

func Test_TrafgenService_UploadSetRateShow(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	frames := [][]byte{
		bytes.Repeat([]byte{0xaa}, 20),
		bytes.Repeat([]byte{0xbb}, 30),
	}

	_, err := svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, frames),
	})
	require.NoError(t, err)
	require.Len(t, backend.packets, 2)
	require.Len(t, backend.packets[0], 20)
	require.Len(t, backend.packets[1], 30)

	_, err = svc.SetRate(ctx, &trafgenpb.SetRateRequest{
		Name:    "trafgen0",
		RatePps: 1_000_000,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), backend.ratePps)

	show, err := svc.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), show.RatePps)
	require.Equal(t, uint32(2), show.FrameCount)
	require.Equal(t, uint64(50), show.TotalBytes)
}

func Test_TrafgenService_SetRateKeepsPcap(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	_, err := svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)}),
	})
	require.NoError(t, err)

	// Changing the rate must republish the same frames without a re-upload.
	_, err = svc.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "trafgen0", RatePps: 500})
	require.NoError(t, err)
	require.Len(t, backend.packets, 1)
	require.Len(t, backend.packets[0], 64)
	require.Equal(t, uint64(500), backend.ratePps)

	show, err := svc.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.Equal(t, uint32(1), show.FrameCount)
	require.Equal(t, uint64(500), show.RatePps)
}

func Test_TrafgenService_UpdateDeviceKeepsFramesAndRate(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	_, err := svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)}),
	})
	require.NoError(t, err)

	_, err = svc.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "trafgen0", RatePps: 700})
	require.NoError(t, err)

	// Binding pipelines must republish the same frames and rate.
	_, err = svc.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{
		Name: "trafgen0",
		Device: &commonpb.Device{
			Input:  []*commonpb.DevicePipeline{{Name: "p0", Weight: 1}},
			Output: []*commonpb.DevicePipeline{{Name: "p1", Weight: 2}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []commonpb.Pipeline{{Name: "p0", Weight: 1}}, backend.input)
	require.Equal(t, []commonpb.Pipeline{{Name: "p1", Weight: 2}}, backend.output)
	require.Len(t, backend.packets, 1)
	require.Len(t, backend.packets[0], 64)
	require.Equal(t, uint64(700), backend.ratePps)

	// A later rate change must preserve the bound pipelines.
	_, err = svc.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "trafgen0", RatePps: 900})
	require.NoError(t, err)
	require.Equal(t, []commonpb.Pipeline{{Name: "p0", Weight: 1}}, backend.input)
	require.Equal(t, []commonpb.Pipeline{{Name: "p1", Weight: 2}}, backend.output)
}

func Test_TrafgenService_SetRateBeforeUpload(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	_, err := svc.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "trafgen0", RatePps: 42})
	require.NoError(t, err)

	show, err := svc.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.Equal(t, uint64(42), show.RatePps)
	require.Equal(t, uint32(0), show.FrameCount)

	packets, err := svc.ShowPackets(ctx, &trafgenpb.ShowPacketsRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.Empty(t, packets.Packets)
}

func Test_TrafgenService_ShowPackets(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	frames := [][]byte{
		bytes.Repeat([]byte{0xaa}, 20),
		bytes.Repeat([]byte{0xbb}, 30),
	}
	_, err := svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, frames),
	})
	require.NoError(t, err)

	resp, err := svc.ShowPackets(ctx, &trafgenpb.ShowPacketsRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.False(t, resp.Truncated)
	require.Equal(t, frames, resp.Packets)
}

func Test_TrafgenService_UploadReplaces(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	_, err := svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)}),
	})
	require.NoError(t, err)

	_, err = svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, [][]byte{bytes.Repeat([]byte{0x02}, 100), bytes.Repeat([]byte{0x03}, 100)}),
	})
	require.NoError(t, err)

	require.Equal(t, 2, backend.calls)

	show, err := svc.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "trafgen0"})
	require.NoError(t, err)
	require.Equal(t, uint32(2), show.FrameCount)
	require.Equal(t, uint64(200), show.TotalBytes)
}

func Test_TrafgenService_ListConfigs(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	list, err := svc.ListConfigs(ctx, &trafgenpb.ListConfigsRequest{})
	require.NoError(t, err)
	assert.Empty(t, list.Configs)

	_, err = svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)}),
	})
	require.NoError(t, err)

	list, err = svc.ListConfigs(ctx, &trafgenpb.ListConfigsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"trafgen0"}, list.Configs)
}

func Test_TrafgenService_InvalidPcap(t *testing.T) {
	svc, _ := newTestService()

	resp, err := svc.UploadPcap(t.Context(), &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: []byte("not a pcap file"),
	})
	require.Nil(t, resp)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func Test_TrafgenService_OversizedFrame(t *testing.T) {
	svc, _ := newTestService()

	var buf bytes.Buffer
	writer := pcapgo.NewWriter(&buf)
	require.NoError(t, writer.WriteFileHeader(maxFrameLen+1, layers.LinkTypeEthernet))

	frame := bytes.Repeat([]byte{0x01}, maxFrameLen+1)
	require.NoError(t, writer.WritePacket(gopacket.CaptureInfo{
		Timestamp:     time.Unix(0, 0),
		CaptureLength: len(frame),
		Length:        len(frame),
	}, frame))

	resp, err := svc.UploadPcap(t.Context(), &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buf.Bytes(),
	})
	require.Nil(t, resp)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func Test_TrafgenService_EmptyPcap(t *testing.T) {
	svc, _ := newTestService()

	resp, err := svc.UploadPcap(t.Context(), &trafgenpb.UploadPcapRequest{
		Name: "trafgen0",
		Pcap: buildPcap(t, nil),
	})
	require.Nil(t, resp)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_TrafgenService_RefusedWrite verifies that every RPC writing the device
// maps a refused write by its error kind to the status code.
func Test_TrafgenService_RefusedWrite(t *testing.T) {
	pcap := buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)})
	operations := []struct {
		name string
		call func(t *testing.T, service *TrafgenService) error
	}{
		{
			name: "UpdateDevice",
			call: func(t *testing.T, service *TrafgenService) error {
				_, err := service.UpdateDevice(t.Context(), &trafgenpb.UpdateDeviceRequest{Name: "trafgen0"})
				return err
			},
		},
		{
			name: "UploadPcap",
			call: func(t *testing.T, service *TrafgenService) error {
				_, err := service.UploadPcap(t.Context(), &trafgenpb.UploadPcapRequest{Name: "trafgen0", Pcap: pcap})
				return err
			},
		},
		{
			name: "SetRate",
			call: func(t *testing.T, service *TrafgenService) error {
				_, err := service.SetRate(t.Context(), &trafgenpb.SetRateRequest{Name: "trafgen0", RatePps: 42})
				return err
			},
		},
	}
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{
			name: "unresolved pipeline",
			err:  fmt.Errorf("pipeline 'p0' not found in device entry: %w", ffi.ErrFailedPrecondition),
			code: codes.FailedPrecondition,
		},
		{
			name: "backend failure",
			err:  errors.New("dp_config_wait_for_gen timed out"),
			code: codes.Internal,
		},
	}

	for _, operation := range operations {
		for _, tc := range cases {
			t.Run(operation.name+"/"+tc.name, func(t *testing.T) {
				service := NewTrafgenService(&recordingBackend{err: tc.err})

				err := operation.call(t, service)
				require.Equal(t, tc.code, status.Code(err))
			})
		}
	}
}

// Test_TrafgenService_DeleteDevice_RemovesConfig verifies that deleting a
// device removes its name from the listed configs and reaches the
// dataplane through the backend.
func Test_TrafgenService_DeleteDevice_RemovesConfig(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	_, err := svc.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{Name: "trafgen0"})
	require.NoError(t, err)

	list, err := svc.ListConfigs(ctx, &trafgenpb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"trafgen0"}, list.Configs)

	require.NoError(t, svc.DeleteDevice("trafgen0"))

	require.Equal(t, []string{"trafgen0"}, backend.deletedNames)
	list, err = svc.ListConfigs(ctx, &trafgenpb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Empty(t, list.Configs)
	_, err = svc.ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: "trafgen0"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_TrafgenService_DeleteDevice_MissingConfig verifies that deleting a
// name neither this service nor the dataplane holds reports not found.
func Test_TrafgenService_DeleteDevice_MissingConfig(t *testing.T) {
	svc, _ := newTestService()

	err := svc.DeleteDevice("absent")

	require.ErrorIs(t, err, configstore.ErrNotFound)
}

// Test_TrafgenService_DeleteDevice_RefusedDeleteKeepsConfig verifies that
// a delete the dataplane refuses leaves the config listed.
func Test_TrafgenService_DeleteDevice_RefusedDeleteKeepsConfig(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	_, err := svc.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{Name: "trafgen0"})
	require.NoError(t, err)

	backend.deleteErr = ffi.ErrFailedPrecondition
	err = svc.DeleteDevice("trafgen0")
	require.ErrorIs(t, err, ffi.ErrFailedPrecondition)

	list, err := svc.ListConfigs(ctx, &trafgenpb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"trafgen0"}, list.Configs)
}

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram to the port,
// which the dataplane parses.
func udpFrame(t *testing.T, port layers.UDPPort) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.IPv4(192, 0, 2, 1),
		DstIP:    net.IPv4(198, 51, 100, 1),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: port}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		udp,
		gopacket.Payload(bytes.Repeat([]byte{0xab}, 64)),
	).Data()
}

// Test_TrafgenService_DataplaneEmitsUploadedFrames verifies that a
// generator the service publishes to the dataplane, with uploaded frames,
// a rate and an input pipeline set by separate calls, replays the frames
// in order into that pipeline at the rate.
//
// The first round anchors the pacing and emits nothing; two milliseconds
// later the bucket of a 1000 pps generator on one worker pays for two
// frames, which the empty input pipeline counts and drops.
func Test_TrafgenService_DataplaneEmitsUploadedFrames(t *testing.T) {
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(32 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		DevicesToLoad: []string{"trafgen"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	agent, err := harness.SharedMemory().AgentAttach("trafgen", 0, 4*datasize.MB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })
	err = cpconfig.UpdatePipelines(
		harness.NativeInstance(t),
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(harness.NativeDelivery(t)),
	)
	require.NoError(t, err)
	svc := NewTrafgenService(NewBackend(agent))
	ctx := t.Context()
	frames := [][]byte{udpFrame(t, 9), udpFrame(t, 7)}

	_, err = svc.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{Name: "gen0", Pcap: buildPcap(t, frames)})
	require.NoError(t, err)
	_, err = svc.SetRate(ctx, &trafgenpb.SetRateRequest{Name: "gen0", RatePps: 1000})
	require.NoError(t, err)
	_, err = svc.UpdateDevice(ctx, &trafgenpb.UpdateDeviceRequest{
		Name: "gen0",
		Device: &commonpb.Device{
			Input:  []*commonpb.DevicePipeline{{Name: "in", Weight: 1}},
			Output: []*commonpb.DevicePipeline{{Name: "out", Weight: 1}},
		},
	})
	require.NoError(t, err)

	start := time.Unix(1_700_000_000, 0)
	harness.SetCurrentTime(start)
	anchored, err := harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	harness.SetCurrentTime(start.Add(2 * time.Millisecond))
	replayed, err := harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)

	require.Empty(t, anchored.Output)
	require.Empty(t, anchored.Drop)
	require.Empty(t, replayed.Output)
	require.Equal(t, frames, replayed.Drop)
	pinned, err := harness.NativeInstance(t).Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters([]zone.CounterTag{
		{Key: "device", Value: "gen0"},
		{Key: "pipeline", Value: "in"},
		{Key: "kind", Value: "pipeline"},
	})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	input := groups[0].Counters[slices.IndexFunc(groups[0].Counters, func(counter zone.Counter) bool {
		return counter.Name == "input"
	})]
	require.Equal(t, uint64(len(frames)), input.Values[0][0], "the frames enter the input pipeline")
}
