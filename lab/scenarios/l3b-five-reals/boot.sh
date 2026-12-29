#!/usr/bin/env bash
set -euo pipefail
umask 077
mkdir -p /run/l3b
cd /run/l3b
install -m 700 /mnt/build/tests/functional/l3b-functional-guest guest
# The lab runner combines stdout and stderr. Keep certificate diagnostics out of YAML.
exec 2>cert.log
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj /CN=lab-ca -keyout ca.key -out ca.pem
for name in server checker l3b-operator acl-operator; do
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$name" \
        -keyout "$name.key" -out "$name.csr"
    openssl x509 -req -in "$name.csr" -CA ca.pem -CAkey ca.key -CAcreateserial -days 1 \
        -extfile <(echo 'subjectAltName=IP:127.0.0.1') -out "$name.pem"
done
rm ca.key
cat > identities.yaml <<'YAML'
identities:
  - username: l3b-operator
    groups: [observers]
  - username: acl-operator
    groups: [observers]
  - username: checker
    groups: [observers]
YAML
cat > permissions.yaml <<'YAML'
permissions:
  groups:
    - name: observers
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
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
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteService"
    - username: checker
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListRealServerStates"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/BatchUpdateRealServerState"
    - username: anonymous
      permissions:
        - "/controlplane.ynfb.v1.ReadinessService/*"
        - "/controlplane.ynfb.v1.Gateway/ListServices"
        - "/controlplane.ynfb.v1.CountersService/*"
        - "/controlplane.ynfb.v1.FunctionService/*"
        - "/controlplane.ynfb.v1.PipelineService/*"
        - "/modules.route.controlplane.routefb.v1.RouteService/*"
        - "/modules.unrdup.controlplane.unrdupfb.v1.UnrdupService/*"
        - "/modules.forward.controlplane.forwardfb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainfb.v1.DevicePlainService/*"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
YAML
if [[ ${1:-} == live ]]; then
    touch operator-mode
    sed -i '/^    - name: observers$/,+1 {
        /permissions:$/a\        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/BatchGetServicePolicies"
    }' permissions.yaml
    # Both operators use the guest loopback gateway.
    cat >> permissions.yaml <<'YAML'
        - "/controlplane.ynfb.v1.Gateway/Register"
        - "/operators.acl.operatorfb.v1.ACLInputService/SubmitL3BPolicies"
YAML
    for method in ListRealServerStates BatchUpdateRealServerState PrepareCreate \
        CreateVirtualService UpdateVirtualService RetireVirtualService DeleteVirtualService \
        CreateModuleConfig UpdateModuleConfig CreateService UpdateService DeleteService \
        BatchGetServicePolicies ApplyServicePolicy; do
        printf '        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/%s"\n' "$method" >> permissions.yaml
    done
    sed 's/session_default_slots: 65536/session_default_slots: 32768, admission_wait_ms: 1000/'
else
    cat
fi
