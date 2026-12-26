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
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	unrduppb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// unrdupResponse covers a network, a port, a declared protocol and an
// unknown protocol number in one document.
func unrdupResponse() *unrduppb.ShowConfigResponse {
	return &unrduppb.ShowConfigResponse{Name: "unrdup0", Config: &unrduppb.Config{
		SourceV4: commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/8")),
		Services: []*unrduppb.Service{{Endpoints: []*unrduppb.Endpoint{
			{Port: 6, Protocol: unrduppb.Protocol_PROTOCOL_UDP},
			{Protocol: unrduppb.Protocol(99)},
		}}},
	}}
}

// Test_Encode_DocumentForm verifies that a document spells a declared enum
// by its name, an enum number no build declares as the number, and a
// network as its text, with one member per line.
func Test_Encode_DocumentForm(t *testing.T) {
	document, err := yanetsnap.Encode(unrdupResponse())
	require.NoError(t, err)

	for _, fragment := range []string{
		"{\n  \"name\": \"unrdup0\",\n  \"config\": {",
		"\"protocol\": \"PROTOCOL_UDP\"",
		"\"protocol\": 99",
		"\"source_v4\": \"10.0.0.0/8\"",
		"\"port\": 6",
	} {
		require.Contains(t, string(document), fragment)
	}
	require.NotContains(t, string(document), "\"addr\"")
}

// Test_EncodeCompact_SingleLine verifies that the compact form holds the
// same members on one line.
func Test_EncodeCompact_SingleLine(t *testing.T) {
	document, err := yanetsnap.EncodeCompact(unrdupResponse())
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(document)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], `"protocol":"PROTOCOL_UDP"`)
	require.Contains(t, lines[0], `"source_v4":"10.0.0.0/8"`)
}

// Test_RoundTrip_Message verifies that a document reads back as the
// message it was written from, in both layouts, for a config and for a
// message that keeps its address family in a oneof.
func Test_RoundTrip_Message(t *testing.T) {
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.1.2.0/24"))
	require.NoError(t, err)
	messages := []proto.Message{unrdupResponse(), prefix}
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
	document, err := yanetsnap.Encode(&unrduppb.UpdateConfigResponse{})
	require.NoError(t, err)
	require.Equal(t, "{}", strings.TrimSpace(string(document)))

	target := &unrduppb.UpdateConfigResponse{}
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
		want      unrduppb.Protocol
		wantError string
	}{
		{
			name:     "declared name",
			document: `{"protocol": "PROTOCOL_TCP"}`,
			want:     unrduppb.Protocol_PROTOCOL_TCP,
		},
		{
			name:     "number",
			document: `{"protocol": 2}`,
			want:     unrduppb.Protocol_PROTOCOL_UDP,
		},
		{
			name:     "number no build declares",
			document: `{"protocol": 77}`,
			want:     unrduppb.Protocol(77),
		},
		{
			name:      "misspelled name",
			document:  `{"protocol": "NOPE"}`,
			wantError: `"NOPE" is not a value of`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &unrduppb.Endpoint{}
			err := yanetsnap.Decode([]byte(tc.document), target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, target.GetProtocol())
		})
	}
}

// Test_Decode_UnknownMember verifies that a member the type does not
// declare fails the read and names its place in the document.
func Test_Decode_UnknownMember(t *testing.T) {
	err := yanetsnap.Decode([]byte(`{"name": "unrdup0", "config": {"services": [{"nmae": "server"}]}}`), &unrduppb.ShowConfigResponse{})
	require.ErrorContains(t, err, `unknown object member name "nmae" within "/config/services/0"`)
}

// Test_Writer_Capture_StoresNormalizedNetwork verifies that a network the
// gateway holds with host bits is stored masked, as its text spells it,
// and reads back masked from the snapshot.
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
	message := &unrduppb.ShowConfigResponse{Name: "unrdup0", Config: &unrduppb.Config{SourceV4: network}}
	require.NoError(t, writer.Capture(yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "unrdup", Name: "unrdup0", Path: "configs/unrdup/unrdup0.json",
	}, message))
	_, err = writer.Finish()
	require.NoError(t, err)

	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	stored := snapshot.ConfigResponse("unrdup", "unrdup0").(*unrduppb.ShowConfigResponse).GetConfig().GetSourceV4()
	require.Equal(t, uint32(0x0a010200), stored.GetAddr().GetAddr())
	require.Equal(t, uint32(0xffffff00), stored.GetMask().GetAddr())
}

// Test_Writer_Capture_RefusesWhatDoesNotEncode verifies that a message
// with no document is refused, leaves no file behind and is not recorded.
func Test_Writer_Capture_RefusesWhatDoesNotEncode(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)

	entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "unrdup", Name: "unrdup0", Path: "configs/unrdup/unrdup0.json"}
	message := &unrduppb.ShowConfigResponse{Config: &unrduppb.Config{SourceV4: &commonpb.IPv4Network{}}}
	err = writer.Capture(entry, message)
	require.ErrorContains(t, err, "config unrdup/unrdup0: encode")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.Empty(t, manifest.Files)
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Test_Encode_KeepsASetEmptyMessage verifies that an explicitly present
// empty config survives JSON encoding and decoding.
func Test_Encode_KeepsASetEmptyMessage(t *testing.T) {
	message := &unrduppb.ShowConfigResponse{Config: &unrduppb.Config{}}

	document, err := yanetsnap.Encode(message)
	require.NoError(t, err)
	require.Equal(t, "{\n  \"config\": {}\n}", string(document))

	fresh := &unrduppb.ShowConfigResponse{}
	require.NoError(t, yanetsnap.Decode(document, fresh))
	require.NotNil(t, fresh.GetConfig())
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
				response := &unrduppb.ShowConfigResponse{Name: "unrdup0"}
				withUnknownField(t, response)
				return response
			},
		},
		{
			name: "inside a list",
			message: func(t *testing.T) proto.Message {
				service := &unrduppb.Service{}
				withUnknownField(t, service)
				return &unrduppb.ShowConfigResponse{Name: "unrdup0", Config: &unrduppb.Config{Services: []*unrduppb.Service{service}}}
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
				return &unrduppb.ShowConfigResponse{
					Name:   "unrdup0",
					Config: &unrduppb.Config{SourceV4: network},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "unrdup", Name: "unrdup0", Path: "configs/unrdup/unrdup0.json"}

			err = writer.Capture(entry, tc.message(t))

			require.ErrorContains(t, err, "config unrdup/unrdup0: encode: the document does not read back as the same message")
			manifest, err := writer.Finish()
			require.NoError(t, err)
			require.Empty(t, manifest.Files)
			_, err = os.Stat(filepath.Join(directory, entry.Path))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
