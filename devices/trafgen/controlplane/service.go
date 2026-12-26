package trafgen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// maxFrameLen is the largest replay frame the dataplane can emit.
//
// The dataplane reserves mbuf tailroom with a 16-bit length, so a frame above
// this bound would wrap and corrupt the mbuf. Reject such frames at upload.
const maxFrameLen = 65535

// DeviceState holds the immutable frames and pipeline bindings of a generator.
type DeviceState struct {
	RatePps uint64
	Frames  trafgenshm.Frames
	Input   []cpconfig.DevicePipelineConfig
	Output  []cpconfig.DevicePipelineConfig
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update publishes a device config built from the pipelines, frames
	// and rate to the dataplane.
	Update(name string, payload *DeviceState) (crud.Handle, error)
	// Delete removes the named device from the dataplane registry.
	Delete(name string) error
}

// TrafgenService implements the TrafgenService gRPC server.
type TrafgenService struct {
	trafgenfb.UnimplementedTrafgenServiceServer

	core *crud.Core[*DeviceState]
}

// NewTrafgenService constructs a TrafgenService backed by the given Backend.
func NewTrafgenService(backend Backend) *TrafgenService {
	return &TrafgenService{
		core: crud.NewCore(backend),
	}
}

// UpdateDevice binds the input/output pipelines of the named generator.
//
// The loaded frames and the target rate are preserved. Generated traffic is
// demultiplexed into the configured input pipelines by the dataplane.
func (m *TrafgenService) UpdateDevice(
	ctx context.Context,
	req *trafgenfb.UpdateDeviceRequest,
) (*xgrpc.FlatBuffer[trafgenfb.UpdateDeviceResponse], error) {
	input, output := crud.DevicePipelines(req.Device(nil))
	err := m.publish(string(req.Name()), func(next *DeviceState) {
		next.Input, next.Output = input, output
	})
	if err != nil {
		return nil, err
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&trafgenfb.UpdateDeviceResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.UpdateDeviceResponse](builder), nil
}

// DeleteDevice unpublishes the named device, removing it from the
// dataplane registry, and releases the handle kept for it along with the
// loaded frames and rate.
//
// The registry delete runs before the entry is withdrawn, so a delete the
// dataplane refuses leaves the published device and its handle in place.
func (m *TrafgenService) DeleteDevice(name string) error {
	return m.core.Delete(name)
}

// ListConfigs returns all known config names of the dataplane instance.
func (m *TrafgenService) ListConfigs(
	ctx context.Context,
	req *trafgenfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := trafgenfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the loaded frame statistics and target rate for a config.
func (m *TrafgenService) ShowConfig(
	ctx context.Context,
	req *trafgenfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ShowConfigResponse], error) {
	name := string(req.Name())
	state, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	builder := flatbuffers.NewBuilder(64)
	response := trafgenfb.ShowConfigResponseT{
		RatePps:    state.RatePps,
		FrameCount: uint32(len(state.Frames.Lengths)),
		TotalBytes: uint64(len(state.Frames.Data)),
	}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ShowConfigResponse](builder), nil
}

// ShowPackets returns every loaded frame for the named config.
func (m *TrafgenService) ShowPackets(
	ctx context.Context,
	req *trafgenfb.ShowPacketsRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ShowPacketsResponse], error) {
	name := string(req.Name())
	state, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	frames := state.Frames
	// Each frame adds a vector length, a two-word table, a table offset
	// and at most one word of padding. The packet tables share a vtable.
	const perFrame = 5 * flatbuffers.SizeUOffsetT
	builder := flatbuffers.NewBuilder(64 + len(frames.Data) + perFrame*len(frames.Lengths))
	offsets := make([]flatbuffers.UOffsetT, len(frames.Lengths))
	data := frames.Data
	for idx, length := range frames.Lengths {
		packet := trafgenfb.PacketT{Data: data[:length]}
		offsets[idx] = packet.Pack(builder)
		data = data[length:]
	}
	packets := builder.CreateVectorOfTables(offsets)
	trafgenfb.ShowPacketsResponseStart(builder)
	trafgenfb.ShowPacketsResponseAddPackets(builder, packets)
	builder.Finish(trafgenfb.ShowPacketsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ShowPacketsResponse](builder), nil
}

// UploadPcap loads the frames to replay from a pcap, preserving the rate and
// the configured pipelines.
func (m *TrafgenService) UploadPcap(
	ctx context.Context,
	req *trafgenfb.UploadPcapRequest,
) (*xgrpc.FlatBuffer[trafgenfb.UploadPcapResponse], error) {
	frames, err := parsePcap(req.PcapBytes())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to parse pcap: %v", err)
	}
	if len(frames.Lengths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "pcap contains no packets")
	}
	err = m.publish(string(req.Name()), func(next *DeviceState) {
		next.Frames = frames
	})
	if err != nil {
		return nil, err
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&trafgenfb.UploadPcapResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.UploadPcapResponse](builder), nil
}

// SetRate sets the target aggregate rate, preserving the loaded pcap and the
// configured pipelines.
func (m *TrafgenService) SetRate(
	ctx context.Context,
	req *trafgenfb.SetRateRequest,
) (*xgrpc.FlatBuffer[trafgenfb.SetRateResponse], error) {
	err := m.publish(string(req.Name()), func(next *DeviceState) {
		next.RatePps = req.RatePps()
	})
	if err != nil {
		return nil, err
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&trafgenfb.SetRateResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.SetRateResponse](builder), nil
}

// publish replaces only the fields changed by the caller. A rate or
// binding update shares the previous capture, even if publication fails.
func (m *TrafgenService) publish(name string, update func(*DeviceState)) error {
	err := m.core.Mutate(name, func(current *DeviceState, ok bool) (*DeviceState, error) {
		var next DeviceState
		if ok {
			next = *current
		}
		update(&next)
		return &next, nil
	})
	if err != nil {
		return crud.PublishError(name, err, trafgenshm.ErrInvalidDevice)
	}

	return nil
}

// parsePcap collects the frames in the order and layout the native builder consumes.
func parsePcap(pcap []byte) (trafgenshm.Frames, error) {
	var frames trafgenshm.Frames
	reader, err := pcapgo.NewReader(bytes.NewReader(pcap))
	if err != nil {
		return trafgenshm.Frames{}, fmt.Errorf("failed to read pcap header: %w", err)
	}

	if linkType := reader.LinkType(); linkType != layers.LinkTypeEthernet {
		return trafgenshm.Frames{}, fmt.Errorf("unsupported link type %s: only ethernet is supported", linkType)
	}

	// The reader allocates its reusable buffer at the declared snap length.
	// An uncompressed capture also bounds the size of any individual frame.
	limit := maxFrameLen
	if !bytes.HasPrefix(pcap, []byte{0x1f, 0x8b}) {
		limit = min(limit, len(pcap))
	}
	reader.SetSnaplen(min(reader.Snaplen(), uint32(limit)))
	for {
		data, info, err := reader.ZeroCopyReadPacketData()
		if errors.Is(err, io.EOF) && info.CaptureLength == 0 {
			return frames, nil
		}
		if err != nil {
			return trafgenshm.Frames{}, fmt.Errorf("failed to read packet: %w", err)
		}
		if frames.Data == nil {
			frames.Data = make([]byte, 0, len(pcap))
		}
		frames.Data = append(frames.Data, data...)
		frames.Lengths = append(frames.Lengths, uint32(len(data)))
	}
}
