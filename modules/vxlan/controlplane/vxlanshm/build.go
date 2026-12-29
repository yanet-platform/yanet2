// Package vxlanshm builds VXLAN module configurations in shared memory.
package vxlanshm

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

// NewConfig validates settings before allocating shared memory.
func NewConfig(owner *agent.Agent, name string, settings vxlanfb.SettingsT) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames("vxlan", name); err != nil {
		return nil, err
	}
	tunnel, err := parseTunnel(settings)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", cpconfig.ErrInvalidInput, err)
	}
	context := &owner.Agent.MemoryContext
	config := shmalloc.AllocNode[layout.VxlanModuleConfig](context, 0)
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*config = layout.VxlanModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, "vxlan", name); err != nil {
		shmalloc.FreeNode(context, config, 0)
		return nil, err
	}
	config.Tunnel = tunnel
	if settings.Encapsulate {
		config.Encapsulate = 1
	}
	return &config.CpModule, nil
}

// FreeConfig releases a configuration once no generation references it.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	cpconfig.FiniModule(module)
	// The module header is the first field of the allocation.
	shmalloc.FreeNode(&owner.MemoryContext, (*layout.VxlanModuleConfig)(unsafe.Pointer(module)), 0)
	cpconfig.DestroyReleased(owner)
	return nil
}

func parseTunnel(settings vxlanfb.SettingsT) (layout.VxlanTunnel, error) {
	tunnel := layout.VxlanTunnel{Vni: settings.Vni, DstPort: settings.DstPort}
	if tunnel.Vni > 0xffffff || tunnel.DstPort == 0 {
		return tunnel, fmt.Errorf("expected a 24-bit VNI and nonzero destination port")
	}
	if !settings.Encapsulate {
		if settings.SrcIp != "" || settings.DstIp != "" || settings.SrcMac != "" || settings.DstMac != "" {
			return tunnel, fmt.Errorf("outer addresses apply only to encapsulation")
		}
		return tunnel, nil
	}
	for _, endpoint := range []struct {
		IP, MAC  string
		Address  *uint32
		Hardware *[6]byte
	}{
		{settings.SrcIp, settings.SrcMac, &tunnel.SrcIp, &tunnel.SrcMac},
		{settings.DstIp, settings.DstMac, &tunnel.DstIp, &tunnel.DstMac},
	} {
		address, err := netip.ParseAddr(endpoint.IP)
		if err != nil || !address.Is4() {
			return tunnel, fmt.Errorf("invalid outer IPv4 address")
		}
		hardware, err := net.ParseMAC(endpoint.MAC)
		if err != nil || len(hardware) != 6 {
			return tunnel, fmt.Errorf("invalid outer Ethernet address")
		}
		*endpoint.Address = binary.NativeEndian.Uint32(address.AsSlice())
		copy(endpoint.Hardware[:], hardware)
	}
	return tunnel, nil
}
