package yanetsnap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
)

type generatorDevice struct{}

func (generatorDevice) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := trafgenfb.NewTrafgenServiceClient(connection).ShowConfig(ctx, trafgenfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	return response.Table().Bytes, nil
}

func (generatorDevice) Load(name string, data []byte) (BinaryConfig, error) {
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxDeviceNameLen); err != nil {
		return nil, err
	}
	var response trafgenfb.ShowConfigResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid generator configuration FlatBuffer")
	}
	return generatorConfig{name: name, ShowConfigResponseT: *response.UnPack()}, nil
}

type generatorConfig struct {
	name string
	trafgenfb.ShowConfigResponseT
}

func (m generatorConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(generatorConfig)
	return ok && m == config
}

// Restore sets the rate last, once the bindings and frames are in place.
func (m generatorConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := trafgenfb.NewTrafgenServiceClient(connection).SetRate(ctx, trafgenfb.NewSetRateRequest(m.name, m.RatePps))
	return err
}

// GeneratorRate returns zero for a stopped generator or a missing capture.
func (m *Snapshot) GeneratorRate(name string) uint64 {
	for _, device := range m.Devices {
		if generator, ok := device.Binary.(generatorConfig); ok && device.Name == name {
			return generator.RatePps
		}
	}
	return 0
}

// An empty capture cannot clear existing frames. Check the target before
// changing even the bindings, or its old frames would run at the captured rate.
func prepareGenerator(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	info ynfb.DeviceInfo,
	frames *trafgenfb.ShowPacketsResponse,
) error {
	name := string(info.Name())
	client := trafgenfb.NewTrafgenServiceClient(connection)
	var capture []byte
	if frames.PacketsLength() == 0 {
		held, err := client.ShowPackets(ctx, trafgenfb.NewShowPacketsRequest(name))
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		if err == nil && (held.Truncated() || held.PacketsLength() != 0) {
			return errors.New("the target holds frames of the generator and the capture holds none; delete the device before the replay")
		}
	} else {
		var err error
		capture, err = captureFile(frames)
		if err != nil {
			return err
		}
	}
	if _, err := client.UpdateDevice(ctx, trafgenfb.NewUpdateDeviceRequest(name, deviceBindings(info))); err != nil {
		return err
	}
	if len(capture) > 0 {
		_, err := client.UploadPcap(ctx, trafgenfb.NewUploadPcapRequest(name, capture))
		return err
	}
	return nil
}

// captureFile writes frames as a classic pcap, the format the generator reads.
func captureFile(frames *trafgenfb.ShowPacketsResponse) ([]byte, error) {
	var file bytes.Buffer
	file.Grow(len(frames.Table().Bytes))
	writer := pcapgo.NewWriter(&file)
	if err := writer.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		return nil, fmt.Errorf("write the capture header: %w", err)
	}
	var packet trafgenfb.Packet
	for idx := range frames.PacketsLength() {
		frames.Packets(&packet, idx)
		frame := packet.DataBytes()
		info := gopacket.CaptureInfo{Timestamp: time.Unix(0, 0), CaptureLength: len(frame), Length: len(frame)}
		if err := writer.WritePacket(info, frame); err != nil {
			return nil, fmt.Errorf("write frame %d of %d bytes: %w", idx+1, len(frame), err)
		}
	}
	return file.Bytes(), nil
}

func equalFrames(left, right *trafgenfb.ShowPacketsResponse) bool {
	if left.PacketsLength() != right.PacketsLength() {
		return false
	}
	var a, b trafgenfb.Packet
	for idx := range left.PacketsLength() {
		left.Packets(&a, idx)
		right.Packets(&b, idx)
		if !bytes.Equal(a.DataBytes(), b.DataBytes()) {
			return false
		}
	}
	return true
}
