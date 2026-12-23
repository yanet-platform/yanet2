//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_NewConfig_ProtocolLayers verifies that L4 requires a header for
// every spelling of the full port domain. L3 only needs the IP header.
func Test_NewConfig_ProtocolLayers(t *testing.T) {
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierLPM} {
		t.Run(string(classifier), func(t *testing.T) {
			checkProtocolLayers(t, classifier)
		})
	}
}

// checkProtocolLayers distinguishes IP protocol matches from header matches.
func checkProtocolLayers(t *testing.T, classifier aclshm.Classifier) {
	t.Helper()
	tcp := filter.ProtoRanges{{From: 6, To: 6}}
	for _, tc := range []struct {
		name         string
		rule         aclshm.ACLRule
		whole, later bool
	}{
		{"empty IP set", aclshm.ACLRule{Kind: aclshm.RuleKindL3}, false, false},
		{"TCP number", aclshm.ACLRule{Kind: aclshm.RuleKindL3, ProtoRanges: tcp}, true, true},
		{"TCP non-initial", aclshm.ACLRule{Kind: aclshm.RuleKindL3, ProtoRanges: tcp, Fragment: filter.FragmentFrag}, false, true},
		{"TCP offset zero", aclshm.ACLRule{Kind: aclshm.RuleKindL3, ProtoRanges: tcp, Fragment: filter.FragmentNone}, true, false},
		{"TCP header", aclshm.ACLRule{Kind: aclshm.RuleKindL4, Transports: []*aclpb.Transport{tcpHeader}, SrcPortRanges: anyPorts, DstPortRanges: anyPorts}, true, false},
		{"adjacent ranges", aclshm.ACLRule{Kind: aclshm.RuleKindL4, Transports: []*aclpb.Transport{tcpHeader}, SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{To: 32767}, {From: 32768, To: 65535}}}, true, false},
		{"full range last", aclshm.ACLRule{Kind: aclshm.RuleKindL4, Transports: []*aclpb.Transport{tcpHeader}, SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{From: 80, To: 80}, {To: 65535}}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := newACLDataplane(t)
			rule := tc.rule
			rule.Src4s, rule.Dst4s = any4, any4
			rule.Actions, rule.Counter = counted(aclshm.ActionAllow), "match"
			module, err := aclshm.NewConfig(dataplane.owner, "acl0", []aclshm.ACLRule{rule}, "", "", aclshm.WithClassifier(classifier))
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
			dataplane.publishTopology(t)
			ip := func(protocol layers.IPProtocol) *layers.IPv4 { return ipv4("10.1.1.1", "192.0.2.1", protocol) }
			first := ip(layers.IPProtocolTCP)
			first.Flags = layers.IPv4MoreFragments
			for _, packet := range []struct {
				frame   []byte
				matches bool
			}{
				{tcpFrame(t, ip(layers.IPProtocolTCP), 100, 443, true), tc.whole},
				{tcpFrame(t, first, 100, 443, true), tc.whole},
				{payloadFrame(t, fragment(ip(layers.IPProtocolTCP))), tc.later},
				{payloadFrame(t, fragment(ip(layers.IPProtocolUDP))), false},
			} {
				before := dataplane.ruleCount(t, "match")
				_, err := dataplane.Round(0, 0, packet.frame)
				require.NoError(t, err)
				require.Equal(t, packet.matches, dataplane.ruleCount(t, "match") > before)
			}
		})
	}
}
