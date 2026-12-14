package framework

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
)

const (
	baselineSnapshotName       = "baseline"
	baselineTemplateVersion    = "v10"
	provisionedSnapshotName    = "provisioned"
	provisionedTemplateVersion = "v1"
)

// baselineTemplatePath returns the versioned overlay path for a baseline
// snapshot of a VM of the default size.
//
// Bumping the version invalidates locally cached templates when any
// captured guest state stops matching what this harness configures.
func baselineTemplatePath(qemuImage, baselineTag string) string {
	return baselineTemplatePathFor(qemuImage, baselineTag, DefaultVMSize())
}

// baselineTemplatePathFor returns the versioned overlay path for a
// baseline snapshot of a VM of size.
//
// The size suffix sits outside the fingerprinted part of the name, so a
// baseline built for a different vCPU and RAM shape never shares a prune
// glob with this one.
func baselineTemplatePathFor(qemuImage, baselineTag string, vmSize VMSize) string {
	return SnapshotImagePath(qemuImage, baselineTag+"-"+baselineTemplateVersion+vmSize.machineSuffix())
}

// provisionedTemplatePathFor returns the overlay path of the provisioned
// template with fingerprint for a VM of size.
//
// The name opens with the provisioned snapshot's name rather than a
// baseline tag, and its version suffix differs from a baseline's. Pruning
// superseded baselines never matches it, even for a baseline tagged with
// that snapshot's name.
func provisionedTemplatePathFor(qemuImage, fingerprint string, vmSize VMSize) string {
	return SnapshotImagePath(qemuImage, provisionedSnapshotName+"-"+fingerprint[:16]+"-"+provisionedTemplateVersion+vmSize.machineSuffix())
}

// DataplaneOptions customizes the baseline dataplane configuration a Harness
// boots with.
//
// PluginDir and Modules drive the dataplane's runtime plugin loader: when
// PluginDir is set the dataplane scans it for .so plugins and loads each
// module listed in Modules. Objects lists object types the dataplane loads
// beside its built-in ones, with or without a plugin directory; a plugin's
// object type also needs PluginDir. Leaving them empty produces a
// configuration that relies solely on the modules and object types
// statically linked into the dataplane binary.
type DataplaneOptions struct {
	PluginDir         string
	Modules           []string
	Objects           []string
	PacketRecircLimit uint16
}

// DataplaneConfig returns the baseline dataplane YAML used by functional
// tests, optionally requesting runtime module plugins and object types via
// opts.
func DataplaneConfig(opts DataplaneOptions) string {
	plugins := ""
	cpMemory := "256 MiB"
	packetRecircLimit := ""
	if opts.PacketRecircLimit != 0 {
		packetRecircLimit = fmt.Sprintf(
			"  packet_recirc_limit: %d\n", opts.PacketRecircLimit,
		)
	}
	if opts.PluginDir != "" {
		plugins = "  plugin_dir: " + opts.PluginDir + "\n"
		if len(opts.Modules) > 0 {
			plugins += "  modules:\n"
			for _, module := range opts.Modules {
				plugins += "    - " + module + "\n"
			}
		}
		cpMemory = "288 MiB"
	}
	if len(opts.Objects) > 0 {
		plugins += "  objects:\n"
		for _, object := range opts.Objects {
			plugins += "    - " + object + "\n"
		}
	}

	// The cp_memory value fits a control-plane restart beside a running
	// dataplane: 256 MiB by default.
	//
	// The default modules and devices attach about 114 MiB of agents. An
	// agent whose configuration a generation still holds keeps its arena
	// until the configuration is republished, so a restarted control plane
	// attaches its agents beside the old ones; the pool holds both sets
	// with room for the generations. The plugin-loading configuration adds
	// 32 MiB of headroom for a standalone module control plane's agent,
	// alongside the ephemeral per-update agents the gateway's builtin
	// function and pipeline services attach.
	return `
dataplane:
  storage: /dev/hugepages/yanet
  dpdk_memory: 128
  loglevel: trace
` + packetRecircLimit + plugins + `  instances:
    - dp_memory: 96 MiB
      cp_memory: ` + cpMemory + `
      numa_id: 0
  devices:
    - port_name: 01:00.0
      mac_addr: 52:54:00:6b:ff:a5
      mtu: 7000
      max_lro_packet_size: 7200
      rss_hash: 0
      workers:
        - core_id: 0
          instance_id: 0
          rx_queue_len: 1024
          tx_queue_len: 1024
          num_mbufs: 2048
    - port_name: virtio_user_kni0
      mac_addr: 52:54:00:6b:ff:a5
      mtu: 7000
      max_lro_packet_size: 7200
      rss_hash: 0
      workers:
        - core_id: 0
          instance_id: 0
          rx_queue_len: 1024
          tx_queue_len: 1024
          num_mbufs: 2048
  connections:
    - src_device: 01:00.0
      dst_device: virtio_user_kni0
    - src_device: virtio_user_kni0
      dst_device: 01:00.0
`
}

// DefaultControlplaneConfig returns the baseline controlplane YAML used by
// functional tests.
func DefaultControlplaneConfig() string {
	return `
logging:
  level: debug

gateway:
  instance_id: 0
  server:
    endpoint: "0.0.0.0:8080"
  auth:
    mode: disabled

modules:
  route:
    instance_id: 0
    memory_requirements: 8MB
  route-mpls:
    instance_id: 0
    memory_requirements: 8MB
  decap:
    instance_id: 0
    memory_requirements: 8MB
  dscp:
    instance_id: 0
    memory_requirements: 8MB
  forward:
    instance_id: 0
    memory_requirements: 8MB
  nat64:
    instance_id: 0
    memory_requirements: 8MB
  pdump:
    instance_id: 0
    memory_requirements: 8MB
  acl:
    instance_id: 0
    memory_requirements: 16MB
  fwstate:
    instance_id: 0
    memory_requirements: 16MB
  mirror:
    instance_id: 0
    memory_requirements: 8MB
  blackhole:
    instance_id: 0
    memory_requirements: 8MB

devices:
  plain:
    instance_id: 0
    memory_requirements: 8MB
  vlan:
    instance_id: 0
    memory_requirements: 8MB
`
}

// DefaultForwardConfig returns the baseline forward.yaml used by functional
// tests.
func DefaultForwardConfig() string {
	return `
rules:
  - action:
      target: virtio_user_kni0
      mode: OUT
      counter: to_virtio_user_kni0
    devices:
      - name: 01:00.0
    vlan_ranges:
      - from: 0
        to: 4095
    sources4:
      - "0.0.0.0/0"
    sources6:
      - "::/0"
    destinations4:
      - ` + VMIPv4Host + `/32
    destinations6:
      - ` + VMIPv6Host + `/64
      - "ff02::0/16"
  - action:
      target: 01:00.0
      mode: NONE
      counter: to_pass
    devices:
      - name: 01:00.0
    vlan_ranges:
      - from: 0
        to: 4095
    sources4:
      - "0.0.0.0/0"
    sources6:
      - "::/0"
    destinations4:
      - "0.0.0.0/0"
    destinations6:
      - "::/0"
  - action:
      target: virtio_user_kni0
      mode: OUT
      counter: to_virtio_user_kni0
    devices:
      - name: 01:00.0
    vlan_ranges:
      - from: 0
        to: 4095
  - action:
      target: 01:00.0
      mode: OUT
      counter: to_01:00.0
    devices:
      - name: virtio_user_kni0
    vlan_ranges:
      - from: 0
        to: 4095
`
}

// DefaultRouteConfig returns the baseline route0.yaml used by functional
// tests.
func DefaultRouteConfig() string {
	v4Start, v4End := MustPrefixRange("0.0.0.0/0")
	v6Start, v6End := MustPrefixRange("::/0")

	return fmt.Sprintf(`
entries:
  - range:
      start: %q
      end: %q
    nexthops:
      - dst_mac: %q
        src_mac: %q
        device: "01:00.0"
  - range:
      start: %q
      end: %q
    nexthops:
      - dst_mac: %q
        src_mac: %q
        device: "01:00.0"
`, v4Start, v4End, SrcMAC, DstMAC, v6Start, v6End, SrcMAC, DstMAC)
}

// HarnessConfig describes the VM pool a functional-test package boots.
//
// PoolName names the pool's VM instances and logging scope. BaselineTag
// scopes the cached baseline template overlay so pools that boot different
// YANET configurations never collide on one cached snapshot file. QEMUImage,
// when empty, defaults to the shared functional-test image resolved from the
// project root. The YAML fields default to the Default*/DataplaneConfig
// builders when left empty.
//
// Provision, when set, runs once on a guest restored from the booted
// template with no host shares mounted, for setup that does not depend on
// the build, such as installing packages. The harness caches its result as
// a provisioned template keyed by the image, the VM size and ProvisionKey,
// and builds the baseline on top of it, so a rebuilt binary or plugin
// rebuilds only the baseline. ProvisionKey names what Provision does, such
// as its command list, and is set exactly when Provision is.
type HarnessConfig struct {
	PoolName         string
	PoolSize         int
	BaselineTag      string
	QEMUImage        string
	ProjectRoot      string
	Dataplane        string
	Controlplane     string
	Forward          string
	Route            string
	EnableSSHForward bool
	Provision        func(*TestFramework) error
	ProvisionKey     string
	Prepare          func(*TestFramework) error
	AfterStart       func(*TestFramework) error
	ProfileReady     func(*TestFramework) error
	FingerprintFiles []string
	SkipCommonConfig bool
	ForceStop        bool
}

// Harness owns a booted, baseline-configured VM pool shared by the tests of
// one functional-test package, together with the YANET configuration used to
// restore a VM to that baseline.
type Harness struct {
	pool             *VMPool
	dataplane        string
	controlplane     string
	afterStart       func(*TestFramework) error
	profileReady     func(*TestFramework) error
	skipCommonConfig bool
}

// Pool returns the underlying VM pool.
func (m *Harness) Pool() *VMPool {
	return m.pool
}

// Shutdown stops every VM in the pool.
func (m *Harness) Shutdown() error {
	return m.pool.Shutdown()
}

// resolveQEMUImage returns the configured QEMU image, or the shared
// functional-test image resolved from the project root when unset.
func resolveQEMUImage(configured, projectRoot string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	if env := os.Getenv("YANET_QEMU_IMAGE"); env != "" {
		return env, nil
	}
	if projectRoot == "" {
		return "", fmt.Errorf("project root is required to resolve the QEMU image")
	}
	return filepath.Join(projectRoot, "tests", "functional", "yanet-test.qcow2"), nil
}

// newHarnessLogger builds the logger a harness runs with, mirroring the
// verbosity split the functional tests rely on: quiet by default, verbose to
// test.log when debugging is enabled.
func newHarnessLogger() (*zap.SugaredLogger, func(), error) {
	config := zap.NewDevelopmentConfig()
	if !IsDebugEnabled() {
		config.Level = zap.NewAtomicLevelAt(zap.ErrorLevel)
	} else {
		config.OutputPaths = []string{"test.log"}
		config.ErrorOutputPaths = []string{"stderr", "test.log"}
	}
	logger, err := config.Build()
	if err != nil {
		return nil, nil, err
	}
	return logger.Sugar(), func() { _ = logger.Sync() }, nil
}

// SetupHarness prepares a baseline VM pool for a functional-test package.
//
// It ensures the baseline template overlay exists (bootstrapping it from the
// provisioned template when the package provisions its guest, or from the
// booted template otherwise), starts the pool, waits for readiness, and
// pauses idle VM CPUs. The returned cleanup releases the harness logger; the
// caller owns Shutdown of the returned Harness.
func SetupHarness(config HarnessConfig) (_ *Harness, cleanup func(), err error) {
	logger, syncLog, err := newHarnessLogger()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build harness logger: %w", err)
	}
	defer func() {
		if err != nil {
			syncLog()
		}
	}()

	projectRoot := config.ProjectRoot
	if projectRoot == "" {
		projectRoot, err = findProjectRoot()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to locate project root for harness: %w", err)
		}
	}
	qemuImage, err := resolveQEMUImage(config.QEMUImage, projectRoot)
	if err != nil {
		return nil, nil, err
	}

	// A custom YAML must not reuse the shared "baseline" cache silently.
	customConfig := config.Dataplane != "" || config.Controlplane != "" ||
		config.Forward != "" || config.Route != "" || config.Prepare != nil ||
		config.AfterStart != nil || config.ProfileReady != nil ||
		config.Provision != nil || config.SkipCommonConfig ||
		len(config.FingerprintFiles) != 0
	if config.BaselineTag == "" && customConfig {
		return nil, nil, fmt.Errorf("failed to set up harness: a custom YAML configuration requires a non-empty BaselineTag so it does not reuse the shared baseline cache")
	}
	// Only the key tells a changed hook from the cached template it built.
	if (config.Provision == nil) != (config.ProvisionKey == "") {
		return nil, nil, fmt.Errorf("failed to set up harness: Provision and ProvisionKey must be set together so the provisioned template is keyed by what Provision does")
	}

	dataplane := config.Dataplane
	if dataplane == "" {
		dataplane = DataplaneConfig(DataplaneOptions{})
	}
	controlplane := config.Controlplane
	if controlplane == "" {
		controlplane = DefaultControlplaneConfig()
	}
	forward := config.Forward
	if forward == "" {
		forward = DefaultForwardConfig()
	}
	route := config.Route
	if route == "" {
		route = DefaultRouteConfig()
	}

	baselineTag := config.BaselineTag
	if baselineTag == "" {
		baselineTag = baselineSnapshotName
	}

	vmSize, err := VMSizeFromEnv()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to set up harness: %w", err)
	}

	bootedTemplate := BootedImagePathFor(qemuImage, vmSize)
	provisionFingerprint := ""
	provisionedTemplate := ""
	if config.Provision != nil {
		provisionFingerprint, err = provisionedTemplateFingerprint(qemuImage, config.ProvisionKey, vmSize)
		if err != nil {
			return nil, nil, fmt.Errorf("fingerprint provisioned template: %w", err)
		}
		provisionedTemplate = provisionedTemplatePathFor(qemuImage, provisionFingerprint, vmSize)
	}
	fingerprint, err := baselineFingerprint(projectRoot, qemuImage, dataplane, controlplane, forward, route, config.FingerprintFiles, config.SkipCommonConfig, vmSize, provisionFingerprint)
	if err != nil {
		return nil, nil, fmt.Errorf("fingerprint baseline: %w", err)
	}
	baselineTemplate := baselineTemplatePathFor(qemuImage, baselineTag+"-"+fingerprint[:16], vmSize)

	baseline := &baselineSetup{
		dataplane:            dataplane,
		controlplane:         controlplane,
		forward:              forward,
		route:                route,
		poolName:             config.PoolName,
		fingerprint:          fingerprint,
		provisionFingerprint: provisionFingerprint,
		provisionedTemplate:  provisionedTemplate,
		vmSize:               vmSize,
		projectRoot:          projectRoot,
		log:                  logger,
		provision:            config.Provision,
		prepare:              config.Prepare,
		afterStart:           config.AfterStart,
		profileReady:         config.ProfileReady,
		skipCommonConfig:     config.SkipCommonConfig,
		forceStop:            config.ForceStop,
	}
	if err = baseline.ensureTemplate(qemuImage, bootedTemplate, baselineTemplate, baselineTag); err != nil {
		return nil, nil, fmt.Errorf("failed to prepare baseline template: %w", err)
	}
	MarkBaselineSaved()

	poolSize := config.PoolSize
	if poolSize < 1 {
		poolSize = PoolSize()
	}
	logger.Infof("Starting VM pool %q with size %d (baseline template: %s)",
		config.PoolName, poolSize, baselineTemplate)

	pool, err := newVMPool(
		poolSize, config.PoolName, qemuImage,
		bootedTemplate, baselineTemplate, baselineSnapshotName, config.EnableSSHForward, logger, projectRoot,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create VM pool: %w", err)
	}
	if config.ForceStop {
		pool.ForceStop()
	}

	defer func() {
		if err != nil {
			_ = pool.Shutdown()
		}
	}()

	if err = pool.StartAll(); err != nil {
		if invalidateErr := invalidateFingerprint(baselineTemplate); invalidateErr != nil {
			return nil, nil, fmt.Errorf("failed to start VM pool: %w; invalidate baseline fingerprint: %v", err, invalidateErr)
		}
		return nil, nil, fmt.Errorf("failed to start VM pool: %w", err)
	}
	if err = pool.WaitAllReady(VMReadyTimeout()); err != nil {
		return nil, nil, fmt.Errorf("failed to wait for VM pool readiness: %w", err)
	}

	// Pause all VM CPUs now that baseline snapshots are saved. Idle VMs would
	// otherwise keep DPDK's busy-poll loop running and consume host CPU,
	// starving the active VM's packet processing. Each VM resumes when
	// RestoreSnapshot calls loadvm+cont.
	pool.StopAllCPU()

	harness := &Harness{
		pool:             pool,
		dataplane:        dataplane,
		controlplane:     controlplane,
		afterStart:       config.AfterStart,
		profileReady:     config.ProfileReady,
		skipCommonConfig: config.SkipCommonConfig,
	}
	return harness, syncLog, nil
}

// WithBootedVM acquires a pooled VM, restores it to a working YANET baseline,
// runs fn, then returns the VM to the pool.
func (m *Harness) WithBootedVM(t *testing.T, fn func(fw *TestFramework)) {
	t.Helper()
	base := m.pool.Acquire()
	t.Cleanup(func() {
		m.pool.Release(base)
	})
	fw := base.ForTest(t)
	m.RestoreBooted(t, fw)
	fn(fw)
}

// RestoreBooted restores fw to a working YANET state.
//
// It tries the fast path (baseline snapshot with YANET already running)
// first, and falls back to the slow path (preyanet snapshot plus a fresh
// StartYANET) only when the baseline restore fails.
func (m *Harness) RestoreBooted(t *testing.T, fw *TestFramework) {
	t.Helper()
	if err := m.Restore(fw); err != nil {
		t.Fatalf("failed to restore VM to a working YANET baseline: %v", err)
	}
}

// Restore restores fw to a working YANET baseline without depending on the
// testing package. Lab tools use this method to get the same fast-path and
// fallback behavior as functional tests.
//
// The fast path restores the "baseline" snapshot via RestoreClean, resets
// connections, and checks datapath readiness. The fallback restores the
// "preyanet" snapshot and starts YANET from scratch. Functional tests that
// pass no hooks get a fast path that differs from the older RestoreBooted
// contract (which used RestoreAndReconnect); the fallback path is unchanged.
func (m *Harness) Restore(fw *TestFramework) error {
	fw.AdoptRunningConfig(m.dataplane, m.controlplane)
	if err := fw.RestoreClean("baseline"); err == nil {
		fw.ResetConnections()
		if m.profileReady != nil {
			if err := m.profileReady(fw); err == nil {
				return nil
			} else {
				log.Printf("harness: fast-path profileReady failed, falling back: %v", err)
			}
		} else if err := fw.WaitForDatapathReady(15 * time.Second); err == nil {
			return nil
		} else {
			log.Printf("harness: fast-path datapath ready failed, falling back: %v", err)
		}
	} else {
		log.Printf("harness: fast-path baseline restore failed, falling back: %v", err)
	}

	if err := fw.RestoreClean("preyanet"); err != nil {
		return fmt.Errorf("restore VM to preyanet: %w", err)
	}
	if err := fw.StartYANET(m.dataplane, m.controlplane); err != nil {
		return fmt.Errorf("start YANET: %w", err)
	}
	if !m.skipCommonConfig {
		if _, err := fw.ExecuteCommands(fw.CommonConfigCommands()...); err != nil {
			return fmt.Errorf("configure YANET: %w", err)
		}
	}

	fw.ResetConnections()

	const dpTimeout = 15 * time.Second
	if err := fw.WaitForDatapathReady(dpTimeout); err != nil {
		if err := fw.RestartYANET(); err != nil {
			return fmt.Errorf("restart YANET: %w", err)
		}
		fw.ResetConnections()
		if err := fw.WaitForDatapathReady(dpTimeout); err != nil {
			return fmt.Errorf("wait for dataplane after restart: %w", err)
		}
	}
	return runProfileHooks(fw, m.afterStart, m.profileReady)
}

func runProfileHooks(fw *TestFramework, afterStart, profileReady func(*TestFramework) error) error {
	if afterStart != nil {
		if err := afterStart(fw); err != nil {
			return fmt.Errorf("start profile: %w", err)
		}
	}
	if profileReady != nil {
		if err := profileReady(fw); err != nil {
			return fmt.Errorf("wait for profile readiness: %w", err)
		}
	}
	return nil
}

// baselineSetup captures the YANET configuration used while baking a baseline
// template overlay, and the guest provisioning baked into the provisioned
// template below it.
type baselineSetup struct {
	dataplane            string
	controlplane         string
	forward              string
	route                string
	poolName             string
	fingerprint          string
	provisionFingerprint string
	provisionedTemplate  string
	vmSize               VMSize
	log                  *zap.SugaredLogger
	provision            func(*TestFramework) error
	prepare              func(*TestFramework) error
	afterStart           func(*TestFramework) error
	profileReady         func(*TestFramework) error
	skipCommonConfig     bool
	forceStop            bool
	projectRoot          string
}

// ensureTemplate makes sure baselineTemplate holds a "baseline" snapshot,
// bootstrapping it on a cold cache from the provisioned template, or from
// the booted template for a guest that is not provisioned.
func (m *baselineSetup) ensureTemplate(qemuImage, bootedTemplate, baselineTemplate, baselineTag string) error {
	lock, err := acquireTemplateLock(baselineTemplate)
	if err != nil {
		return err
	}
	defer lock.Close()
	if OverlayHasSnapshot(baselineTemplate, baselineSnapshotName) && fingerprintMatches(baselineTemplate, m.fingerprint) {
		m.log.Infof("Using cached baseline template: %s", baselineTemplate)
		return nil
	}

	sourceTemplate, sourceSnapshot := "", ""
	if m.provision != nil {
		if err := m.ensureProvisionedTemplate(qemuImage, bootedTemplate); err != nil {
			return fmt.Errorf("failed to prepare provisioned template: %w", err)
		}
		sourceTemplate, sourceSnapshot = m.provisionedTemplate, provisionedSnapshotName
		m.log.Infof("Baseline template %s not found; bootstrapping from provisioned template %s", baselineTemplate, sourceTemplate)
	} else {
		m.log.Infof("Baseline template %s not found; bootstrapping from booted template", baselineTemplate)
	}

	prepPool, err := m.startPrepPool("baseline", qemuImage, bootedTemplate, sourceTemplate, sourceSnapshot)
	if err != nil {
		// A provisioned template that fails to start is rebuilt next time.
		if sourceTemplate != "" {
			err = errors.Join(err, invalidateFingerprint(m.provisionedTemplate))
		}
		return err
	}
	defer m.shutdownPrepPool("baseline", prepPool)

	prepFW := prepPool.Acquire()
	defer prepPool.Release(prepFW)

	// No restore returns a baseline guest to its provisioned state, so the
	// baseline drops that snapshot rather than carry its memory into every
	// pool slot's copy.
	if sourceSnapshot != "" {
		if err := prepFW.DeleteSnapshot(sourceSnapshot); err != nil {
			return fmt.Errorf("failed to drop %s snapshot: %w", sourceSnapshot, err)
		}
	}
	if err := prepFW.PrepareLocalStorage(); err != nil {
		return fmt.Errorf("failed to prepare local storage: %w", err)
	}
	if m.prepare != nil {
		if err := m.prepare(prepFW); err != nil {
			return fmt.Errorf("failed to prepare profile: %w", err)
		}
	}
	if err := m.configure(prepFW); err != nil {
		m.dumpMemoryDiagnostics(prepFW)
		return fmt.Errorf("failed to configure baseline: %w", err)
	}
	if err := prepFW.SaveSnapshotKeepUnmounted(baselineSnapshotName); err != nil {
		return fmt.Errorf("failed to save baseline snapshot: %w", err)
	}
	m.log.Info("Baseline snapshot saved successfully")

	if err := exportTemplate(prepFW, baselineTemplate, baselineSnapshotName, m.fingerprint); err != nil {
		return fmt.Errorf("failed to cache baseline template: %w", err)
	}
	m.log.Infof("Baseline template cached at %s", baselineTemplate)

	pruneSupersededBaselines(baselineTemplate, m.fingerprint, m.vmSize, m.log)
	return nil
}

// ensureProvisionedTemplate makes sure the provisioned template holds a
// "provisioned" snapshot, provisioning a guest restored from the booted
// template when the cache is cold.
//
// The lock serializes the suites that share one provisioned template. It is
// taken under a baseline lock and never the other way round.
func (m *baselineSetup) ensureProvisionedTemplate(qemuImage, bootedTemplate string) error {
	lock, err := acquireTemplateLock(m.provisionedTemplate)
	if err != nil {
		return err
	}
	defer lock.Close()
	if OverlayHasSnapshot(m.provisionedTemplate, provisionedSnapshotName) && fingerprintMatches(m.provisionedTemplate, m.provisionFingerprint) {
		m.log.Infof("Using cached provisioned template: %s", m.provisionedTemplate)
		return nil
	}

	m.log.Infof("Provisioned template %s not found; provisioning from booted template", m.provisionedTemplate)

	prepPool, err := m.startPrepPool("provision", qemuImage, bootedTemplate, "", "")
	if err != nil {
		return err
	}
	defer m.shutdownPrepPool("provision", prepPool)

	prepFW := prepPool.Acquire()
	defer prepPool.Release(prepFW)

	if err := m.provision(prepFW); err != nil {
		return fmt.Errorf("failed to provision guest: %w", err)
	}
	if err := prepFW.SaveSnapshotKeepUnmounted(provisionedSnapshotName); err != nil {
		return fmt.Errorf("failed to save provisioned snapshot: %w", err)
	}
	if err := exportTemplate(prepFW, m.provisionedTemplate, provisionedSnapshotName, m.provisionFingerprint); err != nil {
		return fmt.Errorf("failed to cache provisioned template: %w", err)
	}
	m.log.Infof("Provisioned template cached at %s", m.provisionedTemplate)
	return nil
}

// startPrepPool starts a one-VM pool from the snapshot of template, or from
// the booted template when template is empty, and returns it once its guest
// is ready.
//
// The caller shuts the returned pool down.
func (m *baselineSetup) startPrepPool(stage, qemuImage, bootedTemplate, template, snapshotName string) (_ *VMPool, err error) {
	prepPool, err := newVMPool(1, stage+"-prep-"+m.poolName, qemuImage, bootedTemplate, template, snapshotName, false, m.log, m.projectRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create %s prep pool: %w", stage, err)
	}
	if m.forceStop {
		prepPool.ForceStop()
	}
	defer func() {
		if err != nil {
			m.shutdownPrepPool(stage, prepPool)
		}
	}()

	if err := prepPool.StartAll(); err != nil {
		return nil, fmt.Errorf("failed to start %s prep pool: %w", stage, err)
	}
	if err := prepPool.WaitAllReady(VMReadyTimeout()); err != nil {
		return nil, fmt.Errorf("%s prep pool not ready: %w", stage, err)
	}
	return prepPool, nil
}

// shutdownPrepPool stops a prep pool, logging a failure rather than
// failing the template it prepared.
func (m *baselineSetup) shutdownPrepPool(stage string, prepPool *VMPool) {
	if err := prepPool.Shutdown(); err != nil {
		m.log.Errorf("Failed to shut down %s prep pool: %v", stage, err)
	}
}

// exportTemplate caches the overlay of the guest fw runs on at template,
// then records its fingerprint.
//
// The overlay is copied beside template and renamed over it only once the
// copy holds snapshotName, so a reader never sees a partial template. The
// export leaves the guest paused.
func exportTemplate(fw *TestFramework, template, snapshotName, fingerprint string) error {
	temporary := template + ".tmp.qcow2"
	_ = os.Remove(temporary)
	if err := fw.ExportCurrentOverlay(temporary); err != nil {
		return fmt.Errorf("export overlay: %w", err)
	}
	defer os.Remove(temporary)
	if !OverlayHasSnapshot(temporary, snapshotName) {
		return fmt.Errorf("exported overlay %s is missing snapshot %q", temporary, snapshotName)
	}
	if err := os.Rename(temporary, template); err != nil {
		return fmt.Errorf("replace template: %w", err)
	}
	if err := writeFingerprint(template, fingerprint); err != nil {
		return fmt.Errorf("write fingerprint: %w", err)
	}
	return nil
}

// pruneSupersededBaselines removes every cached baseline that shares
// the new template's tag and VM size but not its fingerprint.
//
// A failed listing or removal is left for the next prune, since a stale
// template is harmless beyond disk use. The size suffix sits outside the
// wildcarded fingerprint segment, so this never matches a baseline built
// for a different vCPU and RAM shape: a resized "up" must not evict the
// default-size baseline, or a concurrent one of another size, between
// this call and the pool copying it.
func pruneSupersededBaselines(baselineTemplate, fingerprint string, vmSize VMSize, log *zap.SugaredLogger) {
	sizeSuffix := vmSize.machineSuffix()
	dir := filepath.Dir(baselineTemplate)
	base := filepath.Base(baselineTemplate)
	prefix := strings.TrimSuffix(base, "-"+fingerprint[:16]+"-"+baselineTemplateVersion+sizeSuffix+".qcow2")
	if prefix == base {
		return
	}
	matches, err := filepath.Glob(filepath.Join(dir, prefix+"-*-"+baselineTemplateVersion+sizeSuffix+".qcow2"))
	if err != nil {
		return
	}
	for _, old := range matches {
		if old != baselineTemplate {
			_ = os.Remove(old)
			_ = os.Remove(old + ".sha256")
			log.Infof("Pruned stale baseline template %s", old)
		}
	}
}

func acquireTemplateLock(template string) (*os.File, error) {
	lock, err := os.OpenFile(template+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// CoreGuestArtifacts lists the host files shared by the lab preflight and
// the VM snapshot key before profile-specific inputs are added.
func CoreGuestArtifacts(projectRoot string) []string {
	buildDir := hostBuildDir(projectRoot)
	controlplaneDir := filepath.Join(buildDir, "controlplane")
	return []string{
		filepath.Join(buildDir, "dataplane", "yanet-dataplane"),
		filepath.Join(controlplaneDir, "yanet-controlplane"),
		filepath.Join(controlplaneDir, "libyanet_pdump_bpf.so.1"),
		filepath.Join(projectRoot, "subprojects", "dpdk", "usertools", "dpdk-devbind.py"),
	}
}

// baselineFingerprint keys a baseline template by everything its guest
// state captures: the configuration, the image, the build and, when the
// guest is provisioned, the provisioned template it starts from.
func baselineFingerprint(projectRoot, qemuImage, dataplane, controlplane, forward, route string, extraFiles []string, skipCommonConfig bool, vmSize VMSize, provisionFingerprint string) (string, error) {
	hash := sha256.New()
	for _, value := range []string{"dataplane", dataplane, "controlplane", controlplane, "forward", forward, "route", route, "skipCommonConfig", strconv.FormatBool(skipCommonConfig)} {
		_, _ = io.WriteString(hash, value)
		_, _ = io.WriteString(hash, "\x00")
	}
	// The default VM size adds no bytes to the baseline fingerprint.
	if sizeFingerprint := vmSize.fingerprint(); sizeFingerprint != "" {
		_, _ = io.WriteString(hash, "vmSize\x00"+sizeFingerprint+"\x00")
	}
	// An unprovisioned guest adds no bytes either, so its baseline keeps
	// the fingerprint it had before provisioning existed.
	if provisionFingerprint != "" {
		_, _ = io.WriteString(hash, "provision\x00"+provisionFingerprint+"\x00")
	}
	if err := imageFingerprint(hash, qemuImage); err != nil {
		return "", err
	}

	paths := CoreGuestArtifacts(projectRoot)
	for _, path := range extraFiles {
		if !filepath.IsAbs(path) {
			path = filepath.Join(projectRoot, path)
		}
		paths = append(paths, path)
	}
	for _, name := range CLIBinaryNames {
		paths = append(paths, filepath.Join(projectRoot, "target", "release", name))
	}
	plugins, err := filepath.Glob(filepath.Join(hostBuildDir(projectRoot), "modules", "*", "dataplane", "*_dp_plugin.so"))
	if err != nil {
		return "", err
	}
	paths = append(paths, plugins...)
	sort.Strings(paths)
	for _, path := range paths {
		if err := statFingerprint(hash, path); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// provisionedTemplateFingerprint keys a provisioned template by the guest
// image, the VM size, the provision key and the template versions alone.
//
// The build, its plugins and the baseline configuration stay out of it, so
// rebuilding them reuses the cached template. A new image or provision key
// replaces it, and so does a new booted or provisioned template version,
// since the template is captured from a booted guest.
func provisionedTemplateFingerprint(qemuImage, provisionKey string, vmSize VMSize) (string, error) {
	hash := sha256.New()
	_, _ = io.WriteString(hash, "provisionKey\x00"+provisionKey+"\x00")
	_, _ = io.WriteString(hash, "booted\x00"+filepath.Base(BootedImagePathFor(qemuImage, vmSize))+"\x00")
	_, _ = io.WriteString(hash, "provisionedVersion\x00"+provisionedTemplateVersion+"\x00")
	if sizeFingerprint := vmSize.fingerprint(); sizeFingerprint != "" {
		_, _ = io.WriteString(hash, "vmSize\x00"+sizeFingerprint+"\x00")
	}
	if err := imageFingerprint(hash, qemuImage); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// imageFingerprint records the guest image's resolved path, size and mtime.
func imageFingerprint(hash io.Writer, qemuImage string) error {
	image, err := os.Stat(qemuImage)
	if err != nil {
		return err
	}
	imagePath, err := filepath.EvalSymlinks(qemuImage)
	if err != nil {
		return err
	}
	_, _ = io.WriteString(hash, imagePath)
	_, _ = fmt.Fprintf(hash, "\x00%d\x00%d", image.Size(), image.ModTime().UnixNano())
	return nil
}

// statFingerprint records path, size, and mtime for O(1) fingerprint cost.
// Meson/cargo rebuilds update both size and mtime, so fingerprints change
// naturally. A manual same-size same-mtime replacement (for example `cp -p`
// of a binary) is not detected — rerun `meson compile` or delete the cached
// template to force re-baselining.
func statFingerprint(hash io.Writer, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano())
	return nil
}

func fingerprintMatches(baselineTemplate, want string) bool {
	data, err := os.ReadFile(baselineTemplate + ".sha256")
	return err == nil && string(data) == want
}

func invalidateFingerprint(baselineTemplate string) error {
	err := os.Remove(baselineTemplate + ".sha256")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func writeFingerprint(baselineTemplate, value string) error {
	temporary := baselineTemplate + ".sha256.tmp"
	if err := os.WriteFile(temporary, []byte(value), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, baselineTemplate+".sha256")
}

// configure writes the baseline config files, captures a "preyanet" fallback
// snapshot, then starts YANET and applies the common runtime configuration.
func (m *baselineSetup) configure(fw *TestFramework) error {
	// Write config files BEFORE starting YANET so the "preyanet" snapshot
	// captures them on disk without a running dataplane.
	if err := fw.CreateForwardConfig(m.forward); err != nil {
		return err
	}
	if err := fw.createGuestFile(fw.Paths.ConfigDir+"/route0.yaml", m.route); err != nil {
		return err
	}

	// Save "preyanet" snapshot: OS booted, binaries copied to /tmp/yanet,
	// config files written, 9P unmounted, no YANET running. Used as the
	// fallback source when baseline restore fails.
	if err := fw.SaveSnapshotKeepUnmounted("preyanet"); err != nil {
		return err
	}
	m.log.Info("Pre-yanet snapshot saved")

	// Remount 9P before starting YANET so host-backed logs remain available.
	if err := fw.Mount9P(); err != nil {
		return err
	}

	if err := fw.StartYANET(m.dataplane, m.controlplane); err != nil {
		return err
	}

	m.dumpMemoryDiagnostics(fw)

	if !m.skipCommonConfig {
		if _, err := fw.ExecuteCommands(fw.CommonConfigCommands()...); err != nil {
			return err
		}
	}
	if err := runProfileHooks(fw, m.afterStart, m.profileReady); err != nil {
		return err
	}

	return nil
}

// dumpMemoryDiagnostics logs guest memory and YANET process state, aiding
// diagnosis of allocation failures during baseline setup.
func (m *baselineSetup) dumpMemoryDiagnostics(fw *TestFramework) {
	diagCmds := []string{
		"echo '=== HUGEPAGES ===' && cat /proc/meminfo | grep -i huge",
		"echo '=== FREE ===' && free -h",
		"echo '=== PROCESS MEMORY ===' && ps aux | grep yanet",
		"echo '=== HUGEPAGE FILE ===' && ls -lh /dev/hugepages/yanet",
		"echo '=== DATAPLANE LOG ===' && cat /tmp/yanet/logs/yanet-dataplane.log",
		"echo '=== CONTROLPLANE LOG ===' && cat /tmp/yanet/logs/yanet-controlplane.log",
	}
	outputs, errs := fw.ExecuteCommandsSeparately(diagCmds...)
	for idx, cmd := range diagCmds {
		if errs[idx] != nil {
			m.log.Errorf("MEMORY DIAG: %s failed: %v", cmd, errs[idx])
			continue
		}
		m.log.Infof("MEMORY DIAG: %s\n%s\n---", cmd, outputs[idx])
	}
}
