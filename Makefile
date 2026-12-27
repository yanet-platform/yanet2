CARGO ?= cargo

# Compile database consumed by lint/clang-syntax.
COMPILE_DB ?= build/compile_commands.json
# The Go tests of the Rust SDK fixtures build only where the configured build/
# defines their targets (meson option sdk_rust_fixtures).
GO_FIXTURE_TAGS = $$(grep -qs '^build sdk-rust-fixtures:' build/build.ninja && echo -tags=sdk_rust_fixtures)

# The Go packages the test targets run.
#
# When empty, the plain suite runs every package but the VM suite, and the
# asan suite the packages whose tests start the dataplane helper. A job that
# tests part of the tree sets it, and the meson tests are left out.
GO_TEST_PACKAGES ?=

# Default PREFIX for debian packaging
PREFIX ?= /usr
BINDIR ?= $(PREFIX)/bin

TARGET_DIR ?= target
RELEASE_DIR := $(TARGET_DIR)/release

# Preserve literal inherited defaults; leave absent defaults to Go's environment.
ifneq ($(origin GOFLAGS), undefined)
override GOFLAGS := $(value GOFLAGS)
export GOFLAGS
endif

# Core CLI packages/binaries that live in cli workspace.
CLI_CORE_MODULES := \
	common \
	device-list \
	device-delete \
	inspect \
	pipeline \
	function \
	counters \
	gateway \
	ready \
	metrics

CLI_CORE_BINARIES := yanet-cli $(addprefix yanet-cli-,$(CLI_CORE_MODULES))

# Module CLI packages/binaries.
#
# These are modules that historically had modules/<module>/cli/Makefile.
# If a new module CLI appears, add its module name here.
CLI_MODULES := \
	acl \
	blackhole \
	decap \
	device-plain \
	device-vlan \
	device-vxlan \
	device-trafgen \
	dscp \
	fwstate \
	fwstatemap \
	mirror \
	l3b \
	route \
	route-mpls \
	forward \
	nat64 \
	pdump \
	ring \
	unrdup \
	operator-neighbour \
	operator-pipeline \
	operator-route

# Public module directories: the ones modules/meson.build names.
#
# Anything else under modules/ is a private, gitignored module (see
# modules/meson.build's extra_modules option).
PUBLIC_MODULES := $(shell sed -n "s/^[[:space:]\#]*subdir('\([^']*\)').*/\1/p" modules/meson.build)

# All directories under modules/, public and private alike.
MODULE_DIRS := $(notdir $(patsubst %/,%,$(wildcard modules/*/)))

# Private module directories not in the public whitelist.
EXTRA_MODULES := $(filter-out $(PUBLIC_MODULES),$(MODULE_DIRS))

# Private modules that ship a CLI crate.
EXTRA_CLI_MODULES := $(foreach m,$(EXTRA_MODULES),$(if $(wildcard modules/$(m)/cli/Cargo.toml),$(m)))

CLI_MODULES += $(EXTRA_CLI_MODULES)

EMPTY :=
SPACE := $(EMPTY) $(EMPTY)
COMMA := ,

# -Dextra_modules= flag for `meson setup`/`meson configure`, comma-joining
# the private module directories.
#
# Always emitted, even as a bare -Dextra_modules= on a clean public tree,
# so that reconfiguring an existing build dir clears the cached array once
# the last private module is removed.
EXTRA_MODULES_FLAG := -Dextra_modules=$(subst $(SPACE),$(COMMA),$(EXTRA_MODULES))

CLI_MODULE_BINARIES := $(addprefix yanet-cli-,$(CLI_MODULES))

# Everything we install for CLI.
#
# Use sort to avoid duplicate binaries because some module binaries are also
# present in CLI_CORE_BINARIES.
CLI_BINARIES := $(sort $(CLI_CORE_BINARIES) $(CLI_MODULE_BINARIES))

# Full paths to built release binaries.
CLI_RELEASE_BINARIES := $(addprefix $(RELEASE_DIR)/,$(CLI_BINARIES))

.PHONY: \
	all \
	setup \
	setup-debug \
	setup-asan \
	setup-asan-clang \
	build \
	dataplane \
	go-test-prepare \
	native-layout \
	native-nocgo \
	install \
	clean \
	go-cache-clean \
	proto-lint \
	proto-breaking \
	proto-go \
	check-flatc \
	flatbuffers-go \
	flatbuffers-ts \
	flatbuffers-ts-link \
	test-flatbuffers \
	lint-go \
	lint/clang-syntax \
	lint-commit \
	gate \
	hooks \
	test \
	test-only \
	test-asan \
	test-asan-only \
	test-tsan \
	test-functional \
	bench \
	bench-classify \
	classify-lookup-trees \
	test-classify-bench \
	fuzz \
	cli \
	cli-build \
	cli-install \
	cli-clean

# cli/% is a chained prerequisite of cli-install/%.
#
# Mark it precious so make does not treat its recipe output as a deletable
# intermediate file once cli-install/% depends on it.
.PRECIOUS: cli/%

all: build cli

proto-lint:
	@if command -v buf >/dev/null 2>&1; then \
		buf lint; \
	else \
		echo "WARN: 'buf' not found, skipping buf lint (install: https://buf.build/docs/installation)"; \
	fi
	go test ./lint/protobuf/cmd/protolint/
	go run ./lint/protobuf/cmd/protolint/ --exclude subprojects

proto-breaking:
	@if command -v buf >/dev/null 2>&1; then \
		buf breaking --against ".git#branch=main"; \
	else \
		echo "WARN: 'buf' not found, skipping buf breaking (install: https://buf.build/docs/installation)"; \
	fi

proto-go:
	@command -v protoc >/dev/null 2>&1 || { echo "ERROR: protoc not found (install protobuf-compiler)"; exit 1; }
	@command -v protoc-gen-go >/dev/null 2>&1 || { echo "ERROR: protoc-gen-go not found (go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11)"; exit 1; }
	@command -v protoc-gen-go-grpc >/dev/null 2>&1 || { echo "ERROR: protoc-gen-go-grpc not found (go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.1)"; exit 1; }
	@set -e; protos=$$(find . \
		\( -path './subprojects' -o -path './build*' -o -type d -name '.?*' \) -prune \
		-o -name '*.proto' -print \
		| sort); \
		test -n "$$protos"; \
		protoc --experimental_allow_proto3_optional -I . \
			--go_out=paths=source_relative:. \
			--go-grpc_out=paths=source_relative:. \
			$$protos

FLATC_VERSION = $(file <common/commonfb/flatc-version)
COMMON_FB := common/commonfb/v1
YANET_BUILD_DIR ?= build
FB_BUILD_DIR ?= $(YANET_BUILD_DIR)/common
FB_REFLECTION := common/go/xflatbuffers/reflection
FB_DYNAMIC := common/go/xflatbuffers/dynamic
FB_MESSAGES := common/go/xflatbuffers/testdata/messages
FB_MESSAGE_INPUTS := $(FB_MESSAGES)/messages.fbs $(COMMON_FB)/ipv4addr.fbs common/commonfb/flatc-version Makefile
FILTER_FB := common/filterfb/v1
ACL_FB := modules/acl/controlplane/aclfb/v1
FILTER_FB_INPUTS := $(FILTER_FB)/filter.fbs \
	$(COMMON_FB)/ipv4addr.fbs $(COMMON_FB)/ipv4network.fbs \
	$(COMMON_FB)/ipv6addr.fbs $(COMMON_FB)/ipv6network.fbs common/commonfb/flatc-version Makefile
ACL_FB_INPUTS := $(ACL_FB)/acl.fbs $(ACL_FB)/transport.fbs $(FILTER_FB_INPUTS)
YN_FB := controlplane/ynfb/v1
PLAIN_FB := devices/plain/controlplane/plainfb/v1
VLAN_FB := devices/vlan/controlplane/vlanfb/v1
VXLAN_FB := devices/vxlan/controlplane/vxlanfb/v1
TRAFGEN_FB := devices/trafgen/controlplane/trafgenfb/v1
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
FB_SERVICES := $(addprefix $(YN_FB)/,auth counters device function gateway inspect logging memory pipeline) \
	$(PLAIN_FB)/plain $(VLAN_FB)/vlan $(VXLAN_FB)/vxlan $(TRAFGEN_FB)/trafgen \
	$(BLACKHOLE_FB)/blackhole $(DECAP_FB)/decap $(DSCP_FB)/dscp $(FORWARD_FB)/forward $(MIRROR_FB)/mirror \
	$(NAT64_FB)/nat64 $(UNRDUP_FB)/unrdup $(FWSTATEMAP_FB)/fwstatemap $(FWSTATE_FB)/fwstate \
	$(RING_FB)/ring $(PDUMP_FB)/pdump
FB_INPUTS := common/commonfb/flatc-version Makefile
FB_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix .bfbs,$(FB_SERVICES)))
METRICS_FB := common/metricsfb/v1
METRICS_SERVICES := controlplane/ynfb/v1 $(ACL_FB) $(FORWARD_FB) \
	$(FWSTATE_FB) modules/route/controlplane/routefb/v1 \
	operators/pipeline/operatorfb/v1 operators/route/operatorfb/v1
METRICS_INPUTS := $(METRICS_FB)/metric.fbs common/commonfb/flatc-version Makefile
METRICS_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix /metrics.bfbs,$(METRICS_SERVICES)))
METRICS_BINDINGS := $(addsuffix /metrics_rpc.fb.go,$(METRICS_SERVICES))
READINESS_FB := common/readinessfb/v1
READINESS_SERVICES := controlplane/ynfb/v1 operators/pipeline/operatorfb/v1 operators/route/operatorfb/v1
READINESS_INPUTS := $(READINESS_FB)/readiness.fbs common/commonfb/flatc-version Makefile
READINESS_SCHEMAS := $(addprefix $(FB_BUILD_DIR)/,$(addsuffix /readiness.bfbs,$(READINESS_SERVICES)))
READINESS_BINDINGS := $(addsuffix /readiness_rpc.fb.go,$(READINESS_SERVICES))
FB_WEB := $(FB_BUILD_DIR)/web
FBGEN := $(FB_BUILD_DIR)/fbgen
FBGEN_SOURCES := $(filter-out %_test.go,$(wildcard tools/fbgen/*.go)) $(FB_REFLECTION)/layout.go

check-flatc:
	@test "$$(flatc --version)" = "flatc version $(FLATC_VERSION)" || \
		{ echo "ERROR: flatc $(FLATC_VERSION) is required" >&2; exit 1; }

flatbuffers-go: $(COMMON_FB)/all.fb.go $(FB_MESSAGES)/messages.fb.go $(FB_MESSAGES)/verify.fb.go \
	$(FB_DYNAMIC)/verify.fb.go \
	$(FILTER_FB)/filter.fb.go $(ACL_FB)/transport.fb.go $(ACL_FB)/acl.fb.go $(ACL_FB)/verify.fb.go \
	$(METRICS_FB)/metric.fb.go $(METRICS_FB)/verify.fb.go $(ACL_FB)/metrics_rules.fb.go $(METRICS_BINDINGS) \
	$(READINESS_FB)/readiness.fb.go $(READINESS_FB)/verify.fb.go $(READINESS_BINDINGS) \
	$(addsuffix .fb.go,$(FB_SERVICES)) $(addsuffix _rpc.fb.go,$(FB_SERVICES))

# Compile flatc output separately. Its union helpers include unused imports
# and type parameters, while handwritten web sources forbid both.
flatbuffers-ts: $(FB_BUILD_DIR)/messages.bfbs $(FB_BUILD_DIR)/acl.bfbs $(FB_BUILD_DIR)/$(DECAP_FB)/decap.bfbs \
	$(FB_BUILD_DIR)/$(FORWARD_FB)/forward.bfbs $(FB_BUILD_DIR)/$(FWSTATE_FB)/fwstate.bfbs $(FB_BUILD_DIR)/$(FWSTATEMAP_FB)/fwstatemap.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/inspect.bfbs $(FB_BUILD_DIR)/$(YN_FB)/counters.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/device.bfbs $(FB_BUILD_DIR)/$(RING_FB)/ring.bfbs $(FB_BUILD_DIR)/$(PDUMP_FB)/pdump.bfbs \
	$(FB_BUILD_DIR)/$(PLAIN_FB)/plain.bfbs $(FB_BUILD_DIR)/$(VLAN_FB)/vlan.bfbs \
	$(FB_BUILD_DIR)/$(VXLAN_FB)/vxlan.bfbs $(FB_BUILD_DIR)/$(TRAFGEN_FB)/trafgen.bfbs \
	$(FB_BUILD_DIR)/$(YN_FB)/function.bfbs $(FB_BUILD_DIR)/$(YN_FB)/pipeline.bfbs $(FBGEN) | check-flatc
	flatc --ts --ts-omit-entrypoint -I . -o "$(FB_BUILD_DIR)/ts" $(FB_MESSAGES)/messages.fbs
	flatc --ts --gen-all -I . -o "$(FB_BUILD_DIR)/ts" $(ACL_FB)/acl.fbs $(FORWARD_FB)/forward.fbs
	flatc --ts --gen-all -I . -o "$(FB_BUILD_DIR)/ts" $(YN_FB)/web.fbs $(PLAIN_FB)/plain.fbs $(VLAN_FB)/vlan.fbs \
		$(VXLAN_FB)/vxlan.fbs $(TRAFGEN_FB)/trafgen.fbs $(DECAP_FB)/decap.fbs \
		$(FWSTATE_FB)/fwstate.fbs $(FWSTATEMAP_FB)/fwstatemap.fbs $(RING_FB)/ring.fbs $(PDUMP_FB)/pdump.fbs $(COMMON_FB)/all.fbs
	node_modules/.bin/tsc --target es2020 --module esnext --moduleResolution bundler --baseUrl node_modules \
		--strict --skipLibCheck --declaration --outDir "$(FB_WEB)" --rootDir "$(FB_BUILD_DIR)/ts" \
		"$(FB_BUILD_DIR)/ts/common/commonfb/v1.ts" "$(FB_BUILD_DIR)/ts/common/filterfb/v1.ts" \
		"$(FB_BUILD_DIR)/ts/modules/acl/controlplane/aclfb/v1.ts" "$(FB_BUILD_DIR)/ts/$(YN_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(PLAIN_FB).ts" "$(FB_BUILD_DIR)/ts/$(VLAN_FB).ts" "$(FB_BUILD_DIR)/ts/$(VXLAN_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(TRAFGEN_FB).ts" "$(FB_BUILD_DIR)/ts/$(DECAP_FB).ts" "$(FB_BUILD_DIR)/ts/$(FORWARD_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(FWSTATE_FB).ts" "$(FB_BUILD_DIR)/ts/$(FWSTATEMAP_FB).ts" "$(FB_BUILD_DIR)/ts/$(RING_FB).ts" \
		"$(FB_BUILD_DIR)/ts/$(PDUMP_FB).ts" "$(FB_BUILD_DIR)/ts/messages/v1/request.ts" "$(FB_BUILD_DIR)/ts/messages/v1/response.ts"
	"$(FBGEN)" -ts -out "$(FB_WEB)/messages.ts" "$<"
	"$(FBGEN)" -ts -out "$(FB_WEB)/acl.ts" "$(FB_BUILD_DIR)/acl.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/decap.ts" "$(FB_BUILD_DIR)/$(DECAP_FB)/decap.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/forward.ts" "$(FB_BUILD_DIR)/$(FORWARD_FB)/forward.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/fwstate.ts" "$(FB_BUILD_DIR)/$(FWSTATE_FB)/fwstate.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/fwstatemap.ts" "$(FB_BUILD_DIR)/$(FWSTATEMAP_FB)/fwstatemap.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/ring.ts" "$(FB_BUILD_DIR)/$(RING_FB)/ring.bfbs"
	"$(FBGEN)" -ts -out "$(FB_WEB)/pdump.ts" "$(FB_BUILD_DIR)/$(PDUMP_FB)/pdump.bfbs"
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

# The directory changes when an included schema disappears from the wildcard.
$(COMMON_FB)/all.fb.go: $(wildcard $(COMMON_FB)/*.fbs) $(COMMON_FB) common/commonfb/flatc-version Makefile | check-flatc
	flatc --go --gen-all --gen-onefile --gen-object-api --go-namespace commonfb \
		--filename-suffix .fb -o $(COMMON_FB) $(COMMON_FB)/all.fbs

%/common/all.bfbs: $(COMMON_FB)/all.fb.go
	flatc -b --schema --bfbs-builtins -o "$*/common" $(COMMON_FB)/all.fbs

$(FB_BUILD_DIR)/reflection.bfbs: go.mod common/commonfb/flatc-version Makefile | check-flatc
	@module=$$(go list -f '{{.Module.Dir}}' github.com/google/flatbuffers/go) && \
		flatc -b --schema --bfbs-builtins -o "$(FB_BUILD_DIR)" "$$module/reflection/reflection.fbs"

# Compile the generator once for all service schemas.
$(FBGEN): $(FB_REFLECTION)/reflection.fb.go $(FBGEN_SOURCES) go.mod go.sum
	go build -buildvcs=false -o "$@" ./tools/fbgen

$(FB_DYNAMIC)/verify.fb.go: $(FB_BUILD_DIR)/reflection.bfbs $(FBGEN)
	"$(FBGEN)" -verify-root -package dynamic -out $@ $<

# Read the compiler schema from the pinned Go dependency.
$(FB_REFLECTION)/reflection.fb.go: go.mod common/commonfb/flatc-version Makefile | check-flatc
	@module=$$(go list -f '{{.Module.Dir}}' github.com/google/flatbuffers/go) && \
		flatc --go --gen-onefile --go-namespace reflection --filename-suffix .fb \
		-o $(FB_REFLECTION) "$$module/reflection/reflection.fbs"

$(FILTER_FB)/filter.fb.go: $(FILTER_FB)/filter.fbs common/commonfb/flatc-version Makefile | check-flatc
	flatc --go --gen-onefile --gen-object-api --go-namespace filterfb --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(ACL_FB)/transport.fb.go: $(ACL_FB)/transport.fbs common/commonfb/flatc-version Makefile | check-flatc
$(ACL_FB)/acl.fb.go: $(ACL_FB_INPUTS) | check-flatc
$(ACL_FB)/transport.fb.go $(ACL_FB)/acl.fb.go:
	flatc --go --gen-onefile --go-namespace aclfb --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(FB_BUILD_DIR)/acl.bfbs: $(ACL_FB_INPUTS) | check-flatc
	flatc -b --schema --bfbs-builtins -I . -o "$(FB_BUILD_DIR)" $<

$(ACL_FB)/verify.fb.go: $(FB_BUILD_DIR)/acl.bfbs $(FBGEN)
	"$(FBGEN)" -package aclfb -out $@ $<

$(DECAP_FB)/decap.fb.go $(FB_BUILD_DIR)/$(DECAP_FB)/decap.bfbs \
$(DSCP_FB)/dscp.fb.go $(FB_BUILD_DIR)/$(DSCP_FB)/dscp.bfbs: \
	$(COMMON_FB)/ipv4addr.fbs $(COMMON_FB)/ipv4prefix.fbs $(COMMON_FB)/ipv6addr.fbs $(COMMON_FB)/ipv6prefix.fbs
$(NAT64_FB)/nat64.fb.go $(FB_BUILD_DIR)/$(NAT64_FB)/nat64.bfbs: \
	$(COMMON_FB)/ipv4addr.fbs $(COMMON_FB)/ipv6addr.fbs $(COMMON_FB)/ipv6prefix.fbs
$(UNRDUP_FB)/unrdup.fb.go $(FB_BUILD_DIR)/$(UNRDUP_FB)/unrdup.bfbs: \
	$(COMMON_FB)/ipaddr.fbs $(COMMON_FB)/ipv4addr.fbs $(COMMON_FB)/ipv4network.fbs \
	$(COMMON_FB)/ipv6addr.fbs $(COMMON_FB)/ipv6network.fbs
$(FWSTATE_FB)/fwstate.fb.go $(FB_BUILD_DIR)/$(FWSTATE_FB)/fwstate.bfbs: $(COMMON_FB)/ipv6addr.fbs
$(FWSTATEMAP_FB)/fwstatemap.fb.go $(FB_BUILD_DIR)/$(FWSTATEMAP_FB)/fwstatemap.bfbs: $(COMMON_FB)/ipaddr.fbs
$(FORWARD_FB)/forward.fb.go $(FB_BUILD_DIR)/$(FORWARD_FB)/forward.bfbs \
$(MIRROR_FB)/mirror.fb.go $(FB_BUILD_DIR)/$(MIRROR_FB)/mirror.bfbs: $(FILTER_FB_INPUTS)
$(PLAIN_FB)/plain.fb.go $(FB_BUILD_DIR)/$(PLAIN_FB)/plain.bfbs: $(COMMON_FB)/target.fbs
$(VLAN_FB)/vlan.fb.go $(FB_BUILD_DIR)/$(VLAN_FB)/vlan.bfbs: $(COMMON_FB)/target.fbs
$(TRAFGEN_FB)/trafgen.fb.go $(FB_BUILD_DIR)/$(TRAFGEN_FB)/trafgen.bfbs: $(COMMON_FB)/target.fbs
$(YN_FB)/function.fb.go $(FB_BUILD_DIR)/$(YN_FB)/function.bfbs: $(COMMON_FB)/target.fbs
$(YN_FB)/pipeline.fb.go $(FB_BUILD_DIR)/$(YN_FB)/pipeline.bfbs: $(COMMON_FB)/target.fbs

$(addsuffix .fb.go,$(FB_SERVICES)): %.fb.go: %.fbs $(FB_INPUTS) | check-flatc
	flatc --go --gen-onefile --gen-object-api --go-namespace $(notdir $(@D:/v1=)) \
		--filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(@D) $<

$(FB_SCHEMAS): $(FB_BUILD_DIR)/%.bfbs: %.fbs $(FB_INPUTS) | check-flatc
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

$(addsuffix _rpc.fb.go,$(FB_SERVICES)): %_rpc.fb.go: $(FB_BUILD_DIR)/%.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(@D:/v1=)) -out $@ $<

$(METRICS_FB)/metric.fb.go: $(METRICS_INPUTS) | check-flatc
	flatc --go --gen-onefile --go-namespace metricsfb --filename-suffix .fb -o $(@D) $<

$(FB_BUILD_DIR)/$(ACL_FB)/metrics.bfbs: $(ACL_FB)/metrics_rules.fbs

$(ACL_FB)/metrics_rules.fb.go: $(ACL_FB)/metrics_rules.fbs common/commonfb/flatc-version Makefile | check-flatc
	flatc --go --gen-onefile --go-namespace aclfb --filename-suffix .fb -I . -o $(@D) $<

# Keep equally named schemas from different owners in separate directories.
$(METRICS_SCHEMAS): $(FB_BUILD_DIR)/%/metrics.bfbs: %/metrics.fbs $(METRICS_INPUTS) | check-flatc
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

# Both gateway methods use only the shared request and response.
$(METRICS_FB)/verify.fb.go: $(FB_BUILD_DIR)/controlplane/ynfb/v1/metrics.bfbs $(FBGEN)
	"$(FBGEN)" -roots-only -shared $(METRICS_FB) -package metricsfb -out $@ $<

$(METRICS_BINDINGS): %/metrics_rpc.fb.go: $(FB_BUILD_DIR)/%/metrics.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(patsubst %/v1,%,$*)) -shared $(METRICS_FB) -out $@ $<

$(READINESS_FB)/readiness.fb.go: $(READINESS_INPUTS) | check-flatc
	flatc --go --gen-onefile --gen-object-api --go-namespace readinessfb --filename-suffix .fb -o $(@D) $<

$(READINESS_SCHEMAS): $(FB_BUILD_DIR)/%/readiness.bfbs: %/readiness.fbs $(READINESS_INPUTS) | check-flatc
	flatc -b --schema --bfbs-builtins -I . -o "$(@D)" $<

$(READINESS_FB)/verify.fb.go: $(FB_BUILD_DIR)/controlplane/ynfb/v1/readiness.bfbs $(FBGEN)
	"$(FBGEN)" -roots-only -shared $(READINESS_FB) -package readinessfb -out $@ $<

$(READINESS_BINDINGS): %/readiness_rpc.fb.go: $(FB_BUILD_DIR)/%/readiness.bfbs $(FBGEN)
	"$(FBGEN)" -package $(notdir $(patsubst %/v1,%,$*)) -shared $(READINESS_FB) -out $@ $<

$(FB_MESSAGES)/messages.fb.go: $(FB_MESSAGE_INPUTS) | check-flatc
	flatc --go --gen-onefile --go-namespace messages --filename-suffix .fb \
		--go-module-name github.com/yanet-platform/yanet2 -I . -o $(FB_MESSAGES) $<

$(FB_BUILD_DIR)/messages.bfbs: $(FB_MESSAGE_INPUTS) | check-flatc
	flatc -b --schema --bfbs-builtins -I . -o "$(FB_BUILD_DIR)" $<

$(FB_MESSAGES)/verify.fb.go: $(FB_BUILD_DIR)/messages.bfbs $(FBGEN)
	"$(FBGEN)" -package messages -out $@ $<

lint-go:
	go test ./lint/style/cmd/stylelint/
	go run ./lint/style/cmd/stylelint/
	@if command -v golangci-lint >/dev/null 2>&1; then \
		$(MAKE) proto-go flatbuffers-go native-layout && \
		golangci-lint run ./...; \
	else \
		echo "WARN: 'golangci-lint' not found, skipping modernize lint (install: https://golangci-lint.run/welcome/install/)"; \
	fi

# Reparses the configured build's compile database with clang -fsyntax-only.
#
# The release build compiles with gcc, and clang sees the tree only in the
# asan job and the overnight fuzzing build, under other flags; a construct gcc
# accepts and clang rejects under the release flags surfaces here instead.
# This is front-end only, no codegen, so replaying it costs seconds and needs
# no extra toolchain beyond the clang already on the job's image.
lint/clang-syntax:
	@command -v clang >/dev/null 2>&1 || { echo "ERROR: clang not found (install: apt install clang)"; exit 1; }
	@command -v jq >/dev/null 2>&1 || { echo "ERROR: jq not found (install: apt install jq)"; exit 1; }
	@test -f "$(COMPILE_DB)" || { echo "ERROR: $(COMPILE_DB) not found (run 'meson setup build' first)"; exit 1; }
	@set -e; \
	tmpdir=$$(mktemp -d); \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	dir=$$(jq -r '.[0].directory' "$(COMPILE_DB)"); \
	jq -r '.[] | select(.file | endswith(".c")) | select(.file | contains("subprojects/") | not) | .command' "$(COMPILE_DB)" > "$$tmpdir/commands.txt"; \
	awk '{ \
			out = "clang"; started = 0; skip = 0; \
			for (i = 1; i <= NF; i++) { \
				tok = $$i; \
				if (!started) { if (tok ~ /^-/) started = 1; else continue } \
				if (skip) { skip = 0; continue } \
				if (tok == "-c" || tok == "-MD") continue; \
				if (tok == "-o" || tok == "-MF" || tok == "-MQ") { skip = 1; continue } \
				out = out " " tok; \
			} \
			print out " -fsyntax-only"; \
		}' "$$tmpdir/commands.txt" > "$$tmpdir/awk_out.txt"; \
	sort -u "$$tmpdir/awk_out.txt" > "$$tmpdir/cmds.txt"; \
	test -s "$$tmpdir/cmds.txt" || { echo "ERROR: no translation units extracted from $(COMPILE_DB)"; exit 1; }; \
	n=$$(wc -l < "$$tmpdir/cmds.txt"); \
	echo "clang-syntax: parsing $$n translation units with $$(clang --version | head -1)"; \
	(cd "$$dir" && xargs -a "$$tmpdir/cmds.txt" -d '\n' -P "$$(nproc)" -I{} sh -c '{}')

lint-commit:
	lint/commit/commitlint_test.sh
	lint/commit/commitlint.sh --range origin/main..HEAD

# Runs the CI checks for the layers changed since origin/main and prints
# only what fails.
gate:
	@scripts/gate.sh

hooks:
	git config core.hooksPath .githooks

go-cache-clean:
	go clean -cache

setup:
	@if [ -f build/build.ninja ]; then \
		meson configure $(MESON_SETUP_FLAGS) $(EXTRA_MODULES_FLAG) build && meson setup --reconfigure build; \
	else \
		meson setup $(MESON_SETUP_FLAGS) $(EXTRA_MODULES_FLAG) build; \
	fi

setup-debug:
	@if [ ! -f build/build.ninja ]; then \
		meson setup -Dbuildtype=debug -Doptimization=0 $(EXTRA_MODULES_FLAG) build; \
	else \
		meson configure -Dbuildtype=debug -Doptimization=0 -Db_sanitize=none -Dfuzzing=disabled $(EXTRA_MODULES_FLAG) build; \
	fi

setup-asan:
	meson setup -Dbuildtype=debug -Doptimization=0 -Db_sanitize=address,undefined $(EXTRA_MODULES_FLAG) build

# Everything meson builds: the dataplane, the Go binaries and the C tests.
build:
	meson compile -C build

# The older name of build.
dataplane: build

go-test-prepare:
	meson compile -C build go-test-prepare

# Generates the native control plane's views of the shared-memory structures,
# and those of the SDK fixture modules when build/ builds the fixtures.
#
# The Go packages need them to compile. Ninja regenerates its build files
# first, so a build/ configured before this target existed learns it.
native-layout:
	ninja -C build native-layout

# The packages the native control plane is built from: its own, the
# module configuration and device builders on top of it and the module and
# device control planes that run on nothing else, the rule attributes they
# take and their conversion from the API, the base native modules attach
# through and the config store their services publish through.
NATIVE_PACKAGES := ./controlplane/native/... ./controlplane/modulebase/... \
	./controlplane/crud/... ./controlplane/configstore/... ./controlplane/cpobject/... \
	./common/go/filter/... ./common/go/filterpbconv/... \
	./modules/blackhole/controlplane/... \
	./modules/decap/controlplane/... \
	./modules/dscp/controlplane/... \
	./modules/forward/controlplane/... \
	./modules/fwstate/controlplane/... \
	./objects/fwstate/controlplane/... \
	./objects/l3b/controlplane/l3bshm \
	./modules/l3b/controlplane/... \
	./objects/ring/controlplane/... \
	./modules/pdump/controlplane/... \
	./modules/mirror/controlplane/... \
	./modules/acl/controlplane/... \
	./modules/nat64/controlplane/... \
	./modules/nat64s/controlplane/... \
	./modules/route/controlplane/... \
	./modules/route-mpls/controlplane/... \
	./modules/unrdup/controlplane/... \
	./devices/plain/controlplane/... \
	./devices/vlan/controlplane/... \
	./devices/vxlan/controlplane/... \
	./devices/trafgen/controlplane/...

# Include suites containing only test files in native test runs.
NATIVE_TEST_PACKAGES := $(NATIVE_PACKAGES) \
	./controlplane/tests/functional/... \
	./tests/pipeline/... \
	./tests/counters/... \
	./modules/acl/tests/functional/... \
	./modules/forward/tests/functional/... \
	./modules/fwstate/tests/functional/... \
	./modules/l3b/tests/functional/... ./modules/l3b/tests/nontraffic/... \
	./modules/mirror/tests/functional/... \
	./modules/nat64/tests/functional/... \
	./modules/nat64s/tests/functional/... \
	./modules/route/tests/functional/... \
	./modules/route-mpls/tests/functional/... \
	./modules/unrdup/tests/functional/... \
	./modules/fwstate/tests/dataplane/... \
	./modules/decap/tests/functional/... \
	./modules/blackhole/tests/functional/... \
	./modules/dscp/tests/functional/... \
	./devices/vxlan/tests/functional/...

# Builds native packages and compiles their test suites without cgo, and
# refuses any Go file importing C.
native-nocgo: native-layout
	@set -eu; \
	packages=$$(CGO_ENABLED=0 go list $(NATIVE_PACKAGES)); \
	if [ -n "$$packages" ]; then CGO_ENABLED=0 go build $$packages; fi
	CGO_ENABLED=0 go test -run='^$$' $(NATIVE_TEST_PACKAGES)
	@! git grep -lE '^import "C"|^[[:space:]]+"C"$$' -- '*.go' ':!lint/style/cmd/stylelint/main_test.go' \
		|| { echo "ERROR: the Go files above import C; Go code in this repository takes no cgo"; exit 1; }

cli: cli-build

# Cargo profile of the workspace CLI build; CI passes `ci`.
#
# The ci profile puts the workspace binaries in $(TARGET_DIR)/ci, where
# cli-install does not look; private module CLIs always build with release.
CLI_PROFILE ?= release

# The build scripts compile their helper for the host. Include the shared
# schema libraries without compiling the helper again for the target.
cli-build:
	$(CARGO) build --profile $(CLI_PROFILE) --workspace --exclude yanet-cli-build
	@set -eu; \
	for m in $(EXTRA_CLI_MODULES); do \
		CARGO_TARGET_DIR=$(abspath $(TARGET_DIR)) $(CARGO) build --release --manifest-path modules/$$m/cli/Cargo.toml; \
	done

# Optional convenience target:
#   make cli/acl
#   make cli/forward
#
# It builds package yanet-cli-<module>, or, for a private module CLI that is
# not a workspace member, builds its standalone manifest directly with the
# repo's target/ directory so the binary still lands in $(RELEASE_DIR).
cli/%:
	CARGO_TARGET_DIR=$(abspath $(TARGET_DIR)) $(CARGO) build --release $(if $(filter $*,$(EXTRA_CLI_MODULES)),--manifest-path modules/$*/cli/Cargo.toml,--package yanet-cli-$*)

# Installs all CLI binaries.
cli-install:
	@install -d "$(DESTDIR)$(BINDIR)"
	@set -eu; \
	for bin in $(CLI_BINARIES); do \
		src="$(RELEASE_DIR)/$$bin"; \
		dst="$(DESTDIR)$(BINDIR)/$$bin"; \
		printf 'INSTALL %-10s %s -> %s\n' '' "$$bin" "$$dst"; \
		install -m 755 "$$src" "$$dst"; \
	done

# Installs one module CLI binary:
#   make cli-install/acl
#
# It will build only package yanet-cli-acl and install only that binary.
cli-install/%: cli/%
	@install -d "$(DESTDIR)$(BINDIR)"
	@src="$(RELEASE_DIR)/yanet-cli-$*"; \
	dst="$(DESTDIR)$(BINDIR)/yanet-cli-$*"; \
	printf 'INSTALL %-10s %s -> %s\n' '' "yanet-cli-$*" "$$dst"; \
	install -m 755 "$$src" "$$dst"

cli-clean:
	$(CARGO) clean

test:
	$(MAKE) test-only

# A failed package listing must not turn into an empty successful test run.
test-only: go-test-prepare
	@set -eu; set -f; \
	packages="$(GO_TEST_PACKAGES)"; \
	if [ -z "$$packages" ]; then \
		packages=$$(go list $(GO_FIXTURE_TAGS) -f '{{.ImportPath}}' -json=false ./...); \
		packages=$$(printf '%s\n' "$$packages" | grep -v '^github.com/yanet-platform/yanet2/tests/functional/main' || test "$$?" -eq 1); \
	fi; \
	if [ -z "$$packages" ]; then \
		printf '%s\n' 'ERROR: no Go test packages selected' >&2; exit 1; \
	fi; \
	go test $(GO_FIXTURE_TAGS) -count=1 $$packages
	$(if $(GO_TEST_PACKAGES),,meson test -C build)

test-asan:
	$(MAKE) test-asan-only

# The compilers of the asan suite.
ASAN_CC ?= clang
ASAN_CXX ?= clang++
CCACHE ?= $(if $(shell command -v ccache 2>/dev/null),ccache)

# Sets up build/ for the asan suite with its compilers.
#
# Meson adds ccache only to a compiler it picks itself, so the compilers name
# it here. clang links its sanitizer runtime only into executables, so shared
# libraries link with the runtime's symbols left undefined.
setup-asan-clang:
	CC="$(strip $(CCACHE) $(ASAN_CC))" CXX="$(strip $(CCACHE) $(ASAN_CXX))" meson setup -Dbuildtype=debug -Doptimization=0 -Db_sanitize=address,undefined -Db_lundef=false $(EXTRA_MODULES_FLAG) build

# Runs the meson suite and the Go tests that start the dataplane helper, all
# against the sanitized build.
#
# The Go tests themselves are not instrumented: the helper they start is. It
# catches a dataplane access to a free block of the control-plane or packet
# zone, so past a live block a free one follows, past the buffer of a round
# packet's segment, and a leak at its exit. An access inside a live
# control-plane block past its request, or between the packets of a benchmark
# batch, goes unseen.
test-asan-only:
	@if [ ! -f build/build.ninja ]; then \
		$(MAKE) setup-asan-clang; \
	else \
		python3 -c 'import json, sys; sys.exit(json.load(open(sys.argv[1]))["host"]["c"]["exelist"][-1] != sys.argv[2])' build/meson-info/intro-compilers.json '$(ASAN_CC)' \
			|| { echo "ERROR: build/ compiles C with another compiler than $(ASAN_CC); remove it and run 'make test-asan' again"; exit 1; }; \
		meson configure -Dbuildtype=debug -Doptimization=0 -Dfuzzing=disabled -Db_sanitize=address,undefined -Db_lundef=false $(EXTRA_MODULES_FLAG) build; \
	fi
	$(MAKE) go-test-prepare
	@set -eu; \
	packages="$(GO_TEST_PACKAGES)"; \
	if [ -z "$$packages" ]; then \
		listing=$$(go list $(GO_FIXTURE_TAGS) -test -f '{{.ForTest}}:{{join .Deps " "}}' ./...); \
		packages=$$(printf '%s\n' "$$listing" \
			| awk -F : '$$1 != "" && ($$1 == n || index(" " $$2 " ", " " n " ")) { print $$1 }' \
				n=github.com/yanet-platform/yanet2/controlplane/native/nativetest \
			| sort -u); \
	fi; \
	if [ -z "$$packages" ]; then \
		printf '%s\n' 'ERROR: no Go test packages selected' >&2; exit 1; \
	fi; \
	CGO_ENABLED=0 go test $(GO_FIXTURE_TAGS) -count=1 $$packages
	$(if $(GO_TEST_PACKAGES),,meson test -C build)

# The race suite holds the tests of lock-free protocols, where a wrong
# ordering shows in no assertion and only to a race detector.
test-tsan:
	@if [ ! -d "build-tsan" ]; then \
		meson setup build-tsan -Dbuildtype=debug -Doptimization=0 -Db_sanitize=thread $(EXTRA_MODULES_FLAG); \
	else \
		meson configure -Dbuildtype=debug -Doptimization=0 -Db_sanitize=thread $(EXTRA_MODULES_FLAG) build-tsan; \
	fi
	meson test -C build-tsan --suite common --suite fwstate --suite race

test-functional:
	@echo "Running functional tests..."
	cd tests/functional && $(MAKE) test

# Run Go benchmarks without running unit tests.
# A/B recipe: save baseline and candidate runs to files and compare with benchstat.
#   go test -run='^$$' -bench=. -benchmem -count=6 ./controlplane/native/nativetest > old.txt
#   go test -run='^$$' -bench=. -benchmem -count=6 ./controlplane/native/nativetest > new.txt
#   benchstat old.txt new.txt
bench:
	$(MAKE) go-test-prepare
	go test -run='^$$' -bench=. -benchmem ./controlplane/native/nativetest ./modules/acl/tests/functional/...

# The file of the classifier trees the Rust lookup bench reads.
CLASSIFY_LOOKUP_TREES = $(CURDIR)/build/classify-lookup-trees.bin

# Lay out the classifier trees of the Rust lookup bench with the native Go
# builder, which needs build/ configured with -Dsdk_rust_fixtures=enabled.
classify-lookup-trees: native-layout
	@grep -qs '^build sdk-rust-fixtures:' build/build.ninja || { echo "ERROR: build/ does not build the SDK fixtures; run 'meson configure build -Dsdk_rust_fixtures=enabled'"; exit 1; }
	YANET_CLASSIFY_LOOKUP_TREES=$(CLASSIFY_LOOKUP_TREES) CGO_ENABLED=0 go test -tags=sdk_rust_fixtures -count=1 \
		-run='^Test_BuildAssignClassifiers_LookupBenchTrees$$' ./controlplane/native/sdk/sdkfixture

# Time the Rust SDK's classifier lookups over those trees.
#
# BENCH_ARGS go to criterion, e.g. BENCH_ARGS='--save-baseline main'.
bench-classify: classify-lookup-trees
	cd bindings/rust && YANET_CLASSIFY_LOOKUP_TREES=$(CLASSIFY_LOOKUP_TREES) $(CARGO) bench -p yanet-sys --bench lookup -- $(BENCH_ARGS)

# Check the lookups of the bench, unoptimised and optimised and without timing
# them, against the first rules a first-match scan in the Go test computes.
test-classify-bench: classify-lookup-trees
	cd bindings/rust && YANET_CLASSIFY_LOOKUP_TREES=$(CLASSIFY_LOOKUP_TREES) $(CARGO) test -p yanet-sys --bench lookup --locked
	cd bindings/rust && YANET_CLASSIFY_LOOKUP_TREES=$(CLASSIFY_LOOKUP_TREES) $(CARGO) test -p yanet-sys --release --bench lookup --locked

# Reconfigure an existing fuzz build so its Go targets keep current flags.
fuzz:
	@if [ -f build/build.ninja ] && ! meson introspect build --buildoptions | jq -er '.[] | select(.name=="fuzzing") | .value' | grep -q enabled; then \
		echo "Wiping build for fuzzing..."; \
		rm -rf build; \
	fi
	@if [ ! -f build/build.ninja ]; then \
		env CC=clang CXX=clang++ meson setup -Dbuildtype=debug -Doptimization=0 -Dfuzzing=enabled $(EXTRA_MODULES_FLAG) build; \
	else \
		env CC=clang CXX=clang++ meson setup -Dbuildtype=debug -Doptimization=0 -Dfuzzing=enabled $(EXTRA_MODULES_FLAG) --reconfigure build; \
	fi
	env CC=clang CXX=clang++ meson compile -C build
	@echo "Ready to fuzz the following modules:"
	@find build/tests/fuzzing/ -type f -executable -printf '%f\n'
	@if [ -n "$(MODULE)" ]; then \
		mkdir -p corpus; \
		./build/tests/fuzzing/$(MODULE) corpus/; \
	fi

install: build cli-install
	meson install -C build --skip-subprojects

clean: go-cache-clean cli-clean
	@echo "Cleaning build directories..."
	rm -rf build/
	rm -rf build-tsan/
