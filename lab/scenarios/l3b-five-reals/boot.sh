#!/usr/bin/env bash
set -euo pipefail
umask 077
mkdir -p /run/l3b
cd /run/l3b
# The lab runner combines stdout and stderr. Keep certificate diagnostics out of YAML.
exec 2>cert.log
# A restored guest can still have the snapshot date when we issue one-day certificates.
if [[ -r /sys/class/rtc/rtc0/since_epoch ]]; then
    rtc=$(cat /sys/class/rtc/rtc0/since_epoch)
    if (( rtc - $(date +%s) >= 86400 )); then
        date -u -s "@$rtc" >/dev/null
    fi
fi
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
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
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
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerWeight"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteService"
    - username: checker
      permissions:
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
        - "/modules.route.controlplane.routepb.v1.RouteService/*"
        - "/modules.unrdup.controlplane.unrduppb.v1.UnrdupService/*"
        - "/modules.forward.controlplane.forwardpb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainpb.v1.DevicePlainService/*"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/RetireVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListVirtualServices"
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
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
YAML
clock="CLOCK_BOOTTIME:$(cat /proc/sys/kernel/random/boot_id):$(readlink /proc/self/ns/time)"
sed "s/GUEST_CLOCK/$clock/g"
