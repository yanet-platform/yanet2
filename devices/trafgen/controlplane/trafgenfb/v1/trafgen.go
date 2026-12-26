package trafgenfb

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewUpdateDeviceRequest(name string, device *commonfb.DeviceT) *xgrpc.FlatBuffer[UpdateDeviceRequest] {
	builder := flatbuffers.NewBuilder(256)
	request := UpdateDeviceRequestT{Name: name, Device: device}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDeviceRequest](builder)
}

func NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	builder := flatbuffers.NewBuilder(16)
	request := ListConfigsRequestT{}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ListConfigsRequest](builder)
}

func NewShowConfigRequest(name string) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowConfigRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewShowPacketsRequest(name string) *xgrpc.FlatBuffer[ShowPacketsRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowPacketsRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowPacketsRequest](builder)
}

func NewUploadPcapRequest(name string, pcap []byte) *xgrpc.FlatBuffer[UploadPcapRequest] {
	builder := flatbuffers.NewBuilder(64 + len(name) + len(pcap))
	request := UploadPcapRequestT{Name: name, Pcap: pcap}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UploadPcapRequest](builder)
}

func NewSetRateRequest(name string, ratePps uint64) *xgrpc.FlatBuffer[SetRateRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := SetRateRequestT{Name: name, RatePps: ratePps}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[SetRateRequest](builder)
}

func (m *UpdateDeviceRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen); err != nil {
		return err
	}
	var device commonfb.Device
	if err := m.Device(&device).Validate(); err != nil {
		return fmt.Errorf("device: %w", err)
	}
	return nil
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}

func (m *ShowPacketsRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}

func (m *UploadPcapRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}

func (m *SetRateRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}
