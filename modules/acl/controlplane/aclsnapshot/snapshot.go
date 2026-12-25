// Package aclsnapshot builds and reads immutable FlatBuffers ACL configurations.
package aclsnapshot

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Snapshot owns the wire image. Only the compiler needs decoded rules.
type Snapshot struct {
	root aclfb.UpdateConfigRequest
}

// TakeRequest takes ownership of a request verified by the FlatBuffers codec
// and returns its validated compiler input.
//
// The caller must stop using all aliases of the request buffer. The request
// view is cleared before this function returns, including when validation
// fails.
// Returned rules may share network slices. The compiler treats them as
// read-only, and the snapshot retains none of the decoded data.
func TakeRequest(request *aclfb.UpdateConfigRequest) (*Snapshot, []aclshm.ACLRule, error) {
	m := &Snapshot{root: *request}
	*request = aclfb.UpdateConfigRequest{}
	rules, err := m.decodeRules()
	if err != nil {
		return nil, nil, err
	}
	return m, rules, nil
}

// Name returns the module configuration name.
func (m *Snapshot) Name() string {
	return string(m.root.Name())
}

// MapNames returns the IPv4 and IPv6 fwstate map names.
func (m *Snapshot) MapNames() (string, string) {
	return string(m.root.FwtableNameV4()), string(m.root.FwtableNameV6())
}

// UpdateConfig returns the original request for transmission.
func (m *Snapshot) UpdateConfig() *xgrpc.FlatBuffer[aclfb.UpdateConfigRequest] {
	return xgrpc.WrapFlatBuffer[aclfb.UpdateConfigRequest](m.root.Table().Bytes)
}

// ShowConfig returns the same bytes under the layout-compatible response type.
func (m *Snapshot) ShowConfig() *xgrpc.FlatBuffer[aclfb.ShowConfigResponse] {
	return xgrpc.WrapFlatBuffer[aclfb.ShowConfigResponse](m.root.Table().Bytes)
}

func checkConfig(name string, rules []aclshm.ACLRule, mapName4, mapName6 string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if !utf8.ValidString(name) || !utf8.ValidString(mapName4) || !utf8.ValidString(mapName6) {
		return errors.New("configuration and map names must be valid UTF-8")
	}
	if err := cpconfig.CheckModuleName(name); err != nil {
		return err
	}
	if len(rules) == 0 {
		return errors.New("rules must contain at least one rule")
	}
	if err := aclshm.CheckRequest(rules, mapName4, mapName6); err != nil {
		return err
	}
	for idx := range rules {
		rule := &rules[idx]
		if !utf8.ValidString(rule.Counter) {
			return fmt.Errorf("rules[%d]: counter must be valid UTF-8", idx)
		}
		for deviceIdx, device := range rule.Devices {
			if !utf8.ValidString(device.Name) {
				return fmt.Errorf("rules[%d].devices[%d]: name must be valid UTF-8", idx, deviceIdx)
			}
		}
		for _, span := range rule.SrcPortRanges {
			if span.From > span.To {
				return fmt.Errorf("rules[%d]: invalid source port range", idx)
			}
		}
		for _, span := range rule.DstPortRanges {
			if span.From > span.To {
				return fmt.Errorf("rules[%d]: invalid destination port range", idx)
			}
		}
	}
	return nil
}

// stringArena packs strings that share a lifetime into preallocated blocks.
// Each build or read owns its own arena.
type stringArena struct {
	block strings.Builder
}

func (m *stringArena) Store(value []byte) string {
	if len(value) == 0 {
		return ""
	}
	if len(value) > m.block.Cap()-m.block.Len() {
		// Start a new block without copying earlier strings. Grow small
		// blocks geometrically and let oversized values fill their own.
		const maxGrowth = 64 << 10
		size := max(len(value), min(2*m.block.Cap(), maxGrowth))
		m.block.Reset()
		m.block.Grow(size)
	}
	start := m.block.Len()
	m.block.Write(value)
	return m.block.String()[start:]
}
