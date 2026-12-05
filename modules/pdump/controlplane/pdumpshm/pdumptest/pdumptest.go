//go:build linux && (amd64 || arm64)

// Package pdumptest writes records into rings for tests the way the
// dataplane does: a dataplane whose device runs a pdump configuration on
// its input turns each frame it receives into a record of the ring the
// configuration links, through the dataplane's own ring writer.
//
// A record's payload is the pdump metadata followed by the frame's first
// snapshot-length bytes, so a test picks a record's length with the
// snapshot length and the frame's size. Only tests import it.
package pdumptest

import (
	"encoding/binary"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

const (
	// Device is the device whose input runs the capture.
	Device = "port0"
	// Name is the name of the capture's pdump configuration.
	Name = "capture"
	// RecordOverhead is what a record holds besides the captured bytes:
	// the ring's frame and the pdump metadata.
	RecordOverhead = ringshm.RecordFrameSize + pdumpshm.RecordHdrSize
	// MinFrameSize is the size of the shortest frame: Ethernet pads a
	// shorter one.
	MinFrameSize = 60

	// function, chain and the pipelines name the topology the device
	// runs: the capture on its input, nothing on its output.
	function       = "capture"
	chain          = "capture"
	pipeline       = "capture"
	outputPipeline = "capture-output"
	// frameType is an EtherType no protocol owns, so the dataplane passes
	// the frame on without parsing its payload.
	frameType = layers.EthernetType(0x88b5)
)

// AcceptAll is a program that accepts every packet: it returns one.
//
// Each word is a DPDK instruction: opcode, registers, offset and
// immediate, low byte first.
var AcceptAll = []uint64{
	0x0000_0001_0000_00b7, // mov r0, 1
	0x0000_0000_0000_0095, // exit
}

// Capture is a dataplane whose device runs the capture on its input, with
// an agent of its own attached.
//
// Nothing is published until the first link.
type Capture struct {
	*nativetest.Dataplane
	Owner *agent.Agent

	t      testing.TB
	module *layout.CpModule
}

// NewCapture starts a dataplane of the configuration with the pdump
// module, the ring object, the plain device type and the capture's device
// added, and attaches the agent "capture".
func NewCapture(t testing.TB, config nativetest.Config) *Capture {
	t.Helper()
	config.Modules = append(config.Modules, pdumpshm.ModuleType)
	config.ObjectTypes = append(config.ObjectTypes, ringshm.ObjectType)
	config.DeviceTypes = append(config.DeviceTypes, "plain")
	config.Devices = append([]string{Device}, config.Devices...)
	dataplane := nativetest.NewDataplane(t, config)
	owner, err := agent.Attach(dataplane.Instance(), "capture", uint64(4*datasize.MB))
	require.NoError(t, err)
	return &Capture{Dataplane: dataplane, Owner: owner, t: t}
}

// Delivery returns the option that hands a publication to the workers.
func (m *Capture) Delivery() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// NewRing builds a ring of the name, capacity and publish batch and
// publishes it; it is deleted and freed when the test ends.
func (m *Capture) NewRing(name string, capacity, publishBatch uint32) *ringshm.Ring {
	m.t.Helper()
	ring, err := ringshm.NewRing(m.Owner, name, capacity, publishBatch)
	require.NoError(m.t, err)
	require.NoError(m.t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{ring.Object()}, m.Delivery()))
	m.t.Cleanup(func() {
		require.NoError(m.t, cpconfig.DeleteObject(m.Instance(), ringshm.ObjectType, name, m.Delivery()))
		require.NoError(m.t, ring.Free())
	})
	return ring
}

// Link captures every frame on the device's input into the named ring,
// cut to the snapshot length, replacing the capture's earlier
// configuration.
func (m *Capture) Link(ring string, snaplen uint32) {
	m.t.Helper()
	m.Publish(pdumpshm.Config{
		Program: AcceptAll,
		Mode:    pdumpshm.DefaultMode,
		Snaplen: snaplen,
		Ring:    ring,
	})
}

// Publish publishes the configuration as the capture, replacing its
// earlier one, behind the published modules the chain runs first.
//
// The first publication publishes the topology that runs the capture and
// removes the capture when the test ends, before the rings it links go.
func (m *Capture) Publish(config pdumpshm.Config, before ...cpconfig.ChainModuleConfig) {
	m.t.Helper()
	module, err := pdumpshm.NewConfig(m.Owner, Name, config)
	require.NoError(m.t, err)
	if err := cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, m.Delivery()); err != nil {
		require.NoError(m.t, pdumpshm.FreeConfig(module))
		require.NoError(m.t, err)
	}
	m.publishChain(append(before, cpconfig.ChainModuleConfig{Type: pdumpshm.ModuleType, Name: Name})...)
	if m.module == nil {
		m.publishTopology()
		m.t.Cleanup(m.Unlink)
	} else {
		require.NoError(m.t, pdumpshm.FreeConfig(m.module))
	}
	m.module = module
}

// Unlink stops the capture: the chain runs nothing, and the configuration
// is deleted and freed, so no capture links a ring any longer.
func (m *Capture) Unlink() {
	m.t.Helper()
	if m.module == nil {
		return
	}
	m.publishChain()
	require.NoError(m.t, cpconfig.DeleteModule(m.Instance(), pdumpshm.ModuleType, Name, m.Delivery()))
	require.NoError(m.t, pdumpshm.FreeConfig(m.module))
	m.module = nil
}

// publishTopology publishes the pipeline running the capture's function
// and the device whose input runs it.
func (m *Capture) publishTopology() {
	m.t.Helper()
	require.NoError(m.t, cpconfig.UpdatePipelines(m.Instance(), []cpconfig.PipelineConfig{
		{Name: pipeline, Functions: []string{function}},
		{Name: outputPipeline},
	}, m.Delivery()))
	device, err := cpconfig.NewPlainDevice(m.Owner, cpconfig.DeviceConfig{
		Name:   Device,
		Input:  []cpconfig.DevicePipelineConfig{{Name: pipeline, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: outputPipeline, Weight: 1}},
	})
	require.NoError(m.t, err)
	require.NoError(m.t, cpconfig.UpdateDevices(m.Instance(), []*layout.CpDevice{device}, m.Delivery()))
}

// publishChain publishes the capture's function with its chain running
// the modules.
func (m *Capture) publishChain(modules ...cpconfig.ChainModuleConfig) {
	m.t.Helper()
	require.NoError(m.t, cpconfig.UpdateFunctions(m.Instance(), []cpconfig.FunctionConfig{{
		Name: function,
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: chain, Modules: modules},
			Weight: 1,
		}},
	}}, m.Delivery()))
}

// Write runs one round of the frames on the worker, received on the
// capture's device, so each becomes a record of the worker's ring.
//
// The ring's writer publishes the round's records when the round ends.
func (m *Capture) Write(worker int, frames ...[]byte) {
	m.t.Helper()
	_, err := m.Round(worker, 0, frames...)
	require.NoError(m.t, err)
}

// Frame returns an Ethernet frame of the size, at least MinFrameSize, of
// an EtherType no protocol owns, whose bytes behind the header all hold
// the fill.
func Frame(t testing.TB, size int, fill byte) []byte {
	t.Helper()
	require.GreaterOrEqual(t, size, MinFrameSize)
	payload := make([]byte, size-14)
	for idx := range payload {
		payload[idx] = fill
	}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{},
		&layers.Ethernet{
			SrcMAC:       []byte{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       []byte{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: frameType,
		},
		gopacket.Payload(payload),
	))
	return buffer.Bytes()
}

// Packet returns the captured bytes of a record's payload, behind its
// metadata, failing the test unless the metadata opens with the pdump
// magic.
func Packet(t testing.TB, payload []byte) []byte {
	t.Helper()
	require.GreaterOrEqual(t, len(payload), int(pdumpshm.RecordHdrSize), "a record shorter than its metadata")
	require.Equal(t, pdumpshm.RecordMagic, binary.LittleEndian.Uint32(payload), "the record's magic")
	return payload[pdumpshm.RecordHdrSize:]
}
