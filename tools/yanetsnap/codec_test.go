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
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	mirrorpb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorpb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// mirrorResponse returns the read of a ruleset that covers the forms a
// document takes: a declared enum, an enum number no build declares, a
// network and a range.
func mirrorResponse() *mirrorpb.ShowConfigResponse {
	return &mirrorpb.ShowConfigResponse{Name: "mirror0", Rules: []*mirrorpb.Rule{{
		Action: &mirrorpb.Action{Mode: mirrorpb.MirrorMode_OUT},
		Sources4: []*commonpb.IPv4Network{
			commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/8")),
		},
		VlanRanges: []*filterpb.VlanRange{{From: 6, To: 6}},
	}, {
		Action: &mirrorpb.Action{Mode: mirrorpb.MirrorMode(99)},
	}}}
}

// Test_Encode_DocumentForm verifies that a document spells a declared enum
// by its name, an enum number no build declares as the number, and a
// network as its text, with one member per line.
func Test_Encode_DocumentForm(t *testing.T) {
	document, err := yanetsnap.Encode(mirrorResponse())
	require.NoError(t, err)

	for _, fragment := range []string{
		"{\n  \"name\": \"mirror0\",\n  \"rules\": [",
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
	document, err := yanetsnap.EncodeCompact(mirrorResponse())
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
	messages := []proto.Message{mirrorResponse(), prefix}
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
	document, err := yanetsnap.Encode(&mirrorpb.UpdateConfigResponse{})
	require.NoError(t, err)
	require.Equal(t, "{}", strings.TrimSpace(string(document)))

	target := &mirrorpb.UpdateConfigResponse{}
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
		want      mirrorpb.MirrorMode
		wantError string
	}{
		{
			name:     "declared name",
			document: `{"rules": [{"action": {"mode": "IN"}}]}`,
			want:     mirrorpb.MirrorMode_IN,
		},
		{
			name:     "number",
			document: `{"rules": [{"action": {"mode": 2}}]}`,
			want:     mirrorpb.MirrorMode_OUT,
		},
		{
			name:     "number no build declares",
			document: `{"rules": [{"action": {"mode": 77}}]}`,
			want:     mirrorpb.MirrorMode(77),
		},
		{
			name:      "misspelled name",
			document:  `{"rules": [{"action": {"mode": "NOPE"}}]}`,
			wantError: `"NOPE" is not a value of`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &mirrorpb.ShowConfigResponse{}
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
	err := yanetsnap.Decode([]byte(`{"name": "mirror0", "rules": [{"nmae": "vlan100"}]}`), &mirrorpb.ShowConfigResponse{})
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
	snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})

	network := &commonpb.IPv4Network{
		Addr: &commonpb.IPv4Address{Addr: 0x0a010203},
		Mask: &commonpb.IPv4Address{Addr: 0xffffff00},
	}
	message := &mirrorpb.ShowConfigResponse{Name: "mirror0", Rules: []*mirrorpb.Rule{{Sources4: []*commonpb.IPv4Network{network}}}}
	require.NoError(t, writer.Capture(yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "mirror", Name: "mirror0", Path: "configs/mirror/mirror0.json",
	}, message))
	_, err = writer.Finish()
	require.NoError(t, err)

	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	stored := snapshot.ConfigResponse("mirror", "mirror0").(*mirrorpb.ShowConfigResponse).GetRules()[0].GetSources4()[0]
	require.Equal(t, uint32(0x0a010200), stored.GetAddr().GetAddr())
	require.Equal(t, uint32(0xffffff00), stored.GetMask().GetAddr())
}

// Test_Writer_Capture_RefusesWhatDoesNotEncode verifies that a message
// with no document is refused, leaves no file behind and is not recorded.
func Test_Writer_Capture_RefusesWhatDoesNotEncode(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)

	entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "mirror", Name: "mirror0", Path: "configs/mirror/mirror0.json"}
	message := &mirrorpb.ShowConfigResponse{Rules: []*mirrorpb.Rule{{Sources4: []*commonpb.IPv4Network{{}}}}}
	err = writer.Capture(entry, message)
	require.ErrorContains(t, err, "config mirror/mirror0: encode")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.Empty(t, manifest.Files)
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Test_Encode_KeepsASetEmptyMessage verifies that an explicitly present
// empty action survives JSON encoding and decoding.
func Test_Encode_KeepsASetEmptyMessage(t *testing.T) {
	message := &mirrorpb.Rule{Action: &mirrorpb.Action{}}

	document, err := yanetsnap.Encode(message)
	require.NoError(t, err)
	require.Equal(t, "{\n  \"action\": {}\n}", string(document))

	fresh := &mirrorpb.Rule{}
	require.NoError(t, yanetsnap.Decode(document, fresh))
	require.NotNil(t, fresh.GetAction())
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
				response := &mirrorpb.ShowConfigResponse{Name: "mirror0"}
				withUnknownField(t, response)
				return response
			},
		},
		{
			name: "inside a list",
			message: func(t *testing.T) proto.Message {
				rule := &mirrorpb.Rule{}
				withUnknownField(t, rule)
				return &mirrorpb.ShowConfigResponse{Name: "mirror0", Rules: []*mirrorpb.Rule{rule}}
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
				return &mirrorpb.ShowConfigResponse{
					Name:  "mirror0",
					Rules: []*mirrorpb.Rule{{Sources4: []*commonpb.IPv4Network{network}}},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "mirror", Name: "mirror0", Path: "configs/mirror/mirror0.json"}

			err = writer.Capture(entry, tc.message(t))

			require.ErrorContains(t, err, "config mirror/mirror0: encode: the document does not read back as the same message")
			manifest, err := writer.Finish()
			require.NoError(t, err)
			require.Empty(t, manifest.Files)
			_, err = os.Stat(filepath.Join(directory, entry.Path))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
