package framework

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestBaselineTemplatePath(t *testing.T) {
	testCases := []struct {
		name        string
		qemuImage   string
		baselineTag string
		want        string
	}{
		{
			name:        "default baseline",
			qemuImage:   "/tmp/yanet-test.qcow2",
			baselineTag: baselineSnapshotName,
			want:        "/tmp/yanet-test-baseline-v10.qcow2",
		},
		{
			name:        "custom baseline",
			qemuImage:   "/tmp/yanet-test.qcow2",
			baselineTag: "nat64",
			want:        "/tmp/yanet-test-nat64-v10.qcow2",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := baselineTemplatePath(testCase.qemuImage, testCase.baselineTag); got != testCase.want {
				t.Errorf("baselineTemplatePath() = %q, want %q", got, testCase.want)
			}
		})
	}

	if baselineSnapshotName != "baseline" {
		t.Errorf("baseline snapshot name = %q, want %q", baselineSnapshotName, "baseline")
	}
}

func TestBootedTemplatePath(t *testing.T) {
	want := "/tmp/yanet-test-booted-v6.qcow2"
	if got := BootedImagePath("/tmp/yanet-test.qcow2"); got != want {
		t.Errorf("BootedImagePath() = %q, want %q", got, want)
	}
}

// Test_BaselineTemplatePathFor_SeparatesVMSizes verifies that a non-default
// size names its own baseline file.
//
// The suffix sits outside the fingerprint segment that pruning wildcards,
// while the default size keeps today's exact name.
func Test_BaselineTemplatePathFor_SeparatesVMSizes(t *testing.T) {
	custom := VMSize{CPUs: 4, Memory: "2G"}

	require.Equal(t, "/tmp/yanet-test-baseline-1111111111111111-v10-c4-m2G.qcow2",
		baselineTemplatePathFor("/tmp/yanet-test.qcow2", baselineSnapshotName+"-1111111111111111", custom))
	require.Equal(t, "/tmp/yanet-test-baseline-1111111111111111-v10.qcow2",
		baselineTemplatePathFor("/tmp/yanet-test.qcow2", baselineSnapshotName+"-1111111111111111", DefaultVMSize()))
}

// Test_SetupHarness_RequiresProvisionWithItsKey verifies that a provision
// hook and its key are refused one without the other, or without a baseline
// tag, before any VM starts.
func Test_SetupHarness_RequiresProvisionWithItsKey(t *testing.T) {
	cases := []struct {
		name      string
		config    HarnessConfig
		wantError string
	}{
		{
			name: "hook without key",
			config: HarnessConfig{
				BaselineTag: "provision",
				Provision:   func(*TestFramework) error { return nil },
			},
			wantError: "Provision and ProvisionKey must be set together",
		},
		{
			name: "key without hook",
			config: HarnessConfig{
				BaselineTag:  "provision",
				ProvisionKey: "install packages",
			},
			wantError: "Provision and ProvisionKey must be set together",
		},
		{
			name: "hook and key without tag",
			config: HarnessConfig{
				Provision:    func(*TestFramework) error { return nil },
				ProvisionKey: "install packages",
			},
			wantError: "requires a non-empty BaselineTag",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.config.PoolName = "provision"
			tc.config.ProjectRoot = t.TempDir()
			tc.config.QEMUImage = filepath.Join(tc.config.ProjectRoot, "missing.qcow2")

			_, _, err := SetupHarness(tc.config)

			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

// Test_ProvisionedTemplatePathFor_NamesFingerprintAndVMSize verifies that a
// provisioned template is named by its own snapshot, not by a baseline tag,
// with the size suffix after its version as a baseline's has.
func Test_ProvisionedTemplatePathFor_NamesFingerprintAndVMSize(t *testing.T) {
	fingerprint := strings.Repeat("1", 64)

	require.Equal(t, "/tmp/yanet-test-provisioned-1111111111111111-v1.qcow2",
		provisionedTemplatePathFor("/tmp/yanet-test.qcow2", fingerprint, DefaultVMSize()))
	require.Equal(t, "/tmp/yanet-test-provisioned-1111111111111111-v1-c4-m2G.qcow2",
		provisionedTemplatePathFor("/tmp/yanet-test.qcow2", fingerprint, VMSize{CPUs: 4, Memory: "2G"}))
}

// Test_PruneSupersededBaselines_KeepsOtherVMSizes verifies that pruning
// one VM size's stale baselines never removes another size's cached one.
//
// A resized "up" must not evict the default-size baseline, and a default
// "up" must not evict one built for a resized VM, since each loads only
// into a machine of the vCPU and RAM shape it was taken on.
func Test_PruneSupersededBaselines_KeepsOtherVMSizes(t *testing.T) {
	dir := t.TempDir()
	qemuImage := filepath.Join(dir, "yanet-test.qcow2")
	log := zap.NewNop().Sugar()
	customSize := VMSize{CPUs: 4, Memory: "2G"}

	staleDefault := baselineTemplatePathFor(qemuImage, baselineSnapshotName+"-1111111111111111", DefaultVMSize())
	staleCustom := baselineTemplatePathFor(qemuImage, baselineSnapshotName+"-2222222222222222", customSize)
	writeFingerprintTestFile(t, staleDefault)
	writeFingerprintTestFile(t, staleCustom)

	freshDefault := baselineTemplatePathFor(qemuImage, baselineSnapshotName+"-3333333333333333", DefaultVMSize())
	writeFingerprintTestFile(t, freshDefault)
	pruneSupersededBaselines(freshDefault, "3333333333333333", DefaultVMSize(), log)

	require.NoFileExists(t, staleDefault)
	require.FileExists(t, staleCustom)

	freshCustom := baselineTemplatePathFor(qemuImage, baselineSnapshotName+"-4444444444444444", customSize)
	writeFingerprintTestFile(t, freshCustom)
	pruneSupersededBaselines(freshCustom, "4444444444444444", customSize, log)

	require.NoFileExists(t, staleCustom)
	require.FileExists(t, freshDefault)
}

// Test_PruneSupersededBaselines_KeepsProvisionedTemplate verifies that
// replacing a baseline never removes the provisioned template it was built
// on, whatever the baseline's tag.
func Test_PruneSupersededBaselines_KeepsProvisionedTemplate(t *testing.T) {
	cases := []struct {
		name        string
		baselineTag string
	}{
		{name: "default baseline tag", baselineTag: baselineSnapshotName},
		{name: "custom baseline tag", baselineTag: "module-baseline"},
		{name: "baseline tag named like the provisioned snapshot", baselineTag: provisionedSnapshotName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qemuImage := filepath.Join(t.TempDir(), "yanet-test.qcow2")
			provisioned := provisionedTemplatePathFor(qemuImage, strings.Repeat("1", 64), DefaultVMSize())
			writeFingerprintTestFile(t, provisioned)
			stale := baselineTemplatePathFor(qemuImage, tc.baselineTag+"-2222222222222222", DefaultVMSize())
			writeFingerprintTestFile(t, stale)

			fresh := baselineTemplatePathFor(qemuImage, tc.baselineTag+"-3333333333333333", DefaultVMSize())
			writeFingerprintTestFile(t, fresh)
			pruneSupersededBaselines(fresh, "3333333333333333", DefaultVMSize(), zap.NewNop().Sugar())

			require.NoFileExists(t, stale)
			require.FileExists(t, provisioned)
		})
	}
}

// TestDefaultRouteConfig verifies that the baseline route0.yaml uses the
// wire's range-native "range: {start, end}" shape, not the retired "prefix"
// key, and that the IPv6 default route's "::" start is quoted -- an
// unquoted bare colon parses as a YAML mapping indicator, not string
// content.
func TestDefaultRouteConfig(t *testing.T) {
	config := DefaultRouteConfig()

	if strings.Contains(config, "prefix:") {
		t.Errorf("DefaultRouteConfig() must not use the retired prefix key: %s", config)
	}
	if !strings.Contains(config, `start: "0.0.0.0"`) || !strings.Contains(config, `end: "255.255.255.255"`) {
		t.Errorf("DefaultRouteConfig() missing IPv4 default range: %s", config)
	}
	if !strings.Contains(config, `start: "::"`) {
		t.Errorf("DefaultRouteConfig() must quote the IPv6 :: start: %s", config)
	}
	if !strings.Contains(config, `end: "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"`) {
		t.Errorf("DefaultRouteConfig() missing IPv6 default range end: %s", config)
	}
}

func TestStatFingerprintDetectsChangedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact")
	stamp := time.Unix(1, 0)

	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	first := sha256.New()
	if err := statFingerprint(first, path); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("large!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	second := sha256.New()
	if err := statFingerprint(second, path); err != nil {
		t.Fatal(err)
	}
	if string(first.Sum(nil)) == string(second.Sum(nil)) {
		t.Fatal("different-size artifact did not change fingerprint")
	}
}

func TestStatFingerprintDetectsChangedMtime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(path, []byte("same-size"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := sha256.New()
	if err := statFingerprint(first, path); err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(path, time.Unix(2, 0), time.Unix(2, 0)); err != nil {
		t.Fatal(err)
	}
	second := sha256.New()
	if err := statFingerprint(second, path); err != nil {
		t.Fatal(err)
	}
	if string(first.Sum(nil)) == string(second.Sum(nil)) {
		t.Fatal("same-size artifact with fresh mtime did not change fingerprint")
	}
}

// Test_InvalidateFingerprint_MakesCachedBaselineInvalid verifies that a failed
// preferred-template startup forces the next run to rebuild the baseline.
func Test_InvalidateFingerprint_MakesCachedBaselineInvalid(t *testing.T) {
	baselineTemplate := filepath.Join(t.TempDir(), "baseline.qcow2")
	require.NoError(t, writeFingerprint(baselineTemplate, "fingerprint"))
	require.True(t, fingerprintMatches(baselineTemplate, "fingerprint"))

	require.NoError(t, invalidateFingerprint(baselineTemplate))
	require.False(t, fingerprintMatches(baselineTemplate, "fingerprint"))
	require.NoError(t, invalidateFingerprint(baselineTemplate))
}

// Test_BaselineFingerprint_IncludesVMSize verifies that, for the same
// baseline inputs, only a non-default VM size changes the fingerprint.
func Test_BaselineFingerprint_IncludesVMSize(t *testing.T) {
	root, image := writeBaselineInputs(t)
	fingerprint := func(size VMSize) string {
		value, err := baselineFingerprint(root, image, "dp", "cp", "fwd", "route", nil, false, size, "")
		require.NoError(t, err)
		return value
	}
	legacyFingerprint, err := legacyBaselineFingerprint(root, image, "dp", "cp", "fwd", "route",
		[]string{"build/controlplane/libyanet_pdump_bpf.so.1"}, false,
	)
	require.NoError(t, err)

	require.Equal(t, legacyFingerprint, fingerprint(DefaultVMSize()))
	require.NotEqual(t, legacyFingerprint, fingerprint(VMSize{CPUs: 8, Memory: "16G"}))
}

// Test_BaselineFingerprint_IncludesProvisionFingerprint verifies that a
// provisioned guest's baseline changes with its provisioned template, while
// an unprovisioned one keeps the fingerprint it had before provisioning.
func Test_BaselineFingerprint_IncludesProvisionFingerprint(t *testing.T) {
	root, image := writeBaselineInputs(t)
	fingerprint := func(provisionFingerprint string) string {
		value, err := baselineFingerprint(root, image, "dp", "cp", "fwd", "route", nil, false, DefaultVMSize(), provisionFingerprint)
		require.NoError(t, err)
		return value
	}
	legacyFingerprint, err := legacyBaselineFingerprint(root, image, "dp", "cp", "fwd", "route",
		[]string{"build/controlplane/libyanet_pdump_bpf.so.1"}, false,
	)
	require.NoError(t, err)

	require.Equal(t, legacyFingerprint, fingerprint(""))
	require.NotEqual(t, fingerprint(""), fingerprint(strings.Repeat("a", 64)))
	require.NotEqual(t, fingerprint(strings.Repeat("a", 64)), fingerprint(strings.Repeat("b", 64)))
}

// Test_ProvisionedTemplateFingerprint_IgnoresBuildInputs verifies that a
// rebuilt binary, plugin or extra fingerprint file changes the baseline's
// fingerprint but keeps the provisioned template's.
func Test_ProvisionedTemplateFingerprint_IgnoresBuildInputs(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "dataplane binary", path: filepath.Join("build", "dataplane", "yanet-dataplane")},
		{name: "CLI binary", path: filepath.Join("target", "release", CLIBinaryNames[0])},
		{name: "module plugin", path: filepath.Join("build", "modules", "module", "dataplane", "libmodule_dp_plugin.so")},
		{name: "extra fingerprint file", path: filepath.Join("build", "modules", "module", "dataplane", "libmodule_dp.so")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, image := writeBaselineInputs(t)
			extraFiles := []string{filepath.Join("build", "modules", "module", "dataplane", "libmodule_dp.so")}
			for _, path := range append([]string{tc.path}, extraFiles...) {
				writeFingerprintTestFile(t, filepath.Join(root, path))
			}
			fingerprints := func() (string, string) {
				provisioned, err := provisionedTemplateFingerprint(image, "install packages", DefaultVMSize())
				require.NoError(t, err)
				baseline, err := baselineFingerprint(root, image, "dp", "cp", "fwd", "route", extraFiles, false, DefaultVMSize(), provisioned)
				require.NoError(t, err)
				return provisioned, baseline
			}
			provisionedBefore, baselineBefore := fingerprints()

			require.NoError(t, os.WriteFile(filepath.Join(root, tc.path), []byte("rebuilt"), 0o600))
			provisionedAfter, baselineAfter := fingerprints()

			require.NotEqual(t, baselineBefore, baselineAfter, "the baseline must notice the rebuild")
			require.Equal(t, provisionedBefore, provisionedAfter)
		})
	}
}

// Test_ProvisionedTemplateFingerprint_ChangesWithKeyAndImage verifies that
// a changed provision key, guest image or VM size replaces the provisioned
// template.
func Test_ProvisionedTemplateFingerprint_ChangesWithKeyAndImage(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, image string) (string, VMSize)
	}{
		{
			name: "changed provision key",
			change: func(t *testing.T, image string) (string, VMSize) {
				return "install other packages", DefaultVMSize()
			},
		},
		{
			name: "resized image",
			change: func(t *testing.T, image string) (string, VMSize) {
				info, err := os.Stat(image)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(image, []byte("rebuilt image"), 0o600))
				require.NoError(t, os.Chtimes(image, info.ModTime(), info.ModTime()))
				return "install packages", DefaultVMSize()
			},
		},
		{
			name: "image with a new mtime",
			change: func(t *testing.T, image string) (string, VMSize) {
				require.NoError(t, os.Chtimes(image, time.Unix(2, 0), time.Unix(2, 0)))
				return "install packages", DefaultVMSize()
			},
		},
		{
			name: "non-default VM size",
			change: func(t *testing.T, image string) (string, VMSize) {
				return "install packages", VMSize{CPUs: 4, Memory: "2G"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			image := filepath.Join(t.TempDir(), "image.qcow2")
			writeFingerprintTestFile(t, image)
			before, err := provisionedTemplateFingerprint(image, "install packages", DefaultVMSize())
			require.NoError(t, err)

			key, size := tc.change(t, image)
			after, err := provisionedTemplateFingerprint(image, key, size)
			require.NoError(t, err)

			require.NotEqual(t, before, after)
		})
	}
}

// writeBaselineInputs creates a project root holding every file the
// baseline fingerprint stats, without plugins, and returns it with the
// guest image inside it.
func writeBaselineInputs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	image := filepath.Join(root, "image.qcow2")
	for _, path := range []string{
		image,
		filepath.Join(root, "build", "dataplane", "yanet-dataplane"),
		filepath.Join(root, "build", "controlplane", "yanet-controlplane"),
		filepath.Join(root, "build", "controlplane", "libyanet_pdump_bpf.so.1"),
		filepath.Join(root, "subprojects", "dpdk", "usertools", "dpdk-devbind.py"),
	} {
		writeFingerprintTestFile(t, path)
	}
	for _, name := range CLIBinaryNames {
		writeFingerprintTestFile(t, filepath.Join(root, "target", "release", name))
	}
	return root, image
}

// legacyBaselineFingerprint hashes the baseline inputs without a VM size.
func legacyBaselineFingerprint(projectRoot, qemuImage, dataplane, controlplane, forward, route string, extraFiles []string, skipCommonConfig bool) (string, error) {
	hash := sha256.New()
	for _, value := range []string{"dataplane", dataplane, "controlplane", controlplane, "forward", forward, "route", route, "skipCommonConfig", strconv.FormatBool(skipCommonConfig)} {
		_, _ = io.WriteString(hash, value)
		_, _ = io.WriteString(hash, "\x00")
	}

	image, err := os.Stat(qemuImage)
	if err != nil {
		return "", err
	}
	imagePath, err := filepath.EvalSymlinks(qemuImage)
	if err != nil {
		return "", err
	}
	_, _ = io.WriteString(hash, imagePath)
	_, _ = io.WriteString(hash, fmt.Sprintf("\x00%d\x00%d", image.Size(), image.ModTime().UnixNano()))

	paths := []string{
		filepath.Join(projectRoot, "build", "dataplane", "yanet-dataplane"),
		filepath.Join(projectRoot, "build", "controlplane", "yanet-controlplane"),
		filepath.Join(projectRoot, "subprojects", "dpdk", "usertools", "dpdk-devbind.py"),
	}
	for _, path := range extraFiles {
		if !filepath.IsAbs(path) {
			path = filepath.Join(projectRoot, path)
		}
		paths = append(paths, path)
	}
	for _, name := range CLIBinaryNames {
		paths = append(paths, filepath.Join(projectRoot, "target", "release", name))
	}
	plugins, err := filepath.Glob(filepath.Join(projectRoot, "build", "modules", "*", "dataplane", "*_dp_plugin.so"))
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

// writeFingerprintTestFile creates a small file at path, including its
// parent directories, as a stat-based fingerprint input.
func writeFingerprintTestFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
}

func TestRunProfileHooks(t *testing.T) {
	startError := errors.New("start failed")
	readyError := errors.New("not ready")
	testCases := []struct {
		name       string
		startError error
		readyError error
		wantCalls  []string
		wantError  string
	}{
		{name: "success", wantCalls: []string{"start", "ready"}},
		{name: "start failure", startError: startError, wantCalls: []string{"start"}, wantError: "start profile: start failed"},
		{name: "readiness failure", readyError: readyError, wantCalls: []string{"start", "ready"}, wantError: "wait for profile readiness: not ready"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var calls []string
			err := runProfileHooks(
				&TestFramework{},
				func(*TestFramework) error {
					calls = append(calls, "start")
					return testCase.startError
				},
				func(*TestFramework) error {
					calls = append(calls, "ready")
					return testCase.readyError
				},
			)

			require.Equal(t, testCase.wantCalls, calls)
			if testCase.wantError == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, testCase.wantError)
			}
		})
	}
}

// Test_DataplaneConfig_ListsPluginObjects verifies that object types requested
// beside plugin modules are rendered as the dataplane's object list.
func Test_DataplaneConfig_ListsPluginObjects(t *testing.T) {
	config := DataplaneConfig(DataplaneOptions{
		PluginDir: "/opt/plugins",
		Modules:   []string{"plugin_module"},
		Objects:   []string{"plugin_store"},
	})

	require.Contains(t, config, "  plugin_dir: /opt/plugins\n  modules:\n    - plugin_module\n  objects:\n    - plugin_store\n")
}

// Test_DataplaneConfig_ListsObjectsWithoutPlugins verifies that object types
// are rendered as the dataplane's object list without a plugin directory.
func Test_DataplaneConfig_ListsObjectsWithoutPlugins(t *testing.T) {
	config := DataplaneConfig(DataplaneOptions{Objects: []string{"ring"}})

	require.Contains(t, config, "  loglevel: trace\n  objects:\n    - ring\n  instances:\n")
	require.NotContains(t, config, "plugin_dir")
}

// mebibytes returns the bytes of a size the dataplane configuration spells
// in MiB.
func mebibytes(t *testing.T, size string) uint64 {
	t.Helper()
	count, ok := strings.CutSuffix(size, " MiB")
	require.True(t, ok, "size %q is not in MiB", size)
	value, err := strconv.ParseUint(count, 10, 64)
	require.NoError(t, err)
	return value << 20
}

// imageHugepages returns the count of 2 MiB hugepages the test image
// reserves at boot, as its cloud-init configuration sets it.
func imageHugepages(t *testing.T) uint64 {
	t.Helper()
	data, err := os.ReadFile("../cloud-init-user-data.yaml")
	require.NoError(t, err)
	match := regexp.MustCompile(`vm\.nr_hugepages = (\d+)`).FindSubmatch(data)
	require.NotNil(t, match, "the image's hugepage reservation")
	count, err := strconv.ParseUint(string(match[1]), 10, 64)
	require.NoError(t, err)
	return count
}

// Test_DataplaneConfig_FitsHugepages verifies that the hugepages the test
// image reserves hold the DPDK memory and every instance's zones of each
// dataplane configuration the harness writes.
func Test_DataplaneConfig_FitsHugepages(t *testing.T) {
	cases := []struct {
		name    string
		options DataplaneOptions
	}{
		{name: "default configuration"},
		{name: "plugin-loading configuration", options: DataplaneOptions{PluginDir: "/tmp/plugins", Modules: []string{"module"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var config struct {
				Dataplane struct {
					DpdkMemory uint64 `yaml:"dpdk_memory"`
					Instances  []struct {
						DpMemory string `yaml:"dp_memory"`
						CpMemory string `yaml:"cp_memory"`
					} `yaml:"instances"`
				} `yaml:"dataplane"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(DataplaneConfig(tc.options)), &config))

			total := config.Dataplane.DpdkMemory << 20
			for _, instance := range config.Dataplane.Instances {
				total += mebibytes(t, instance.DpMemory) + mebibytes(t, instance.CpMemory)
			}
			require.LessOrEqual(t, total, imageHugepages(t)<<21, "the dataplane's hugepage memory")
		})
	}
}
