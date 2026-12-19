//go:build linux && (amd64 || arm64)

package nativetest

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"syscall"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// FuzzFlow is a pair of addresses of one family that the seeds of a fuzz
// target travel between.
type FuzzFlow struct {
	Source      netip.Addr
	Destination netip.Addr
}

// FuzzSeeds returns the seed frames of a fuzz target: for each flow a TCP
// segment and an ICMP message cut inside its header, and an ARP request.
//
// The fuzzer mutates the seeds blindly, as it sees no coverage of the
// helper, so the seeds carry the structure a module matches on. The cut
// message still parses and reaches the module, which reads its header
// past the end of the packet unless it checks the length. A flow of mixed
// families panics.
func FuzzSeeds(flows ...FuzzFlow) [][]byte {
	var seeds [][]byte
	for _, flow := range flows {
		if flow.Source.Is4() != flow.Destination.Is4() {
			panic(fmt.Sprintf("the flow from %s to %s mixes address families", flow.Source, flow.Destination))
		}
		source, destination := net.IP(flow.Source.AsSlice()), net.IP(flow.Destination.AsSlice())
		if flow.Source.Is4() {
			seeds = append(seeds,
				framework.CreateTCPIPv4Packet(source, destination, nil, nil),
				serializeSeed(layers.EthernetTypeIPv4, &layers.IPv4{
					Version:  4,
					TTL:      64,
					Protocol: layers.IPProtocolICMPv4,
					SrcIP:    source,
					DstIP:    destination,
				}, gopacket.Payload{byte(layers.ICMPv4TypeEchoRequest), 0, 0, 0}),
			)
			continue
		}
		seeds = append(seeds,
			framework.CreateTCPIPv6Packet(source, destination, nil, nil),
			serializeSeed(layers.EthernetTypeIPv6, &layers.IPv6{
				Version:    6,
				HopLimit:   64,
				NextHeader: layers.IPProtocolICMPv6,
				SrcIP:      source,
				DstIP:      destination,
			}, gopacket.Payload{byte(layers.ICMPv6TypeEchoRequest), 0, 0, 0}),
		)
	}
	return append(seeds, serializeSeed(layers.EthernetTypeARP, &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   framework.MustParseMAC(framework.SrcMAC),
		SourceProtAddress: []byte{192, 0, 2, 1},
		DstHwAddress:      make([]byte, 6),
		DstProtAddress:    []byte{192, 0, 2, 2},
	}))
}

// serializeSeed returns the layers behind an Ethernet header of the type,
// their lengths and checksums set.
func serializeSeed(etherType layers.EthernetType, stack ...gopacket.SerializableLayer) []byte {
	ethernet := &layers.Ethernet{
		SrcMAC:       framework.MustParseMAC(framework.SrcMAC),
		DstMAC:       framework.MustParseMAC(framework.DstMAC),
		EthernetType: etherType,
	}
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if err := gopacket.SerializeLayers(buffer, options, append([]gopacket.SerializableLayer{ethernet}, stack...)...); err != nil {
		panic(fmt.Sprintf("serialize a seed frame: %v", err))
	}
	return buffer.Bytes()
}

// FuzzRound runs a fuzzed frame in a round of the worker, received on the
// device, and fails the test unless the round puts the frame out or drops
// it and gives every mbuf of the harness's pool back.
//
// A frame that no mbuf holds or that does not parse never reaches a
// module, so the test skips it. A frame that fails the test spoils the
// harness: the helper's failure is kept, and an mbuf left out stays out of
// the pool. Every later frame skips then, so no other frame takes the
// blame. The fuzzer saves the failing input as found, and it reproduces in
// a fresh process.
func (m *Dataplane) FuzzRound(t *testing.T, worker int, device uint16, frame []byte) {
	t.Helper()
	// The refusals skipped below must come from the frame alone.
	if worker < 0 || worker >= m.workers || int(device) >= m.devices {
		t.Fatalf("worker %d on device %d exceeds a topology of %d workers and %d devices", worker, device, m.workers, m.devices)
	}
	if m.failure.Load() != nil {
		t.Skip("the dataplane helper failed on an earlier frame")
	}
	if m.fuzzSpoiled.Load() {
		t.Skip("an earlier frame spoiled the pool")
	}
	if len(frame) > math.MaxUint16 {
		t.Skipf("no mbuf holds a frame of %d bytes", len(frame))
	}

	result, err := m.Round(worker, device, frame)
	if errors.Is(err, ErrRefused) && (errors.Is(err, syscall.EMSGSIZE) || errors.Is(err, syscall.EINVAL)) {
		t.Skipf("the harness refused the frame: %v", err)
	}
	if err != nil {
		t.Fatalf("%v", err)
	}
	if len(result.Output)+len(result.Drop) == 0 {
		m.fuzzSpoiled.Store(true)
		t.Fatal("the round neither put the frame out nor dropped it")
	}
	if result.OutstandingMbufs != 0 {
		m.fuzzSpoiled.Store(true)
		t.Fatalf("the round left %d mbufs of the pool outstanding", result.OutstandingMbufs)
	}
}
