package unrdup_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// fakeHandle represents a publication that can always be released.
type fakeHandle struct{}

func (m *fakeHandle) Free() error { return nil }

// fakeBackend records the last publication and can refuse its replacement.
type fakeBackend struct {
	calls  int
	config *unrdupconfig.Config
	err    error
}

func (m *fakeBackend) Update(name string, config *unrdupconfig.Config) (crud.Handle, error) {
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	m.config = config
	return &fakeHandle{}, nil
}

func (m *fakeBackend) Delete(name string) error {
	if m.config == nil {
		return cpconfig.ErrNotFound
	}
	m.config = nil
	return nil
}

// address retains the input family, including mapped IPv4.
func address(text string) *commonfb.IPAddressT {
	return commonfb.NewIPAddressFromAddr(netip.MustParseAddr(text))
}

// validConfig has both source families and two transports on one port.
func validConfig() *unrdupfb.ConfigT {
	return &unrdupfb.ConfigT{
		SourceV4: commonfb.NewIPv4Network(xnetip.MustParseNetwork4("10.0.0.0/24")),
		SourceV6: commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8:a::/96")),
		Services: []*unrdupfb.ServiceT{{
			Vip:   address("192.0.2.1"),
			Peers: []*commonfb.IPAddressT{address("10.0.0.10"), address("2001:db8:b::11")},
			Endpoints: []*unrdupfb.EndpointT{
				{Port: 443, Protocol: unrdupfb.ProtocolPROTOCOL_TCP},
				{Port: 443, Protocol: unrdupfb.ProtocolPROTOCOL_UDP},
			},
		}},
	}
}

// showConfig reads the published state through the response codec.
func showConfig(t *testing.T, service *unrdup.UnrdupService) *unrdupfb.ConfigT {
	t.Helper()
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(unrdupfb.NewShowConfigRequest("unrdup0")))
	require.NoError(t, err)
	shown := fbtest.Receive(response)
	require.Equal(t, "unrdup0", string(shown.Name()))
	return shown.Config(nil).UnPack()
}

// Test_UnrdupService_Normalization verifies that reads and the classifier
// see the same networks and unmap both VIPs and peers without reordering.
func Test_UnrdupService_Normalization(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)
	config := validConfig()
	config.SourceV4.Addr.Addr++
	config.SourceV6.Addr.Lo++
	config.Services[0].Vip = address("::ffff:192.0.2.1")
	config.Services[0].Peers[0] = address("::ffff:10.0.0.10")
	response, err := service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", config)))
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(response))
	require.Equal(t, xnetip.MustParseNetwork4("10.0.0.0/24"), backend.config.SourceV4)
	require.Equal(t, xnetip.MustParseNetwork6("2001:db8:a::/96"), backend.config.SourceV6)
	require.Equal(t, []unrdupconfig.Service{{
		VIP:       netip.MustParseAddr("192.0.2.1"),
		Peers:     []netip.Addr{netip.MustParseAddr("10.0.0.10"), netip.MustParseAddr("2001:db8:b::11")},
		Endpoints: []unrdupconfig.Endpoint{{Port: 443, Proto: unix.IPPROTO_TCP}, {Port: 443, Proto: unix.IPPROTO_UDP}},
	}}, backend.config.Services)
	require.Equal(t, validConfig(), showConfig(t, service))
}

// Test_UnrdupService_EmptyReplacement verifies that an empty configuration
// clears all services and sources while a missing configuration is refused.
func Test_UnrdupService_EmptyReplacement(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)
	config := validConfig()
	config.SourceV6 = nil
	config.Services[0].Peers = config.Services[0].Peers[:1]
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", config)))
	require.NoError(t, err)
	require.Equal(t, config, showConfig(t, service))

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", nil)))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, config, showConfig(t, service))

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", &unrdupfb.ConfigT{})))
	require.NoError(t, err)
	require.Equal(t, 2, backend.calls)
	require.Empty(t, backend.config.Services)
	empty := showConfig(t, service)
	require.Nil(t, empty.SourceV4)
	require.Nil(t, empty.SourceV6)
	require.Empty(t, empty.Services)
}

// Test_UnrdupService_RefusedReplacement verifies that invalid input never
// reaches the backend and failed publication leaves the previous read intact.
func Test_UnrdupService_RefusedReplacement(t *testing.T) {
	backend := &fakeBackend{}
	service := unrdup.NewUnrdupService(backend)
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", validConfig())))
	require.NoError(t, err)
	invalid := validConfig()
	invalid.Services[0].Endpoints[1].Port = 65536
	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", invalid)))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "endpoints[1]: port")
	require.Equal(t, 1, backend.calls)
	require.Equal(t, validConfig(), showConfig(t, service))

	backend.err = shmalloc.ErrNoMemory
	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", &unrdupfb.ConfigT{})))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, validConfig(), showConfig(t, service))
}

// Test_UnrdupService_ListAndDelete verifies that the name is visible only
// between publication and deletion. Missing reads and deletes return NotFound.
func Test_UnrdupService_ListAndDelete(t *testing.T) {
	service := unrdup.NewUnrdupService(&fakeBackend{})
	request := fbtest.Receive(unrdupfb.NewListConfigsRequest())
	list, err := service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(unrdupfb.NewUpdateConfigRequest("unrdup0", validConfig())))
	require.NoError(t, err)
	list, err = service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, []string{"unrdup0"}, fbtest.Receive(list).UnPack().Configs)

	remove := fbtest.Receive(unrdupfb.NewDeleteConfigRequest("unrdup0"))
	deleted, err := service.DeleteConfig(t.Context(), remove)
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(deleted))
	list, err = service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.ShowConfig(t.Context(), fbtest.Receive(unrdupfb.NewShowConfigRequest("unrdup0")))
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.NotFound, status.Code(err))
}
