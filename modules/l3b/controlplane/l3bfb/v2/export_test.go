package l3bfb_test

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Fixed F30 snapshots also decoded by the CLI in f30_reference_documents.rs.
const (
	vsExport = `
0c 00 00 00 08 00 0a 00 09 00 04 00 08 00 00 00
10 00 00 00 00 01 0a 00 10 00 0c 00 08 00 04 00
0a 00 00 00 0c 00 00 00 00 10 00 00 9c 00 00 00
02 00 00 00 4c 00 00 00 04 00 00 00 c6 ff ff ff
00 00 00 00 c8 00 00 00 04 00 00 00 14 ff ff ff
08 00 00 00 0c 00 00 00 03 00 00 00 b1 b2 b3 00
28 ff ff ff 91 1f 00 00 04 00 00 00 04 00 00 00
c6 33 64 07 00 00 0a 00 10 00 0c 00 08 00 07 00
0a 00 00 00 00 00 00 01 64 00 00 00 04 00 00 00
58 ff ff ff 08 00 00 00 0c 00 00 00 02 00 00 00
a1 a2 00 00 6c ff ff ff 90 1f 00 00 04 00 00 00
04 00 00 00 c0 00 02 14 00 00 00 00 0c 00 14 00
10 00 0c 00 08 00 04 00 0c 00 00 00 10 00 00 00
70 00 00 00 94 00 00 00 a4 00 00 00 7a ff ff ff
04 00 00 00 02 00 00 00 2c 00 00 00 04 00 00 00
b8 ff ff ff c8 00 00 00 04 00 00 00 c4 ff ff ff
91 1f 00 00 04 00 00 00 04 00 00 00 c6 33 64 07
00 00 00 00 dc ff ff ff 64 00 00 00 04 00 00 00
e8 ff ff ff 90 1f 00 00 04 00 00 00 04 00 00 00
c0 00 02 14 00 00 00 00 08 00 0c 00 08 00 04 00
08 00 00 00 08 00 00 00 0c 00 00 00 01 00 00 00
01 00 00 00 06 00 00 00 70 61 72 65 6e 74 00 00
00 00 06 00 08 00 04 00 06 00 00 00 04 00 00 00
04 00 00 00 c0 00 02 0a 00 00 00 00 03 00 00 00
76 73 30 00
`

	vsExportUnknownAdmin = `
0c 00 00 00 08 00 0a 00 09 00 04 00 08 00 00 00
10 00 00 00 00 01 0a 00 10 00 0c 00 08 00 04 00
0a 00 00 00 0c 00 00 00 00 10 00 00 98 00 00 00
02 00 00 00 48 00 00 00 04 00 00 00 08 ff ff ff
c8 00 00 00 04 00 00 00 14 ff ff ff 08 00 00 00
0c 00 00 00 03 00 00 00 b1 b2 b3 00 28 ff ff ff
91 1f 00 00 04 00 00 00 04 00 00 00 c6 33 64 07
00 00 0a 00 10 00 0c 00 08 00 07 00 0a 00 00 00
00 00 00 01 64 00 00 00 04 00 00 00 58 ff ff ff
08 00 00 00 0c 00 00 00 02 00 00 00 a1 a2 00 00
6c ff ff ff 90 1f 00 00 04 00 00 00 04 00 00 00
c0 00 02 14 00 00 00 00 0c 00 14 00 10 00 0c 00
08 00 04 00 0c 00 00 00 10 00 00 00 70 00 00 00
94 00 00 00 a4 00 00 00 7a ff ff ff 04 00 00 00
02 00 00 00 2c 00 00 00 04 00 00 00 b8 ff ff ff
c8 00 00 00 04 00 00 00 c4 ff ff ff 91 1f 00 00
04 00 00 00 04 00 00 00 c6 33 64 07 00 00 00 00
dc ff ff ff 64 00 00 00 04 00 00 00 e8 ff ff ff
90 1f 00 00 04 00 00 00 04 00 00 00 c0 00 02 14
00 00 00 00 08 00 0c 00 08 00 04 00 08 00 00 00
08 00 00 00 0c 00 00 00 01 00 00 00 01 00 00 00
06 00 00 00 70 61 72 65 6e 74 00 00 00 00 06 00
08 00 04 00 06 00 00 00 04 00 00 00 04 00 00 00
c0 00 02 0a 00 00 00 00 03 00 00 00 76 73 30 00
`

	moduleConfigExport = `
0c 00 00 00 08 00 0c 00 0b 00 04 00 08 00 00 00
08 00 00 00 00 00 00 02 8e ff ff ff 10 00 00 00
0c 00 10 00 0c 00 08 00 00 00 04 00 0c 00 00 00
0c 00 00 00 5c 00 00 00 d4 00 00 00 b2 ff ff ff
04 00 00 00 02 00 00 00 24 00 00 00 04 00 00 00
68 ff ff ff 08 00 00 00 0c 00 00 00 02 00 00 00
02 02 00 00 03 00 00 00 76 73 31 00 84 ff ff ff
08 00 00 00 0c 00 00 00 01 00 00 00 01 00 00 00
03 00 00 00 76 73 30 00 00 00 06 00 08 00 04 00
06 00 00 00 04 00 00 00 02 00 00 00 38 00 00 00
04 00 00 00 bc ff ff ff 08 00 00 00 0c 00 00 00
01 00 00 00 03 00 00 00 d0 ff ff ff 08 00 00 00
0c 00 00 00 02 00 00 00 02 02 00 00 03 00 00 00
76 73 31 00 ec ff ff ff 08 00 00 00 14 00 00 00
01 00 00 00 03 00 00 00 08 00 0c 00 08 00 04 00
08 00 00 00 08 00 00 00 0c 00 00 00 01 00 00 00
01 00 00 00 03 00 00 00 76 73 30 00 03 00 00 00
6d 63 30 00
`

	serviceExport = `
0c 00 00 00 08 00 0c 00 0b 00 04 00 08 00 00 00
08 00 00 00 00 00 00 03 f4 ff ff ff 10 00 00 00
2c 00 00 00 08 00 0c 00 08 00 04 00 08 00 00 00
08 00 00 00 10 00 00 00 04 00 00 00 73 76 63 30
00 00 00 00 03 00 00 00 73 6c 62 00 04 00 00 00
73 76 63 30 00 00 00 00
`
)

// reference decodes a fixed snapshot independently of the exporter.
func reference(t *testing.T, text string) []byte {
	t.Helper()
	body, err := hex.DecodeString(strings.Join(strings.Fields(text), ""))
	require.NoError(t, err)
	return body
}

// observation builds one diagnostic with its own destination and incarnation.
func observation(address []byte, port *uint32, incarnation ...byte) *l3bfb.AcceptedRealT {
	return &l3bfb.AcceptedRealT{
		Real: &l3bfb.RealRefT{
			Key:         &l3bfb.RealKeyT{DestinationAddress: address, Port: port},
			Incarnation: incarnation,
		},
	}
}

// Test_VirtualServiceExport_Reference verifies that a missing administrative
// decision and an explicit disable produce distinct, stable snapshots.
func Test_VirtualServiceExport_Reference(t *testing.T) {
	first := observation([]byte{192, 0, 2, 20}, new(uint32(8080)), 0xa1, 0xa2)
	second := observation([]byte{198, 51, 100, 7}, new(uint32(8081)), 0xb1, 0xb2, 0xb3)
	first.ConfiguredWeight, first.AdminEnabled = 100, new(true)
	second.ConfiguredWeight = 200
	service := &l3bfb.VirtualServiceT{
		Name:   "vs0",
		Key:    &l3bfb.VsKeyT{Vip: []byte{192, 0, 2, 10}},
		Parent: &l3bfb.ObjectRefT{Name: "parent", Incarnation: []byte{1}},
		Reals: &l3bfb.RealListT{Members: []*l3bfb.RealT{
			{Key: first.Real.Key, InitialWeight: new(uint32(100))},
			{Key: second.Real.Key, InitialWeight: new(uint32(200))},
		}},
	}
	for _, tc := range []struct {
		name    string
		enabled *bool
		want    string
	}{
		{"Disabled", new(false), vsExport},
		{"Unknown", nil, vsExportUnknownAdmin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second.AdminEnabled = tc.enabled
			body, err := l3bfb.EncodeVirtualServiceExport(service, 4096, []*l3bfb.AcceptedRealT{second, first})
			require.NoError(t, err)
			require.Equal(t, reference(t, tc.want), body)
			export, err := l3bfb.DecodeVirtualServiceExport(body)
			require.NoError(t, err)
			require.Equal(t, &l3bfb.VsExportT{
				Vs:          service,
				ActualSlots: 4096,
				RealState:   []*l3bfb.AcceptedRealT{first, second},
			}, export.UnPack())
		})
	}
}

// Test_VirtualServiceExport_Ordering verifies that the accepted descriptor
// keeps its original order, while diagnostics sort independently of input.
func Test_VirtualServiceExport_Ordering(t *testing.T) {
	address := []byte{192, 0, 2, 1}
	sorted := []*l3bfb.AcceptedRealT{
		observation(address, nil, 255),
		observation(address, nil, 0, 1),
		observation(address, nil, 0, 2),
		observation(address, new(uint32(0)), 1),
		observation(address, new(uint32(1)), 255),
		observation(address, new(uint32(1)), 0, 1),
		observation(address, new(uint32(1)), 1, 0),
		observation(address, new(uint32(2)), 0),
		observation([]byte{192, 0, 2, 2}, nil, 1),
		observation([]byte{15: 1}, nil, 1),
	}
	sorted[0].AdminEnabled = new(false)
	sorted[1].AdminEnabled = new(true)
	sorted[1].ConfiguredWeight = 100
	service := validVirtualService()
	service.Reals.Members = []*l3bfb.RealT{
		{Key: sorted[len(sorted)-1].Real.Key, InitialWeight: new(uint32(22)), Metadata: "first"},
		{Key: sorted[0].Real.Key, InitialWeight: new(uint32(0)), Metadata: "second"},
	}
	input := slices.Clone(sorted)
	slices.Reverse(input)
	body, err := l3bfb.EncodeVirtualServiceExport(service, 4096, input)
	require.NoError(t, err)
	require.Same(t, sorted[len(sorted)-1], input[0])
	again, err := l3bfb.EncodeVirtualServiceExport(service, 4096, sorted)
	require.NoError(t, err)
	require.Equal(t, body, again)
	export, err := l3bfb.DecodeVirtualServiceExport(body)
	require.NoError(t, err)
	require.Equal(t, service, export.Vs(nil).UnPack())
	require.Equal(t, uint32(4096), export.ActualSlots())
	require.Equal(t, sorted, export.UnPack().RealState)
}

// Test_VirtualServiceExport_Defaults verifies that zero capacity and weight
// survive readback with no administrative decision or no observations at all.
func Test_VirtualServiceExport_Defaults(t *testing.T) {
	state := observation([]byte{192, 0, 2, 20}, nil, 1)
	for _, states := range [][]*l3bfb.AcceptedRealT{nil, {state}} {
		body, err := l3bfb.EncodeVirtualServiceExport(validVirtualService(), 0, states)
		require.NoError(t, err)
		export, err := l3bfb.DecodeVirtualServiceExport(body)
		require.NoError(t, err)
		require.Zero(t, export.ActualSlots())
		require.Equal(t, len(states), export.RealStateLength())
		for idx, want := range states {
			require.Equal(t, want, export.UnPack().RealState[idx])
		}
	}
}

// Test_VirtualServiceExport_RejectsDuplicateState verifies that conflicting
// weights identify the repeated real even when another entry separates them.
func Test_VirtualServiceExport_RejectsDuplicateState(t *testing.T) {
	first := observation([]byte{192, 0, 2, 20}, new(uint32(8080)), 0xa1, 0xa2)
	first.ConfiguredWeight, first.AdminEnabled = 100, new(true)
	second := observation([]byte{198, 51, 100, 7}, new(uint32(8081)), 0xb1, 0xb2, 0xb3)
	duplicate := &l3bfb.AcceptedRealT{Real: first.Real, ConfiguredWeight: 300, AdminEnabled: new(false)}
	for _, tc := range []struct {
		name   string
		states []*l3bfb.AcceptedRealT
	}{
		{"adjacent", []*l3bfb.AcceptedRealT{first, duplicate}},
		{"separated", []*l3bfb.AcceptedRealT{first, second, duplicate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := l3bfb.EncodeVirtualServiceExport(validVirtualService(), 4096, tc.states)
			require.ErrorContains(t, err, "c0000214 port 8080 incarnation a1a2")
		})
	}
}

// Test_VirtualServiceExport_InvalidDiagnostics verifies that the reader
// rejects descending or duplicate identities even from a different writer.
func Test_VirtualServiceExport_InvalidDiagnostics(t *testing.T) {
	first := observation([]byte{192, 0, 2, 1}, nil, 1)
	second := observation([]byte{192, 0, 2, 1}, new(uint32(0)), 1)
	for _, tc := range []struct {
		name   string
		states []*l3bfb.AcceptedRealT
	}{
		{"duplicate", []*l3bfb.AcceptedRealT{first, first}},
		{"descending", []*l3bfb.AcceptedRealT{second, first}},
		{"missing key", []*l3bfb.AcceptedRealT{{Real: &l3bfb.RealRefT{}}}},
		{"missing identity", []*l3bfb.AcceptedRealT{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := pack(&l3bfb.SnapshotT{Body: &l3bfb.ExportT{
				Type: l3bfb.ExportVsExport, Value: &l3bfb.VsExportT{Vs: validVirtualService(), RealState: tc.states},
			}})
			_, err := l3bfb.DecodeVirtualServiceExport(body)
			require.Error(t, err)
		})
	}
}

// Test_ModuleConfigExport_Bindings verifies that reversing the binding
// order changes the snapshot and the order in the writable document.
func Test_ModuleConfigExport_Bindings(t *testing.T) {
	config := &l3bfb.ModuleConfigT{Name: "mc0", Services: &l3bfb.ServiceListT{Members: []*l3bfb.ServiceBindingT{{Service: &l3bfb.ObjectRefT{Name: "vs0", Incarnation: []byte{1}}, MembershipRevision: []byte{3}}, {Service: &l3bfb.ObjectRefT{Name: "vs1", Incarnation: []byte{2, 2}}, MembershipRevision: []byte{3}}}}, Confirmed: &l3bfb.BindingListT{
		Members: []*l3bfb.ObjectRefT{
			{Name: "vs0", Incarnation: []byte{1}},
			{Name: "vs1", Incarnation: []byte{2, 2}},
		},
	}}
	body, err := l3bfb.EncodeModuleConfigExport(config)
	require.NoError(t, err)
	require.Equal(t, reference(t, moduleConfigExport), body)
	slices.Reverse(config.Confirmed.Members)
	other, err := l3bfb.EncodeModuleConfigExport(config)
	require.NoError(t, err)
	require.NotEqual(t, body, other)
	decoded, err := l3bfb.DecodeModuleConfigExport(other)
	require.NoError(t, err)
	require.Equal(t, config.Confirmed, decoded.UnPack().Confirmed)
}

// Test_ServiceExport_Reference verifies that membership stays outside the
// token-stable service snapshot.
func Test_ServiceExport_Reference(t *testing.T) {
	body, err := l3bfb.EncodeServiceState(&l3bfb.ServiceExportT{Name: "svc0", PolicyRef: &l3bfb.PolicyRefT{Source: "slb", Key: "svc0"}})
	require.NoError(t, err)
	require.Equal(t, reference(t, serviceExport), body)
}

// Test_ServiceExport_Name verifies that the public name domain applies
// identically on both sides of the snapshot.
func Test_ServiceExport_Name(t *testing.T) {
	for _, suffix := range []string{"A", "a", "."} {
		name := strings.Repeat("x", 254) + suffix
		body, err := l3bfb.EncodeServiceExport(name)
		require.NoError(t, err)
		read, err := l3bfb.DecodeServiceExport(body)
		require.NoError(t, err)
		require.Equal(t, name, read)
	}
	for _, invalid := range []string{"", "wrong name", strings.Repeat("a", 256), "svc/name", "svc\x00", "é"} {
		_, err := l3bfb.EncodeServiceExport(invalid)
		require.Error(t, err)
		body := pack(&l3bfb.SnapshotT{Body: &l3bfb.ExportT{
			Type: l3bfb.ExportServiceExport, Value: &l3bfb.ServiceExportT{Name: invalid},
		}})
		_, err = l3bfb.DecodeServiceExport(body)
		require.Error(t, err)
	}
}

// Test_Export_InvalidInput verifies that a snapshot cannot be read as a
// different object type or recovered from a partial root.
func Test_Export_InvalidInput(t *testing.T) {
	_, err := l3bfb.EncodeVirtualServiceExport(nil, 0, nil)
	require.Error(t, err)
	_, err = l3bfb.EncodeModuleConfigExport(nil)
	require.Error(t, err)
	for _, state := range []*l3bfb.AcceptedRealT{nil, {}, {Real: &l3bfb.RealRefT{Incarnation: []byte{1}}}} {
		_, err := l3bfb.EncodeVirtualServiceExport(validVirtualService(), 0, []*l3bfb.AcceptedRealT{state})
		require.Error(t, err)
	}
	body, err := l3bfb.EncodeServiceExport("main")
	require.NoError(t, err)
	_, err = l3bfb.DecodeVirtualServiceExport(body)
	require.Error(t, err)
	_, err = l3bfb.DecodeModuleConfigExport(body)
	require.Error(t, err)
	for _, bad := range [][]byte{nil, body[:4], body[:len(body)/2]} {
		_, err := l3bfb.DecodeServiceExport(bad)
		require.Error(t, err)
	}
}
