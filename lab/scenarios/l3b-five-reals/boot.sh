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
for name in server checker; do
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$name" \
        -keyout "$name.key" -out "$name.csr"
    openssl x509 -req -in "$name.csr" -CA ca.pem -CAkey ca.key -CAcreateserial -days 1 \
        -extfile <(echo 'subjectAltName=IP:127.0.0.1') -out "$name.pem"
done
rm ca.key
cat > identities.yaml <<'YAML'
identities:
  - username: checker
    groups: [observers]
YAML
cat > permissions.yaml <<'YAML'
permissions:
  groups:
    - name: observers
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/*"
  users:
    - username: anonymous
      permissions:
        - "/controlplane.ynpb.v1.ReadinessService/*"
        - "/controlplane.ynpb.v1.Gateway/ListServices"
        - "/controlplane.ynpb.v1.CountersService/*"
        - "/controlplane.ynpb.v1.FunctionService/*"
        - "/controlplane.ynpb.v1.PipelineService/*"
        - "/modules.route.controlplane.routepb.v1.RouteService/*"
        - "/modules.forward.controlplane.forwardpb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainpb.v1.DevicePlainService/*"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/*"
YAML
clock="CLOCK_BOOTTIME:$(cat /proc/sys/kernel/random/boot_id):$(readlink /proc/self/ns/time)"
sed "s/GUEST_CLOCK/$clock/g"
