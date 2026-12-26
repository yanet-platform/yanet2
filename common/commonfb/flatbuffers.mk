FB_INPUTS := common/commonfb/flatc-version common/commonfb/flatbuffers.mk
FLATC_VERSION = $(file <common/commonfb/flatc-version)
COMMON_FB := common/commonfb/v1
YANET_BUILD_DIR ?= build
FB_BUILD_DIR ?= $(YANET_BUILD_DIR)/common
FB_REFLECTION := common/go/xflatbuffers/reflection
FB_DYNAMIC := common/go/xflatbuffers/dynamic
FB_MESSAGES := common/go/xflatbuffers/testdata/messages
FILTER_FB := common/filterfb/v1
ACL_FB := modules/acl/controlplane/aclfb/v1
YN_FB := controlplane/ynfb/v1
PLAIN_FB := devices/plain/controlplane/plainfb/v1
VLAN_FB := modules/vlan/controlplane/vlanfb/v1
VXLAN_FB := modules/vxlan/controlplane/vxlanfb/v1
TRAFGEN_FB := modules/trafgen/controlplane/trafgenfb/v1
BLACKHOLE_FB := modules/blackhole/controlplane/blackholefb/v1
DECAP_FB := modules/decap/controlplane/decapfb/v1
DSCP_FB := modules/dscp/controlplane/dscpfb/v1
FORWARD_FB := modules/forward/controlplane/forwardfb/v1
MIRROR_FB := modules/mirror/controlplane/mirrorfb/v1
NAT64_FB := modules/nat64/controlplane/nat64fb/v1
UNRDUP_FB := modules/unrdup/controlplane/unrdupfb/v1
FWSTATE_FB := modules/fwstate/controlplane/fwstatefb/v1
FWSTATEMAP_FB := objects/fwstate/controlplane/fwstatemapfb/v1
RING_FB := objects/ring/controlplane/ringfb/v1
PDUMP_FB := modules/pdump/controlplane/pdumpfb/v1
ROUTEMPLS_FB := modules/route-mpls/controlplane/routemplsfb/v1
ROUTE_FB := modules/route/controlplane/routefb/v1
L3B_V2_FB := modules/l3b/controlplane/l3bfb/v2
ROUTE_OPERATOR_FB := operators/route/operatorfb/v1
BIRD_ADAPTER_FB := operators/bird-adapter/adapterfb/v1
FB_SERVICES := $(addprefix $(YN_FB)/,auth counters device function gateway inspect logging memory pipeline) \
	$(PLAIN_FB)/plain \
	$(BLACKHOLE_FB)/blackhole modules/vlan/controlplane/vlanfb/v1/vlan \
	modules/trafgen/controlplane/trafgenfb/v1/trafgen \
	modules/vxlan/controlplane/vxlanfb/v1/vxlan $(DECAP_FB)/decap $(DSCP_FB)/dscp $(FORWARD_FB)/forward $(MIRROR_FB)/mirror \
	$(NAT64_FB)/nat64 $(UNRDUP_FB)/unrdup $(FWSTATEMAP_FB)/fwstatemap $(FWSTATE_FB)/fwstate \
	$(RING_FB)/ring $(PDUMP_FB)/pdump $(ROUTEMPLS_FB)/routempls $(ROUTE_FB)/route $(L3B_V2_FB)/l3b_v2 \
	$(ROUTE_OPERATOR_FB)/neighbour $(ROUTE_OPERATOR_FB)/operator $(ROUTE_OPERATOR_FB)/route \
	$(BIRD_ADAPTER_FB)/bird_import
FB_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix .bfbs,$(FB_SERVICES)))
METRICS_FB := common/metricsfb/v1
METRICS_SERVICES := controlplane/ynfb/v1 $(ACL_FB) $(FORWARD_FB) \
	$(FWSTATE_FB) $(ROUTE_FB) \
	operators/pipeline/operatorfb/v1 $(ROUTE_OPERATOR_FB)
METRICS_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix /metrics.bfbs,$(METRICS_SERVICES)))
METRICS_BINDINGS := $(addsuffix /metrics_rpc.fb.go,$(METRICS_SERVICES))
READINESS_FB := common/readinessfb/v1
READINESS_SERVICES := controlplane/ynfb/v1 operators/pipeline/operatorfb/v1 $(ROUTE_OPERATOR_FB)
READINESS_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix /readiness.bfbs,$(READINESS_SERVICES)))
READINESS_BINDINGS := $(addsuffix /readiness_rpc.fb.go,$(READINESS_SERVICES))
FB_WEB := $(FB_BUILD_DIR)/web
FBGEN := $(FB_BUILD_DIR)/fbgen
FBGEN_SOURCES := $(filter-out %_test.go,$(wildcard tools/fbgen/*.go)) $(FB_REFLECTION)/layout.go
FB_DEP_DIR := $(FB_BUILD_DIR)/deps

check-flatc:
	@test "$$(flatc --version)" = "flatc version $(FLATC_VERSION)" || \
		{ echo "ERROR: flatc $(FLATC_VERSION) is required" >&2; exit 1; }

# One scan per root schema serves both its Go source and its binary schema.
fb_inputs = $(1).fbs $(FB_DEP_DIR)/$(1).d

flatbuffers-go: $(COMMON_FB)/all.fb.go $(FB_MESSAGES)/messages.fb.go $(FB_MESSAGES)/verify.fb.go \
	$(FB_DYNAMIC)/verify.fb.go \
	$(FILTER_FB)/filter.fb.go $(ACL_FB)/transport.fb.go $(ACL_FB)/rule.fb.go $(ACL_FB)/acl.fb.go $(ACL_FB)/verify.fb.go \
	$(METRICS_FB)/metric.fb.go $(METRICS_FB)/verify.fb.go $(ACL_FB)/metrics_rules.fb.go $(METRICS_BINDINGS) \
	$(READINESS_FB)/readiness.fb.go $(READINESS_FB)/verify.fb.go $(READINESS_BINDINGS) \
	$(addsuffix .fb.go,$(FB_SERVICES)) $(addsuffix _rpc.fb.go,$(FB_SERVICES))

# Compile flatc output separately. Its union helpers include unused imports
# and type parameters, while handwritten web sources forbid both.
flatbuffers-ts: $(FB_BUILD_DIR)/messages.bfbs $(FB_BUILD_DIR)/acl.bfbs $(FB_BUILD_DIR)/$(DECAP_FB)/decap.bfbs \
	$(FB_BUILD_DIR)/$(FORWARD_FB)/forward.bfbs $(FB_BUILD_DIR)/$(FWSTATE_FB)/fwstate.bfbs $(FB_BUILD_DIR)/$(FWSTATEMAP_FB)/fwstatemap.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/inspect.bfbs $(FB_BUILD_DIR)/$(YN_FB)/counters.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/device.bfbs $(FB_BUILD_DIR)/$(RING_FB)/ring.bfbs $(FB_BUILD_DIR)/$(PDUMP_FB)/pdump.bfbs \
	$(FB_BUILD_DIR)/$(ROUTE_FB)/route.bfbs $(FB_BUILD_DIR)/$(ROUTE_OPERATOR_FB)/neighbour.bfbs \
	$(FB_BUILD_DIR)/$(ROUTE_OPERATOR_FB)/route.bfbs \
	$(FB_BUILD_DIR)/$(PLAIN_FB)/plain.bfbs $(FB_BUILD_DIR)/$(VLAN_FB)/vlan.bfbs \
	$(FB_BUILD_DIR)/$(VXLAN_FB)/vxlan.bfbs $(FB_BUILD_DIR)/$(TRAFGEN_FB)/trafgen.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/function.bfbs $(FB_BUILD_DIR)/$(YN_FB)/pipeline.bfbs $(FBGEN) | check-flatc
	flatc --ts --ts-omit-entrypoint -I . -o "$(FB_BUILD_DIR)/ts" $(FB_MESSAGES)/messages.fbs
	flatc --ts --gen-all -I . -o "$(FB_BUILD_DIR)/ts" $(ACL_FB)/acl.fbs $(FORWARD_FB)/forward.fbs
	flatc --ts --gen-all -I . -o "$(FB_BUILD_DIR)/ts" $(YN_FB)/web.fbs $(PLAIN_FB)/plain.fbs $(VLAN_FB)/vlan.fbs \
		$(VXLAN_FB)/vxlan.fbs $(TRAFGEN_FB)/trafgen.fbs $(DECAP_FB)/decap.fbs \
		$(FWSTATE_FB)/fwstate.fbs $(FWSTATEMAP_FB)/fwstatemap.fbs $(RING_FB)/ring.fbs $(PDUMP_FB)/pdump.fbs \
		$(ROUTE_FB)/route.fbs $(ROUTE_OPERATOR_FB)/web.fbs $(COMMON_FB)/all.fbs
	node_modules/.bin/tsc --target es2020 --module esnext --moduleResolution bundler --baseUrl node_modules \
		--strict --skipLibCheck --declaration --outDir "$(FB_WEB)" --rootDir "$(FB_BUILD_DIR)/ts" \
		"$(FB_BUILD_DIR)/ts/common/commonfb/v1.ts" "$(FB_BUILD_DIR)/ts/common/filterfb/v1.ts" \
		"$(FB_BUILD_DIR)/ts/modules/acl/controlplane/aclfb/v1.ts" "$(FB_BUILD_DIR)/ts/$(YN_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(PLAIN_FB).ts" "$(FB_BUILD_DIR)/ts/$(VLAN_FB).ts" "$(FB_BUILD_DIR)/ts/$(VXLAN_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(TRAFGEN_FB).ts" "$(FB_BUILD_DIR)/ts/$(DECAP_FB).ts" "$(FB_BUILD_DIR)/ts/$(FORWARD_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(FWSTATE_FB).ts" "$(FB_BUILD_DIR)/ts/$(FWSTATEMAP_FB).ts" "$(FB_BUILD_DIR)/ts/$(RING_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(PDUMP_FB).ts" "$(FB_BUILD_DIR)/ts/$(ROUTE_FB).ts" "$(FB_BUILD_DIR)/ts/$(ROUTE_OPERATOR_FB).ts" \
		"$(FB_BUILD_DIR)/ts/messages/v1/request.ts" "$(FB_BUILD_DIR)/ts/messages/v1/response.ts"
	"$(FBGEN)" -ts -out "$(FB_WEB)/messages.ts" "$<"
	"$(FBGEN)" -ts -out "$(FB_WEB)/acl.ts" "$(FB_BUILD_DIR)/acl.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/decap.ts" "$(FB_BUILD_DIR)/$(DECAP_FB)/decap.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/forward.ts" "$(FB_BUILD_DIR)/$(FORWARD_FB)/forward.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/fwstate.ts" "$(FB_BUILD_DIR)/$(FWSTATE_FB)/fwstate.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/fwstatemap.ts" "$(FB_BUILD_DIR)/$(FWSTATEMAP_FB)/fwstatemap.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/ring.ts" "$(FB_BUILD_DIR)/$(RING_FB)/ring.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/pdump.ts" "$(FB_BUILD_DIR)/$(PDUMP_FB)/pdump.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/route.ts" "$(FB_BUILD_DIR)/$(ROUTE_FB)/route.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/rib.ts" "$(FB_BUILD_DIR)/$(ROUTE_OPERATOR_FB)/route.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/neighbour.ts" "$(FB_BUILD_DIR)/$(ROUTE_OPERATOR_FB)/neighbour.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/inspect.ts" "$(FB_BUILD_DIR)/$(YN_FB)/inspect.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/counters.ts" "$(FB_BUILD_DIR)/$(YN_FB)/counters.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/device.ts" "$(FB_BUILD_DIR)/$(YN_FB)/device.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/plain.ts" "$(FB_BUILD_DIR)/$(PLAIN_FB)/plain.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/vlan.ts" "$(FB_BUILD_DIR)/$(VLAN_FB)/vlan.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/trafgen.ts" "$(FB_BUILD_DIR)/$(TRAFGEN_FB)/trafgen.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/vxlan.ts" "$(FB_BUILD_DIR)/$(VXLAN_FB)/vxlan.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/function.ts" "$(FB_BUILD_DIR)/$(YN_FB)/function.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/pipeline.ts" "$(FB_BUILD_DIR)/$(YN_FB)/pipeline.bfbs"
	$(MAKE) flatbuffers-ts-link

# tsconfig.json cannot read the build directory from the environment.
# CI also selects an existing client after restoring it from the cache.
flatbuffers-ts-link:
	@test -f "$(FB_WEB)/messages.ts" && \
		test -f "$(FB_WEB)/acl.ts" && \
		test -f "$(FB_WEB)/decap.ts" && \
		test -f "$(FB_WEB)/forward.ts" && \
		test -f "$(FB_WEB)/fwstate.ts" && \
		test -f "$(FB_WEB)/fwstatemap.ts" && \
		test -f "$(FB_WEB)/ring.ts" && \
		test -f "$(FB_WEB)/pdump.ts" && \
		test -f "$(FB_WEB)/route.ts" && \
		test -f "$(FB_WEB)/rib.ts" && \
		test -f "$(FB_WEB)/neighbour.ts" && \
		test -f "$(FB_WEB)/inspect.ts" && \
		test -f "$(FB_WEB)/counters.ts" && \
		test -f "$(FB_WEB)/device.ts" && \
		test -f "$(FB_WEB)/plain.ts" && \
		test -f "$(FB_WEB)/vlan.ts" && \
		test -f "$(FB_WEB)/trafgen.ts" && \
		test -f "$(FB_WEB)/vxlan.ts" && \
		test -f "$(FB_WEB)/function.ts" && \
		test -f "$(FB_WEB)/pipeline.ts"
	mkdir -p web/.cache
	ln -sfnT "$(abspath $(FB_WEB))" web/.cache/flatbuffers

test-flatbuffers: flatbuffers-go
	CGO_ENABLED=0 go test -count=1 ./common/go/xgrpc -run '^Test_FlatBuffers_' -args -rust-client

$(COMMON_FB)/all.fb.go: $(call fb_inputs,$(COMMON_FB)/all)
	flatc --go --gen-all --gen-onefile --gen-object-api --go-namespace commonfb \
		--filename-suffix .fb -o $(COMMON_FB) $(COMMON_FB)/all.fbs

%/common/all.bfbs: $(COMMON_FB)/all.fb.go
	flatc -b --schema --bfbs-builtins -o "$(@D)" $(COMMON_FB)/all.fbs

$(FB_BUILD_DIR)/reflection.bfbs: go.mod $(FB_INPUTS) | check-flatc
	@module=$$(go list -f '{{.Module.Dir}}' github.com/google/flatbuffers/go) && \
		flatc -b --schema --bfbs-builtins -o "$(FB_BUILD_DIR)" "$$module/reflection/reflection.fbs"

# Publish a complete executable even if Meson and Make build it concurrently.
$(FBGEN): $(FB_REFLECTION)/reflection.fb.go $(FBGEN_SOURCES) go.mod go.sum
	@tmp="$@.$$$$"; trap 'rm -f "$$tmp"' EXIT; \
		go build -buildvcs=false -o "$$tmp" ./tools/fbgen && mv "$$tmp" "$@"

$(FB_DYNAMIC)/verify.fb.go: $(FB_BUILD_DIR)/reflection.bfbs $(FBGEN)
	"$(FBGEN)" -verify-root -package dynamic -out $@ $<

# Read the compiler schema from the pinned Go dependency.
$(FB_REFLECTION)/reflection.fb.go: go.mod $(FB_INPUTS) | check-flatc
	@module=$$(go list -f '{{.Module.Dir}}' github.com/google/flatbuffers/go) && \
		flatc --go --gen-onefile --go-namespace reflection --filename-suffix .fb \
		-o $(FB_REFLECTION) "$$module/reflection/reflection.fbs"

$(FILTER_FB)/filter.fb.go: $(call fb_inputs,$(FILTER_FB)/filter)
	flatc --go --gen-all --gen-onefile --gen-object-api --go-namespace filterfb --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(ACL_FB)/rule.fb.go: $(call fb_inputs,$(ACL_FB)/rule)
$(ACL_FB)/transport.fb.go: $(call fb_inputs,$(ACL_FB)/transport)
$(ACL_FB)/acl.fb.go: $(call fb_inputs,$(ACL_FB)/acl)
$(ACL_FB)/transport.fb.go $(ACL_FB)/rule.fb.go $(ACL_FB)/acl.fb.go:
	flatc --go --gen-onefile --gen-object-api --go-namespace aclfb --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<
	@if [ "$@" = "$(ACL_FB)/acl.fb.go" ]; then sed -i '/^[[:space:]]*"strconv"$$/d' "$@"; fi

$(FB_BUILD_DIR)/acl.bfbs: $(call fb_inputs,$(ACL_FB)/acl)
	flatc -b --schema --bfbs-builtins -I . -o "$(FB_BUILD_DIR)" $<

$(ACL_FB)/verify.fb.go: $(FB_BUILD_DIR)/acl.bfbs $(FBGEN)
	"$(FBGEN)" -package aclfb -out $@ $<

$(addsuffix .fb.go,$(FB_SERVICES)): %.fb.go: $(call fb_inputs,%)
	flatc --go --gen-onefile --gen-object-api --go-namespace $(notdir $(abspath $(@D)/..)) \
		--filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(FB_SCHEMAS): $(FB_BUILD_DIR)/%.bfbs: $(call fb_inputs,%)
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

$(addsuffix _rpc.fb.go,$(FB_SERVICES)): %_rpc.fb.go: $(FB_BUILD_DIR)/%.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(abspath $(@D)/..)) -out $@ $<

$(METRICS_FB)/metric.fb.go: $(call fb_inputs,$(METRICS_FB)/metric)
	flatc --go --gen-onefile --go-namespace metricsfb --filename-suffix .fb -o $(@D) $<

$(ACL_FB)/metrics_rules.fb.go: $(call fb_inputs,$(ACL_FB)/metrics_rules)
	flatc --go --gen-onefile --go-namespace aclfb --filename-suffix .fb -I . -o $(@D) $<

# Keep equally named schemas from different owners in separate directories.
$(METRICS_SCHEMAS): $(FB_BUILD_DIR)/%/metrics.bfbs: $(call fb_inputs,%/metrics)
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

# Both gateway methods use only the shared request and response.
$(METRICS_FB)/verify.fb.go: $(FB_BUILD_DIR)/controlplane/ynfb/v1/metrics.bfbs $(FBGEN)
	"$(FBGEN)" -roots-only -shared $(METRICS_FB) -package metricsfb -out $@ $<

$(METRICS_BINDINGS): %/metrics_rpc.fb.go: $(FB_BUILD_DIR)/%/metrics.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(patsubst %/v1,%,$*)) -shared $(METRICS_FB) -out $@ $<

$(READINESS_FB)/readiness.fb.go: $(call fb_inputs,$(READINESS_FB)/readiness)
	flatc --go --gen-onefile --gen-object-api --go-namespace readinessfb --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(READINESS_SCHEMAS): $(FB_BUILD_DIR)/%/readiness.bfbs: $(call fb_inputs,%/readiness)
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

$(READINESS_FB)/verify.fb.go: $(FB_BUILD_DIR)/controlplane/ynfb/v1/readiness.bfbs $(FBGEN)
	"$(FBGEN)" -roots-only -shared $(READINESS_FB) -package readinessfb -out $@ $<

$(READINESS_BINDINGS): %/readiness_rpc.fb.go: $(FB_BUILD_DIR)/%/readiness.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(patsubst %/v1,%,$*)) -shared $(READINESS_FB) -out $@ $<

$(FB_MESSAGES)/messages.fb.go: $(call fb_inputs,$(FB_MESSAGES)/messages)
	flatc --go --gen-onefile --go-namespace messages --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(FB_MESSAGES) $<

$(FB_BUILD_DIR)/messages.bfbs: $(call fb_inputs,$(FB_MESSAGES)/messages)
	flatc -b --schema --bfbs-builtins -I . -o "$(FB_BUILD_DIR)" $<

$(FB_MESSAGES)/verify.fb.go: $(FB_BUILD_DIR)/messages.bfbs $(FBGEN)
	"$(FBGEN)" -package messages -out $@ $<

# The C++ backend resolves nested includes with -M without writing headers.
#
# Read the previous scan only when Make requests this schema. Including
# depfiles as makefiles would run flatc even for unrelated goals.
fb_imports = $(filter %.fbs,$(file <$@))
.SECONDEXPANSION:
$(FB_DEP_DIR)/%.d: %.fbs $(FB_INPUTS) $$(fb_imports) | check-flatc
	@mkdir -p "$(@D)"
	@tmp="$@.$$$$"; trap 'rm -f "$$tmp"' EXIT; \
		flatc -M --cpp -I . "$<" > "$$tmp" && mv "$$tmp" "$@"

# A deleted import can still appear in the previous scan. Let flatc
# diagnose the missing file if the current schema still includes it.
%.fbs: ;
