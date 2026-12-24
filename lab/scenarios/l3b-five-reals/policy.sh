#!/usr/bin/env bash
set -euo pipefail
umask 077
cd /run/l3b
name=${1:?Service name}
cat > intent.yaml <<YAML
version: 1
parents: [{name: $name, policy_ref: {source: lab, key: http}}]
services: []
YAML
cat > rules.json <<'JSON'
{"complete":true,"policies":[{"policyRef":{"source":"lab","key":"http"},"revision":"1","rules":[{"kind":"RULE_KIND_L2","actions":[{"kind":"ACTION_KIND_PASS"}]}]}]}
JSON
/mnt/build/operators/l3b/yanet-l3b-adapter -source intent.yaml -output /run/l3b/services.yaml \
    -previous 0 -version 1 -sha256 "$(sha256sum intent.yaml | cut -d' ' -f1)"
for owner in l3b acl; do
    cat > "$owner.yaml" <<YAML
gateway:
  name: lab
  endpoint: 127.0.0.1:9443
  tls:
    ca_file: /run/l3b/ca.pem
    key_pairs:
      - type: file
        config: {cert_file: /run/l3b/$owner-operator.pem, key_file: /run/l3b/$owner-operator.key}
services: /run/l3b/services.yaml
interval: 250ms
timeout: 3s
YAML
done
cat >> l3b.yaml <<'YAML'
owner: 1
manage_parents: true
lease: 10s
grow_percent: 100
YAML
echo 'rules: /run/l3b/rules.json' >> acl.yaml
for owner in l3b acl; do
    nohup "/mnt/build/operators/$owner/yanet-$owner-operator" --config "/run/l3b/$owner.yaml" \
        </dev/null > "$owner.log" 2>&1 &
done
for attempt in {1..100}; do
    if /tmp/yanet/cli/yanet-cli-l3b v2 service get --name "$name" --format json 2>/dev/null |
        jq -e '.source=="lab" and .key=="http" and .revision=="1" and .policy_mode=="rules" and (.policy_token|length)>0' >/dev/null; then
        exit 0
    fi
    sleep .2
done
cat l3b.log acl.log >&2
exit 1
