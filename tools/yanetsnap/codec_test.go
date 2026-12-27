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
	"google.golang.org/protobuf/types/known/emptypb"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// statusPage includes both declared and unknown enum numbers.
func statusPage() *l3bpb.VsStatusPage {
	return &l3bpb.VsStatusPage{Reals: []*l3bpb.RealRuntime{
		{Health: l3bpb.Availability_AVAILABILITY_AVAILABLE, ConfiguredWeight: 6},
		{Health: l3bpb.Availability(99)},
	}}
}

// Test_Encode_DocumentForm verifies that known enums use their name and
// unknown ones keep their number, with one member per line.
func Test_Encode_DocumentForm(t *testing.T) {
	document, err := yanetsnap.Encode(statusPage())
	require.NoError(t, err)

	for _, fragment := range []string{
		"{\n  \"reals\": [",
		"\"health\": \"AVAILABILITY_AVAILABLE\"",
		"\"health\": 99",
		"\"configured_weight\": 6",
	} {
		require.Contains(t, string(document), fragment)
	}
}

// Test_EncodeCompact_SingleLine verifies that the compact form holds the
// same members on one line.
func Test_EncodeCompact_SingleLine(t *testing.T) {
	document, err := yanetsnap.EncodeCompact(statusPage())
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(document)), "\n")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], `"health":"AVAILABILITY_AVAILABLE"`)
	require.Contains(t, lines[0], `"configured_weight":6`)
}

// Test_RoundTrip_Message verifies that a document reads back as the
// message it was written from, in both layouts, for a config and for a
// message that keeps its address family in a oneof.
func Test_RoundTrip_Message(t *testing.T) {
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.1.2.0/24"))
	require.NoError(t, err)
	document, err := yanetsnap.EncodeCompact(prefix)
	require.NoError(t, err)
	require.Equal(t, `"10.1.2.0/24"`, string(document))
	messages := []proto.Message{statusPage(), prefix}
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
	document, err := yanetsnap.Encode(&emptypb.Empty{})
	require.NoError(t, err)
	require.Equal(t, "{}", strings.TrimSpace(string(document)))

	target := &emptypb.Empty{}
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
		want      l3bpb.Availability
		wantError string
	}{
		{
			name:     "declared name",
			document: `{"health": "AVAILABILITY_AVAILABLE"}`,
			want:     l3bpb.Availability_AVAILABILITY_AVAILABLE,
		},
		{
			name:     "number",
			document: `{"health": 1}`,
			want:     l3bpb.Availability_AVAILABILITY_AVAILABLE,
		},
		{
			name:     "number no build declares",
			document: `{"health": 77}`,
			want:     l3bpb.Availability(77),
		},
		{
			name:      "misspelled name",
			document:  `{"health": "NOPE"}`,
			wantError: `"NOPE" is not a value of`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &l3bpb.RealRuntime{}
			err := yanetsnap.Decode([]byte(tc.document), target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, target.GetHealth())
		})
	}
}

// Test_Decode_UnknownMember verifies that a member the type does not
// declare fails the read and names its place in the document.
func Test_Decode_UnknownMember(t *testing.T) {
	err := yanetsnap.Decode([]byte(`{"reals": [{"nmae": "server"}]}`), &l3bpb.VsStatusPage{})
	require.ErrorContains(t, err, `unknown object member name "nmae" within "/reals/0"`)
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
	message := &commonpb.IPPrefix{Prefix: &commonpb.IPPrefix_V4{V4: prefix}}
	require.NoError(t, writer.Capture(yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "rib", Name: "main", Path: "configs/rib/main.json",
	}, message))
	_, err = writer.Finish()
	require.NoError(t, err)

	modules := yanetsnap.Modules{"rib": {NewRead: func() proto.Message { return &commonpb.IPPrefix{} }}}
	snapshot, err := modules.Load(directory)
	require.NoError(t, err)
	stored := snapshot.ConfigResponse("rib", "main").(*commonpb.IPPrefix).GetV4()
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
	message := &commonpb.IPPrefix{}
	err = writer.Capture(entry, message)
	require.ErrorContains(t, err, "config rib/main: encode")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.Empty(t, manifest.Files)
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// Test_Encode_KeepsASetEmptyMessage verifies that an explicitly present
// empty real server reference survives JSON encoding and decoding.
func Test_Encode_KeepsASetEmptyMessage(t *testing.T) {
	message := &l3bpb.RealRuntime{Real: &l3bpb.RealRef{}}

	document, err := yanetsnap.Encode(message)
	require.NoError(t, err)
	require.Equal(t, "{\n  \"real\": {}\n}", string(document))

	fresh := &l3bpb.RealRuntime{}
	require.NoError(t, yanetsnap.Decode(document, fresh))
	require.NotNil(t, fresh.GetReal())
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
				response := &l3bpb.VsStatusPage{}
				withUnknownField(t, response)
				return response
			},
		},
		{
			name: "inside a list",
			message: func(t *testing.T) proto.Message {
				rule := &l3bpb.RealRuntime{}
				withUnknownField(t, rule)
				return &l3bpb.VsStatusPage{Reals: []*l3bpb.RealRuntime{rule}}
			},
		},
		{
			name: "inside a message that spells itself as text",
			message: func(t *testing.T) proto.Message {
				response, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.0.0.0/8"))
				require.NoError(t, err)
				withUnknownField(t, response)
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
