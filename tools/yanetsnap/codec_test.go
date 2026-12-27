package yanetsnap_test

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// routesResponse covers a prefix, a preference and known and unknown
// route sources in one document.
func routesResponse() *operatorpb.ShowRoutesResponse {
	return &operatorpb.ShowRoutesResponse{Routes: []*operatorpb.Route{
		{
			Prefix: &commonpb.IPPrefix{Prefix: &commonpb.IPPrefix_V4{V4: &commonpb.IPv4Prefix{
				Addr: &commonpb.IPv4Address{Addr: 0x0a000000}, PrefixLen: 8,
			}}},
			Source: operatorpb.RouteSourceID_ROUTE_SOURCE_ID_STATIC, Pref: 6,
		},
		{Source: operatorpb.RouteSourceID(99)},
	}}
}

// Test_Encode_DocumentForm verifies that a document spells a declared enum
// by its name, an enum number no build declares as the number, and a
// network as its text, with one member per line.
func Test_Encode_DocumentForm(t *testing.T) {
	document, err := yanetsnap.Encode(routesResponse())
	require.NoError(t, err)

	for _, fragment := range []string{
		"{\n  \"routes\": [",
		"\"source\": \"ROUTE_SOURCE_ID_STATIC\"",
		"\"source\": 99",
		"\"prefix\": \"10.0.0.0/8\"",
		"\"pref\": 6",
	} {
		require.Contains(t, string(document), fragment)
	}
	require.NotContains(t, string(document), "\"addr\"")
}

// Test_EncodeCompact_SingleLine verifies that the compact form holds the
// same members on one line.
func Test_EncodeCompact_SingleLine(t *testing.T) {
	document, err := yanetsnap.EncodeCompact(routesResponse())
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(document)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], `"source":"ROUTE_SOURCE_ID_STATIC"`)
	require.Contains(t, lines[0], `"prefix":"10.0.0.0/8"`)
}

// Test_RoundTrip_Message verifies that a document reads back as the
// message it was written from, in both layouts, for a config and for a
// message that keeps its address family in a oneof.
func Test_RoundTrip_Message(t *testing.T) {
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.1.2.0/24"))
	require.NoError(t, err)
	messages := []proto.Message{routesResponse(), prefix}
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
	document, err := yanetsnap.Encode(&operatorpb.InsertRouteResponse{})
	require.NoError(t, err)
	require.Equal(t, "{}", strings.TrimSpace(string(document)))

	target := &operatorpb.InsertRouteResponse{}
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
		want      operatorpb.RouteSourceID
		wantError string
	}{
		{
			name:     "declared name",
			document: `{"source": "ROUTE_SOURCE_ID_STATIC"}`,
			want:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_STATIC,
		},
		{
			name:     "number",
			document: `{"source": 1}`,
			want:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_STATIC,
		},
		{
			name:     "number no build declares",
			document: `{"source": 77}`,
			want:     operatorpb.RouteSourceID(77),
		},
		{
			name:      "misspelled name",
			document:  `{"source": "NOPE"}`,
			wantError: `"NOPE" is not a value of`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &operatorpb.Route{}
			err := yanetsnap.Decode([]byte(tc.document), target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, target.GetSource())
		})
	}
}

// Test_Decode_UnknownMember verifies that a member the type does not
// declare fails the read and names its place in the document.
func Test_Decode_UnknownMember(t *testing.T) {
	err := yanetsnap.Decode([]byte(`{"routes": [{"nmae": "server"}]}`), &operatorpb.ShowRoutesResponse{})
	require.ErrorContains(t, err, `unknown object member name "nmae" within "/routes/0"`)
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

	prefix := &commonpb.IPv4Prefix{Addr: &commonpb.IPv4Address{Addr: 0x0a010203}, PrefixLen: 24}
	message := &operatorpb.ShowRoutesResponse{Routes: []*operatorpb.Route{{
		Prefix: &commonpb.IPPrefix{Prefix: &commonpb.IPPrefix_V4{V4: prefix}},
	}}}
	require.NoError(t, writer.Capture(yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "rib", Name: "main", Path: "configs/rib/main.json",
	}, message))
	_, err = writer.Finish()
	require.NoError(t, err)

	modules := yanetsnap.Modules{"rib": {NewRead: func() proto.Message { return &operatorpb.ShowRoutesResponse{} }}}
	snapshot, err := modules.Load(directory)
	require.NoError(t, err)
	stored := snapshot.ConfigResponse("rib", "main").(*operatorpb.ShowRoutesResponse).GetRoutes()[0].GetPrefix().GetV4()
	require.Equal(t, uint32(0x0a010200), stored.GetAddr().GetAddr())
	require.Equal(t, uint32(24), stored.GetPrefixLen())
}

// Test_Writer_Capture_RefusesWhatDoesNotEncode verifies that a message
// with no document is refused, leaves no file behind and is not recorded.
func Test_Writer_Capture_RefusesWhatDoesNotEncode(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)

	entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "rib", Name: "main", Path: "configs/rib/main.json"}
	message := &operatorpb.ShowRoutesResponse{Routes: []*operatorpb.Route{{Prefix: &commonpb.IPPrefix{}}}}
	err = writer.Capture(entry, message)
	require.ErrorContains(t, err, "config rib/main: encode")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.Empty(t, manifest.Files)
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Test_Encode_KeepsASetEmptyMessage verifies that an explicitly present
// empty route survives JSON encoding and decoding.
func Test_Encode_KeepsASetEmptyMessage(t *testing.T) {
	message := &operatorpb.MPLSRoute{Route: &operatorpb.Route{}}

	document, err := yanetsnap.Encode(message)
	require.NoError(t, err)
	require.Equal(t, "{\n  \"route\": {}\n}", string(document))

	fresh := &operatorpb.MPLSRoute{}
	require.NoError(t, yanetsnap.Decode(document, fresh))
	require.NotNil(t, fresh.GetRoute())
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
				response := &operatorpb.ShowRoutesResponse{}
				withUnknownField(t, response)
				return response
			},
		},
		{
			name: "inside a list",
			message: func(t *testing.T) proto.Message {
				rule := &operatorpb.Route{}
				withUnknownField(t, rule)
				return &operatorpb.ShowRoutesResponse{Routes: []*operatorpb.Route{rule}}
			},
		},
		{
			name: "inside a message that spells itself as text",
			message: func(t *testing.T) proto.Message {
				response := routesResponse()
				withUnknownField(t, response.Routes[0].Prefix)
				return response
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "rib", Name: "main", Path: "configs/rib/main.json"}

			err = writer.Capture(entry, tc.message(t))

			require.ErrorContains(t, err, "config rib/main: encode: the document does not read back as the same message")
			manifest, err := writer.Finish()
			require.NoError(t, err)
			require.Empty(t, manifest.Files)
			_, err = os.Stat(filepath.Join(directory, entry.Path))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
