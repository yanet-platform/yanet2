package trafgen

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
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

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// recordingBackend captures the payload of the most recent update call and,
// like the dataplane, reports a delete of a device it does not run as not
// found.
type recordingBackend struct {
	frames  trafgenshm.Frames
	ratePps uint64
	input   []cpconfig.DevicePipelineConfig
	output  []cpconfig.DevicePipelineConfig
	calls   int
	err     error

	running      map[string]bool
	deletedNames []string
	deleteErr    error
}

func (m *recordingBackend) Delete(name string) error {
	if !m.running[name] {
		return cpconfig.ErrNotFound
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
	m.frames = payload.Frames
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

	request := fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", buildPcap(t, frames)))
	_, err := svc.UploadPcap(ctx, request)
	clear(request.PcapBytes())
	require.NoError(t, err)
	require.Equal(t, []uint32{20, 30}, backend.frames.Lengths)
	require.Equal(t, bytes.Join(frames, nil), backend.frames.Data)

	_, err = svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 1_000_000)))
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), backend.ratePps)

	config, err := svc.ShowConfig(ctx, fbtest.Receive(trafgenfb.NewShowConfigRequest("trafgen0")))
	require.NoError(t, err)
	show := fbtest.Receive(config)
	require.Equal(t, uint64(1_000_000), show.RatePps())
	require.Equal(t, uint32(2), show.FrameCount())
	require.Equal(t, uint64(50), show.TotalBytes())
}

func Test_TrafgenService_SetRateKeepsPcap(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	pcap := buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)})
	_, err := svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
	require.NoError(t, err)

	// Changing the rate must republish the same frames without a re-upload.
	_, err = svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 500)))
	require.NoError(t, err)
	require.Equal(t, []uint32{64}, backend.frames.Lengths)
	require.Len(t, backend.frames.Data, 64)
	require.Equal(t, uint64(500), backend.ratePps)

	config, err := svc.ShowConfig(ctx, fbtest.Receive(trafgenfb.NewShowConfigRequest("trafgen0")))
	require.NoError(t, err)
	show := fbtest.Receive(config)
	require.Equal(t, uint32(1), show.FrameCount())
	require.Equal(t, uint64(500), show.RatePps())
}

func Test_TrafgenService_UpdateDeviceKeepsFramesAndRate(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	pcap := buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)})
	_, err := svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
	require.NoError(t, err)

	_, err = svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 700)))
	require.NoError(t, err)

	// Binding pipelines must republish the same frames and rate.
	_, err = svc.UpdateDevice(ctx, fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("trafgen0", &commonfb.DeviceT{
		Input:  []*commonfb.DevicePipelineT{{Name: "p0", Weight: 1}},
		Output: []*commonfb.DevicePipelineT{{Name: "p1", Weight: 2}},
	})))
	require.NoError(t, err)
	require.Equal(t, []cpconfig.DevicePipelineConfig{{Name: "p0", Weight: 1}}, backend.input)
	require.Equal(t, []cpconfig.DevicePipelineConfig{{Name: "p1", Weight: 2}}, backend.output)
	require.Equal(t, []uint32{64}, backend.frames.Lengths)
	require.Len(t, backend.frames.Data, 64)
	require.Equal(t, uint64(700), backend.ratePps)

	// A later rate change must preserve the bound pipelines.
	_, err = svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 900)))
	require.NoError(t, err)
	require.Equal(t, []cpconfig.DevicePipelineConfig{{Name: "p0", Weight: 1}}, backend.input)
	require.Equal(t, []cpconfig.DevicePipelineConfig{{Name: "p1", Weight: 2}}, backend.output)
}

func Test_TrafgenService_SetRateBeforeUpload(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	_, err := svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 42)))
	require.NoError(t, err)

	config, err := svc.ShowConfig(ctx, fbtest.Receive(trafgenfb.NewShowConfigRequest("trafgen0")))
	require.NoError(t, err)
	show := fbtest.Receive(config)
	require.Equal(t, uint64(42), show.RatePps())
	require.Equal(t, uint32(0), show.FrameCount())

	packets, err := svc.ShowPackets(ctx, fbtest.Receive(trafgenfb.NewShowPacketsRequest("trafgen0")))
	require.NoError(t, err)
	require.Empty(t, fbtest.Receive(packets).PacketsLength())
}

func Test_TrafgenService_ShowPackets(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	frames := [][]byte{
		bytes.Repeat([]byte{0xaa}, 20),
		bytes.Repeat([]byte{0xbb}, maxFrameLen),
	}
	_, err := svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", buildPcap(t, frames))))
	require.NoError(t, err)

	resp, err := svc.ShowPackets(ctx, fbtest.Receive(trafgenfb.NewShowPacketsRequest("trafgen0")))
	require.NoError(t, err)
	packets := fbtest.Receive(resp)
	require.False(t, packets.Truncated())
	require.Equal(t, len(frames), packets.PacketsLength())
	var packet trafgenfb.Packet
	for idx, frame := range frames {
		require.True(t, packets.Packets(&packet, idx))
		require.Equal(t, frame, packet.DataBytes())
	}
}

func Test_TrafgenService_UploadReplaces(t *testing.T) {
	svc, backend := newTestService()
	ctx := t.Context()

	pcap := buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)})
	_, err := svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
	require.NoError(t, err)

	pcap = buildPcap(t, [][]byte{bytes.Repeat([]byte{0x02}, 100), bytes.Repeat([]byte{0x03}, 100)})
	_, err = svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
	require.NoError(t, err)

	require.Equal(t, 2, backend.calls)

	config, err := svc.ShowConfig(ctx, fbtest.Receive(trafgenfb.NewShowConfigRequest("trafgen0")))
	require.NoError(t, err)
	show := fbtest.Receive(config)
	require.Equal(t, uint32(2), show.FrameCount())
	require.Equal(t, uint64(200), show.TotalBytes())
}

func Test_TrafgenService_ListConfigs(t *testing.T) {
	svc, _ := newTestService()
	ctx := t.Context()

	list, err := svc.ListConfigs(ctx, fbtest.Receive(trafgenfb.NewListConfigsRequest()))
	require.NoError(t, err)
	assert.Empty(t, fbtest.Receive(list).UnPack().Configs)

	pcap := buildPcap(t, [][]byte{bytes.Repeat([]byte{0x01}, 64)})
	_, err = svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
	require.NoError(t, err)

	list, err = svc.ListConfigs(ctx, fbtest.Receive(trafgenfb.NewListConfigsRequest()))
	require.NoError(t, err)
	assert.Equal(t, []string{"trafgen0"}, fbtest.Receive(list).UnPack().Configs)
}

func Test_TrafgenService_InvalidPcap(t *testing.T) {
	svc, _ := newTestService()

	resp, err := svc.UploadPcap(t.Context(), fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", []byte("not a pcap file"))))
	require.Nil(t, resp)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_TrafgenService_TruncatedPcap verifies that a record header without
// its frame does not turn an incomplete upload into a shorter capture.
func Test_TrafgenService_TruncatedPcap(t *testing.T) {
	svc, backend := newTestService()
	pcap := buildPcap(t, [][]byte{{1}, {2}})
	request := fbtest.Receive(trafgenfb.NewUploadPcapRequest("gen", pcap[:len(pcap)-1]))
	_, err := svc.UploadPcap(t.Context(), request)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Zero(t, backend.calls)
}

// Test_TrafgenService_CompressedPcap verifies that a frame can exceed the
// size of its compressed file while still fitting the native frame limit.
func Test_TrafgenService_CompressedPcap(t *testing.T) {
	svc, backend := newTestService()
	frame := bytes.Repeat([]byte{0x42}, maxFrameLen)
	var data bytes.Buffer
	writer := gzip.NewWriter(&data)
	_, err := writer.Write(buildPcap(t, [][]byte{frame}))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	request := fbtest.Receive(trafgenfb.NewUploadPcapRequest("gen", data.Bytes()))
	_, err = svc.UploadPcap(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, frame, backend.frames.Data)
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

	resp, err := svc.UploadPcap(t.Context(), fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", buf.Bytes())))
	require.Nil(t, resp)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func Test_TrafgenService_EmptyPcap(t *testing.T) {
	svc, _ := newTestService()

	resp, err := svc.UploadPcap(t.Context(), fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", buildPcap(t, nil))))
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
				_, err := service.UpdateDevice(t.Context(), fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("trafgen0", nil)))
				return err
			},
		},
		{
			name: "UploadPcap",
			call: func(t *testing.T, service *TrafgenService) error {
				_, err := service.UploadPcap(t.Context(), fbtest.Receive(trafgenfb.NewUploadPcapRequest("trafgen0", pcap)))
				return err
			},
		},
		{
			name: "SetRate",
			call: func(t *testing.T, service *TrafgenService) error {
				_, err := service.SetRate(t.Context(), fbtest.Receive(trafgenfb.NewSetRateRequest("trafgen0", 42)))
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
			err:  fmt.Errorf("pipeline 'p0' not found in device entry: %w", cpconfig.ErrMissingPipeline),
			code: codes.FailedPrecondition,
		},
		{
			name: "invalid device settings",
			err:  fmt.Errorf("frame length: %w", trafgenshm.ErrInvalidDevice),
			code: codes.InvalidArgument,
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

	_, err := svc.UpdateDevice(ctx, fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("trafgen0", nil)))
	require.NoError(t, err)

	list, err := svc.ListConfigs(ctx, fbtest.Receive(trafgenfb.NewListConfigsRequest()))
	require.NoError(t, err)
	require.Equal(t, []string{"trafgen0"}, fbtest.Receive(list).UnPack().Configs)

	require.NoError(t, svc.DeleteDevice("trafgen0"))

	require.Equal(t, []string{"trafgen0"}, backend.deletedNames)
	list, err = svc.ListConfigs(ctx, fbtest.Receive(trafgenfb.NewListConfigsRequest()))
	require.NoError(t, err)
	require.Empty(t, fbtest.Receive(list).UnPack().Configs)
	_, err = svc.ShowConfig(ctx, fbtest.Receive(trafgenfb.NewShowConfigRequest("trafgen0")))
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

	_, err := svc.UpdateDevice(ctx, fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("trafgen0", nil)))
	require.NoError(t, err)

	backend.deleteErr = cpconfig.ErrTopologyDevice
	err = svc.DeleteDevice("trafgen0")
	require.ErrorIs(t, err, cpconfig.ErrTopologyDevice)

	list, err := svc.ListConfigs(ctx, fbtest.Receive(trafgenfb.NewListConfigsRequest()))
	require.NoError(t, err)
	require.Equal(t, []string{"trafgen0"}, fbtest.Receive(list).UnPack().Configs)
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
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(32 * datasize.MB),
		DeviceTypes: []string{"trafgen"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "trafgen", uint64(4*datasize.MB))
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	)
	require.NoError(t, err)
	svc := NewTrafgenService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	ctx := t.Context()
	frames := [][]byte{udpFrame(t, 9), udpFrame(t, 7)}

	_, err = svc.UploadPcap(ctx, fbtest.Receive(trafgenfb.NewUploadPcapRequest("gen0", buildPcap(t, frames))))
	require.NoError(t, err)
	_, err = svc.SetRate(ctx, fbtest.Receive(trafgenfb.NewSetRateRequest("gen0", 1000)))
	require.NoError(t, err)
	_, err = svc.UpdateDevice(ctx, fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("gen0", &commonfb.DeviceT{
		Input:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 1}},
		Output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 1}},
	})))
	require.NoError(t, err)

	start := time.Unix(1_700_000_000, 0)
	require.NoError(t, dataplane.SetTime(start))
	anchored, err := dataplane.Round(0, 0)
	require.NoError(t, err)
	require.NoError(t, dataplane.SetTime(start.Add(2*time.Millisecond)))
	replayed, err := dataplane.Round(0, 0)
	require.NoError(t, err)

	require.Empty(t, anchored.Output)
	require.Empty(t, anchored.Drop)
	require.Empty(t, replayed.Output)
	require.Equal(t, frames, replayed.Drop)
	pinned, err := dataplane.Instance().Pin()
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

// Test_TrafgenService_ReportsRefusalStatuses verifies that a write the
// real backend refuses reports the status of the refusal's kind and
// publishes nothing.
//
// An over-long name and a weight past the bound report an invalid
// argument, a pipeline no generation holds a failed precondition and
// frames past the agent's memory exhausted resources.
func Test_TrafgenService_ReportsRefusalStatuses(t *testing.T) {
	large := make([][]byte, 4)
	for idx := range large {
		large[idx] = append(udpFrame(t, 9), bytes.Repeat([]byte{0xcd}, 60000)...)
	}

	cases := []struct {
		name string
		call func(t *testing.T, service *TrafgenService, device string) error
		// device is the name written under.
		device string
		code   codes.Code
	}{
		{
			name:   "over-long name",
			device: strings.Repeat("g", 128),
			call: func(t *testing.T, service *TrafgenService, device string) error {
				_, err := service.SetRate(t.Context(), fbtest.Receive(trafgenfb.NewSetRateRequest(device, 1000)))
				return err
			},
			code: codes.InvalidArgument,
		},
		{
			name:   "weight past the bound",
			device: "gen0",
			call: func(t *testing.T, service *TrafgenService, device string) error {
				bindings := &commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Name: "in", Weight: 65536}}}
				_, err := service.UpdateDevice(t.Context(), fbtest.Receive(trafgenfb.NewUpdateDeviceRequest(device, bindings)))
				return err
			},
			code: codes.InvalidArgument,
		},
		{
			name:   "missing pipeline",
			device: "gen0",
			call: func(t *testing.T, service *TrafgenService, device string) error {
				bindings := &commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Name: "absent", Weight: 1}}}
				_, err := service.UpdateDevice(t.Context(), fbtest.Receive(trafgenfb.NewUpdateDeviceRequest(device, bindings)))
				return err
			},
			code: codes.FailedPrecondition,
		},
		{
			name:   "agent memory exhausted",
			device: "gen0",
			call: func(t *testing.T, service *TrafgenService, device string) error {
				_, err := service.UploadPcap(t.Context(), fbtest.Receive(trafgenfb.NewUploadPcapRequest(device, buildPcap(t, large))))
				return err
			},
			code: codes.ResourceExhausted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativetest.NewDataplane(t, nativetest.Config{
				CPMemory:    uint64(32 * datasize.MB),
				DeviceTypes: []string{"trafgen"},
			})
			owner, err := agent.Attach(dataplane.Instance(), "trafgen", uint64(128*datasize.KB))
			require.NoError(t, err)
			service := NewTrafgenService(NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))

			err = tc.call(t, service, tc.device)
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), fbtest.Receive(trafgenfb.NewShowConfigRequest(tc.device)))
			require.Equal(t, codes.NotFound, status.Code(err), "a refused write publishes nothing")
		})
	}
}

// Test_Backend_Update_ReportsRefusedFramesAsInvalid verifies that a frame
// the dataplane cannot replay retains the builder's invalid-device cause.
//
// The service refuses such a frame when it parses the capture, so only a
// direct update reaches the backend's refusal.
func Test_Backend_Update_ReportsRefusedFramesAsInvalid(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{DeviceTypes: []string{"trafgen"}})
	owner, err := agent.Attach(dataplane.Instance(), "trafgen", uint64(4*datasize.MB))
	require.NoError(t, err)
	backend := NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver))

	_, err = backend.Update("gen0", &DeviceState{
		Frames: trafgenshm.Frames{Data: make([]byte, maxFrameLen+1), Lengths: []uint32{maxFrameLen + 1}},
	})

	require.ErrorIs(t, err, trafgenshm.ErrInvalidDevice)
}
