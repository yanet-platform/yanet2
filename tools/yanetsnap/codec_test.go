package yanetsnap_test

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// forwardResponse returns the read of a ruleset that covers the forms a
// document takes: a declared enum, an enum number no build declares, a
// network and a range.
func forwardResponse() *forwardpb.ShowConfigResponse {
	return &forwardpb.ShowConfigResponse{Name: "forward0", Rules: []*forwardpb.Rule{{
		Action: &forwardpb.Action{Mode: forwardpb.ForwardMode_OUT},
		Sources4: []*commonpb.IPv4Network{
			commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/8")),
		},
		VlanRanges: []*filterpb.VlanRange{{From: 6, To: 6}},
	}, {
		Action: &forwardpb.Action{Mode: forwardpb.ForwardMode(99)},
	}}}
}

// Test_Encode_DocumentForm verifies that a document spells a declared enum
// by its name, an enum number no build declares as the number, and a
// network as its text, with one member per line.
func Test_Encode_DocumentForm(t *testing.T) {
	document, err := yanetsnap.Encode(forwardResponse())
	require.NoError(t, err)

	for _, fragment := range []string{
		"{\n  \"name\": \"forward0\",\n  \"rules\": [",
		"\"mode\": \"OUT\"",
		"\"mode\": 99",
		"\"sources4\": [\n        \"10.0.0.0/8\"",
		"\"from\": 6",
	} {
		require.Contains(t, string(document), fragment)
	}
	require.NotContains(t, string(document), "\"addr\"")
}

// Test_EncodeCompact_SingleLine verifies that the compact form holds the
// same members on one line.
func Test_EncodeCompact_SingleLine(t *testing.T) {
	document, err := yanetsnap.EncodeCompact(forwardResponse())
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(document)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], `"mode":"OUT"`)
	require.Contains(t, lines[0], `"sources4":["10.0.0.0/8"]`)
}

// Test_RoundTrip_Message verifies that a document reads back as the
// message it was written from, in both layouts, for a ruleset and for a
// message that keeps its address family in a oneof.
func Test_RoundTrip_Message(t *testing.T) {
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.1.2.0/24"))
	require.NoError(t, err)
	messages := []proto.Message{forwardResponse(), prefix}
	for _, message := range messages {
		for _, encode := range []func(proto.Message) ([]byte, error){yanetsnap.Encode, yanetsnap.EncodeCompact} {
			document, err := encode(message)
			require.NoError(t, err)

			fresh := reflect.New(reflect.TypeOf(message).Elem()).Interface().(proto.Message)
			require.NoError(t, yanetsnap.Decode(document, fresh))
			require.True(t, proto.Equal(message, fresh), "%s", document)
		}
	}
}

// Test_RoundTrip_FieldlessMessage verifies that a message without fields,
// which the Go encoder and the decoder refuse, is an empty object both
// ways and takes no member.
func Test_RoundTrip_FieldlessMessage(t *testing.T) {
	document, err := yanetsnap.Encode(&forwardpb.UpdateConfigResponse{})
	require.NoError(t, err)
	require.Equal(t, "{}", strings.TrimSpace(string(document)))

	target := &forwardpb.UpdateConfigResponse{}
	require.NoError(t, yanetsnap.Decode([]byte(`{}`), target))
	require.ErrorContains(t, yanetsnap.Decode([]byte(`{"member": 1}`), target), "takes an empty object")
}

// Test_Decode_Enum verifies that an enum reads from its declared name and
// from a number, that a number no build declares survives, and that a
// misspelled name fails.
func Test_Decode_Enum(t *testing.T) {
	cases := []struct {
		name      string
		document  string
		want      forwardpb.ForwardMode
		wantError string
	}{
		{
			name:     "declared name",
			document: `{"rules": [{"action": {"mode": "IN"}}]}`,
			want:     forwardpb.ForwardMode_IN,
		},
		{
			name:     "number",
			document: `{"rules": [{"action": {"mode": 2}}]}`,
			want:     forwardpb.ForwardMode_OUT,
		},
		{
			name:     "number no build declares",
			document: `{"rules": [{"action": {"mode": 77}}]}`,
			want:     forwardpb.ForwardMode(77),
		},
		{
			name:      "misspelled name",
			document:  `{"rules": [{"action": {"mode": "NOPE"}}]}`,
			wantError: `"NOPE" is not a value of`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &forwardpb.ShowConfigResponse{}
			err := yanetsnap.Decode([]byte(tc.document), target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, target.GetRules()[0].GetAction().GetMode())
		})
	}
}

// Test_Decode_UnknownMember verifies that a member the type does not
// declare fails the read and names its place in the document.
func Test_Decode_UnknownMember(t *testing.T) {
	err := yanetsnap.Decode([]byte(`{"name": "forward0", "rules": [{"nmae": "vlan100"}]}`), &forwardpb.ShowConfigResponse{})
	require.ErrorContains(t, err, `unknown object member name "nmae" within "/rules/0"`)
}

// Test_Writer_Capture_StoresNormalizedNetwork verifies that a network the
// gateway holds with host bits is stored masked, as its text spells it,
// and reads back masked from the snapshot.
//
// The access control keeps a network as it was written, and the document
// of a network is its text, so the host bits cannot be spelled; the
// dataplane masks them the same way.
func Test_Writer_Capture_StoresNormalizedNetwork(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "snapshot")
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	// A snapshot is loaded by its instance description.
	require.NoError(t, writer.Capture(yanetsnap.Entry{Kind: yanetsnap.KindInstance, Path: "instance.json"},
		&ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{}}))

	network := &commonpb.IPv4Network{
		Addr: &commonpb.IPv4Address{Addr: 0x0a010203},
		Mask: &commonpb.IPv4Address{Addr: 0xffffff00},
	}
	message := &forwardpb.ShowConfigResponse{Name: "forward0", Rules: []*forwardpb.Rule{{Sources4: []*commonpb.IPv4Network{network}}}}
	require.NoError(t, writer.Capture(yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "forward", Name: "forward0", Path: "configs/forward/forward0.json",
	}, message))
	_, err = writer.Finish()
	require.NoError(t, err)

	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	stored := snapshot.ConfigResponse("forward", "forward0").(*forwardpb.ShowConfigResponse).GetRules()[0].GetSources4()[0]
	require.Equal(t, uint32(0x0a010200), stored.GetAddr().GetAddr())
	require.Equal(t, uint32(0xffffff00), stored.GetMask().GetAddr())
}

// Test_Writer_Capture_RefusesWhatDoesNotEncode verifies that a message
// with no document is refused, leaves no file behind and is not recorded.
func Test_Writer_Capture_RefusesWhatDoesNotEncode(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)

	entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "forward", Name: "forward0", Path: "configs/forward/forward0.json"}
	message := &forwardpb.ShowConfigResponse{Rules: []*forwardpb.Rule{{Sources4: []*commonpb.IPv4Network{{}}}}}
	err = writer.Capture(entry, message)
	require.ErrorContains(t, err, "config forward/forward0: encode")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.Empty(t, manifest.Files)
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Test_Encode_KeepsASetEmptyMessage verifies that a message which is set
// and empty, such as the device of a port that binds no pipeline, is
// written as an empty object and reads back as set: no device at all is
// another configuration.
func Test_Encode_KeepsASetEmptyMessage(t *testing.T) {
	message := &plainpb.ShowDevicePlainResponse{Device: &commonpb.Device{}}

	document, err := yanetsnap.Encode(message)
	require.NoError(t, err)
	require.Equal(t, "{\n  \"device\": {}\n}", string(document))

	fresh := &plainpb.ShowDevicePlainResponse{}
	require.NoError(t, yanetsnap.Decode(document, fresh))
	require.NotNil(t, fresh.GetDevice())
	require.True(t, proto.Equal(message, fresh))
}

// withUnknownField gives the message a field this build does not know, the
// way a read from a newer gateway brings one: field number 5000 as a
// varint holding the value one.
func withUnknownField(t *testing.T, message proto.Message) {
	t.Helper()

	wire, err := proto.Marshal(message)
	require.NoError(t, err)
	wire = append(wire, 0xc0, 0xb8, 0x02, 0x01)
	require.NoError(t, proto.Unmarshal(wire, message))
	require.NotEmpty(t, message.ProtoReflect().GetUnknown())
}

// Test_Writer_Capture_RefusesAFieldThisBuildDoesNotKnow verifies that a
// message holding a field this build does not know, at the top, inside a
// list or inside a message that spells itself as text, is refused and left
// unrecorded: its document would hold the rest and read back as another
// configuration.
func Test_Writer_Capture_RefusesAFieldThisBuildDoesNotKnow(t *testing.T) {
	cases := []struct {
		name    string
		message func(*testing.T) proto.Message
	}{
		{
			name: "at the top",
			message: func(t *testing.T) proto.Message {
				response := &forwardpb.ShowConfigResponse{Name: "forward0"}
				withUnknownField(t, response)
				return response
			},
		},
		{
			name: "inside a list",
			message: func(t *testing.T) proto.Message {
				rule := &forwardpb.Rule{}
				withUnknownField(t, rule)
				return &forwardpb.ShowConfigResponse{Name: "forward0", Rules: []*forwardpb.Rule{rule}}
			},
		},
		{
			name: "inside a message that spells itself as text",
			message: func(t *testing.T) proto.Message {
				network := &commonpb.IPv4Network{
					Addr: &commonpb.IPv4Address{Addr: 0x0a010200},
					Mask: &commonpb.IPv4Address{Addr: 0xffffff00},
				}
				withUnknownField(t, network)
				return &forwardpb.ShowConfigResponse{
					Name:  "forward0",
					Rules: []*forwardpb.Rule{{Sources4: []*commonpb.IPv4Network{network}}},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "forward", Name: "forward0", Path: "configs/forward/forward0.json"}

			err = writer.Capture(entry, tc.message(t))

			require.ErrorContains(t, err, "config forward/forward0: encode: the document does not read back as the same message")
			manifest, err := writer.Finish()
			require.NoError(t, err)
			require.Empty(t, manifest.Files)
			_, err = os.Stat(filepath.Join(directory, entry.Path))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
