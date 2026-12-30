package functional

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
	"os"
	"strings"
	"testing"
	"time"
)

// l3bControlplaneConfig is the baseline control plane configuration with the
// L3B agent attached.
//
// The shared baseline leaves the agent out to keep its memory budget: with
// the L3B arena beside the default agents, the pool could no longer hold two
// agent sets, which a control-plane restart beside a running dataplane
// needs. The scenario restarts YANET with this configuration instead.
func l3bControlplaneConfig(t *testing.T) string {
	t.Helper()

	const agent = `  l3b:
    instance_id: 0
    memory_requirements: 8MB
    policy:
      create_permit_lifetime_ms: 90000
      list_max_records: 1234
      read_max_response_bytes: 4096
      session_timeouts: {tcp: 321, tcp_syn: 0, tcp_time_wait: 765}
`
	baseline := framework.DefaultControlplaneConfig()
	require.Equal(t, 1, strings.Count(baseline, "\nmodules:\n"), "the baseline template holds one modules section")
	require.NotContains(t, baseline, "  l3b:\n", "the baseline template attaches L3B itself: drop the attachment here")
	return strings.Replace(baseline, "\nmodules:\n", "\nmodules:\n"+agent, 1)
}

// l3bGatewayConfig sets the running guest's clock, installs certificates
// and access rules in its writable config mount, and returns the mTLS config.
func l3bGatewayConfig(t *testing.T, machine *framework.TestFramework) string {
	t.Helper()
	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	client := ca.IssueClient(t, "l3b-operator")
	acl := ca.IssueClient(t, "acl-operator")
	// The snapshot restores the guest wall clock before the fixture CA existed.
	_, err := machine.ExecuteCommand(fmt.Sprintf("date -u -s @%d", time.Now().Unix()))
	require.NoError(t, err)
	for name, path := range map[string]string{"ca.pem": ca.BundleFile(), "server.pem": server.CertFile, "server.key": server.KeyFile, "client.pem": client.CertFile, "client.key": client.KeyFile, "acl.pem": acl.CertFile, "acl.key": acl.KeyFile} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, machine.CreateConfigFile(name, string(data)))
	}
	require.NoError(t, machine.CreateConfigFile("identities.yaml", "identities:\n  - username: l3b-operator\n    groups: [observers]\n  - username: acl-operator\n    groups: [observers]\n"))
	require.NoError(t, machine.CreateConfigFile("permissions.yaml", `permissions:
  groups:
    - name: observers
      permissions:
        - "/controlplane.ynfb.v1.Gateway/ListServices"
        - "/modules.blackhole.controlplane.blackholefb.v1.BlackholeService/*"
        - "/modules.unrdup.controlplane.unrdupfb.v1.UnrdupService/*"
        - "/controlplane.ynfb.v1.CountersService/ByTags"
  users:
    - username: acl-operator
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ApplyServicePolicy"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
    - username: l3b-operator
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/PrepareCreate"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/RetireVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/BatchUpdateRealServerState"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListRealServerStates"
    - username: anonymous
      permissions:
        - "/controlplane.ynfb.v1.ReadinessService/*"
        - "/controlplane.ynfb.v1.Gateway/ListServices"
        - "/controlplane.ynfb.v1.CountersService/*"
        - "/controlplane.ynfb.v1.FunctionService/*"
        - "/controlplane.ynfb.v1.PipelineService/*"
        - "/modules.acl.controlplane.aclfb.v1.ACLService/UpdateConfig"
        - "/modules.route.controlplane.routefb.v1.RouteService/*"
        - "/modules.forward.controlplane.forwardfb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainfb.v1.DevicePlainService/*"
`))
	return strings.Replace(l3bControlplaneConfig(t), `    endpoint: "0.0.0.0:8080"
  auth:
    mode: disabled`, `    grpc:
      endpoint: "0.0.0.0:8080"
      tls:
        endpoint: "127.0.0.1:8443"
        key_pairs:
          - type: file
            config:
              cert_file: /mnt/config/server.pem
              key_file: /mnt/config/server.key
  auth:
    mode: enabled
    identity_providers:
      - type: file
        path: /mnt/config/identities.yaml
    permissions_path: /mnt/config/permissions.yaml
    authenticators:
      - type: x509
        config:
          ca_sources: [/mnt/config/ca.pem]`, 1)
}
