package l3boperator_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func TestReadServicesSnapshot(t *testing.T) {
	const valid = `version: 7
services:
  - {vip: 192.0.2.1, module: m, virtual_services: [a, A]}
  - {vip: '2001:0db8::1', module: m, virtual_services: [b]}
`
	read := func(data string, version uint64) (*op.ServicesSnapshot, error) {
		return op.ReadServicesSnapshot(strings.NewReader(data), int64(len(data)), 4096, version)
	}
	s, err := read(valid, 7)
	if err != nil || s.Version != 7 || len(s.Services) != 2 || s.Services[1].VIP.String() != "2001:db8::1" || strings.Join(s.Services[0].VirtualServices, ",") != "a,A" {
		t.Fatalf("valid snapshot: %+v, %v", s, err)
	}
	s, err = read("version: 18446744073709551615\nservices: []", ^uint64(0))
	if err != nil || s.Services == nil || len(s.Services) != 0 {
		t.Fatalf("explicit empty snapshot: %+v, %v", s, err)
	}
	for _, data := range []string{
		"version: 7", "services: []", "version: 6\nservices: []", "version: 7\nservices: {}",
		"version: '7'\nservices: []", "version: 7.0\nservices: []", "version: -1\nservices: []",
		"version: 18446744073709551616\nservices: []", "version: 7\nservices: [null]",
		valid + "extra: true", valid + "version: 7", valid + "---\nservices: []",
		strings.Replace(valid, "module: m", "module: m, other: 1", 1),
		strings.Replace(valid, "module: m", "module: 1", 1),
		strings.Replace(valid, "module: m", "module: 'bad name'", 1),
		strings.Replace(valid, "module: m", "module: "+strings.Repeat("x", 80), 1),
		strings.Replace(valid, "192.0.2.1", "192.0.2.1/32", 1),
		strings.Replace(valid, "192.0.2.1", "'2001:db8::1'", 1),
		strings.Replace(valid, "2001:0db8::1", "::ffff:192.0.2.1", 1),
		strings.Replace(valid, "2001:0db8::1", "::ffff:192.0.2.2", 1),
		strings.Replace(valid, "2001:0db8::1", "fe80::1%eth0", 1),
		strings.Replace(valid, "[a, A]", "[a, a]", 1),
		strings.Replace(valid, "[b]", "[a]", 1),
		strings.Replace(valid, "[b]", "[true]", 1),
		strings.Replace(valid, "[b]", "[]", 1),
		strings.Replace(valid, "[b]", "["+strings.Repeat("x", 256)+"]", 1),
	} {
		if got, err := read(data, 7); got != nil || err == nil {
			t.Errorf("accepted invalid snapshot %q", data)
		}
	}
	if got, err := read("version: 0\nservices: []", 0); got != nil || err == nil {
		t.Fatal("accepted zero version")
	}
}

const desiredFixture = `version: 1
parents: [{name: p, policy_ref: {source: test, key: allow}}]
services: [{vip: 192.0.2.7, module: m, virtual_services: [a]}]
binding_order: {m: [a, b]}
modules: {m: {metadata: shared}}
virtual_services:
  a:
    parent: p
    vip: 192.0.2.7
    protocol: udp
    port: 53
    scheduler: hash
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
    session_timeouts: {tcp_syn: 0, udp: 42}
    reals:
      - {address: 192.0.2.5, enabled: true, weight: 0, quorum_weight: 0}
  b:
    parent: p
    vip: '2001:db8::1'
    scheduler: wlc
    max_session_slots: 1024
    source_base_ipv6: '2001:db8::3'
    reals:
      - {address: '2001:db8::2', enabled: false, weight: 3, quorum_source: {assignment: local, revision: v2, checker: probe}}
`

// Test_ReadServicesSnapshot_Inventory verifies that an excluded VIP remains
// configured and invalid references or missing state reject the whole document.
func Test_ReadServicesSnapshot_Inventory(t *testing.T) {
	read := func(data string) (*op.ServicesSnapshot, error) {
		return op.ReadServicesSnapshot(strings.NewReader(data), int64(len(data)), 4096, 1)
	}
	snapshot, err := read(desiredFixture)
	require.NoError(t, err)
	require.Len(t, snapshot.Services, 1)
	require.Len(t, snapshot.VirtualServices(), 2)
	require.Equal(t, new(uint32(0)), snapshot.VirtualServices()["a"].Descriptor.SessionTimeouts.TcpSyn)
	require.Nil(t, snapshot.VirtualServices()["a"].Descriptor.SessionTimeouts.Tcp)
	require.Equal(t, new(uint64(0)), snapshot.VirtualServices()["a"].Reals[0].Weight)
	require.Equal(t, "probe", snapshot.VirtualServices()["b"].Reals[0].Source.Checker)
	nullable := strings.NewReplacer("metadata: shared", "metadata: null", "parent: p", "parent: p\n    metadata: null", "enabled:", "metadata: null, enabled:").Replace(desiredFixture)
	parsed, err := read(nullable)
	require.NoError(t, err)
	require.Contains(t, parsed.Modules(), "m")
	require.Empty(t, parsed.Modules()["m"].Metadata)
	require.Empty(t, parsed.VirtualServices()["a"].Descriptor.Metadata)
	require.Empty(t, parsed.VirtualServices()["a"].Descriptor.Reals.Members[0].Metadata)
	for _, tc := range [][2]string{
		{"metadata: shared", "metadata: 123"}, {"enabled:", "metadata: false, enabled:"},
		{"modules:", "unknown:"}, {"[a, b]", "[a]"}, {"[a, b]", "[a, a]"}, {"[a, b]", "[a, c]"}, {"[a, b]", "[b, a]"},
		{"parent: p", "parent: external"}, {"enabled: true, ", ""}, {"true", "yes"}, {"weight: 0, ", ""},
		{"weight: 0, ", "weight: 101, "}, {"quorum_weight: 0", "quorum_weight: '0'"}, {"checker: probe", "checker: ''"},
		{"checker: probe", "checker: probe, extra: 1"}, {"quorum_source:", "quorum_weight: 0, quorum_source:"},
		{"2001:db8::2", "fe80::1%eth0"}, {"scheduler: wlc", "scheduler: rr"}, {"udp: 42", "udp: -1"},
		{"virtual_services: [a]", "virtual_services: [b]"}, {"[a, b]", "[]"}, {"initial_session_slots: 64", "initial_session_slots: 2048"},
		{"metadata: shared", "metadata: shared, bindings: []"}, {"tcp_syn: 0", "tcp_syn: null"},
	} {
		input := strings.Replace(desiredFixture, tc[0], tc[1], 1)
		value, err := read(input)
		require.Error(t, err, "%v", tc)
		require.Nil(t, value)
	}
}
