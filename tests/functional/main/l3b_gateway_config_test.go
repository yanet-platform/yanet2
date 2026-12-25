package functional

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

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
        - "/controlplane.ynpb.v1.Gateway/ListServices"
        - "/modules.blackhole.controlplane.blackholepb.v1.BlackholeService/*"
        - "/modules.unrdup.controlplane.unrduppb.v1.UnrdupService/*"
        - "/controlplane.ynpb.v1.CountersService/ByTags"
  users:
    - username: acl-operator
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ApplyServicePolicy"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
    - username: l3b-operator
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/PrepareCreate"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/RetireVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerWeight"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/OpenHealthStream"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/SubmitHealthView"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/SubmitHealthDelta"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/HeartbeatHealth"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetHealthOutcome"
    - username: anonymous
      permissions:
        - "/controlplane.ynpb.v1.ReadinessService/*"
        - "/controlplane.ynpb.v1.Gateway/ListServices"
        - "/controlplane.ynpb.v1.CountersService/*"
        - "/controlplane.ynpb.v1.FunctionService/*"
        - "/controlplane.ynpb.v1.PipelineService/*"
        - "/modules.acl.controlplane.aclpb.v1.ACLService/*"
        - "/modules.route.controlplane.routepb.v1.RouteService/*"
        - "/modules.forward.controlplane.forwardpb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainpb.v1.DevicePlainService/*"
`))
	return strings.Replace(l3bControlplaneConfig(t, 90000, 321), `    endpoint: "0.0.0.0:8080"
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
