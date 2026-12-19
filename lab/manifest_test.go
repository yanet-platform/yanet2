package lab_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/lab"
)

func TestParseManifest(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "packet.pcap"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := lab.ParseManifest([]byte(`
version: 1
name: smoke
steps:
  - name: inspect
    argv: [yanet-cli, inspect]
probes:
  - name: packet
    ingress: 0
    egress: 1
    send: {pcap: packet.pcap}
    expect: {drop: true}
`), directory)
	if err != nil {
		t.Fatalf("ParseManifest() error = %v", err)
	}
	if manifest.Name != "smoke" || len(manifest.Probes) != 1 {
		t.Fatalf("unexpected manifest: %#v", manifest)
	}
}

func TestParseManifestRejectsUnknownFields(t *testing.T) {
	_, err := lab.ParseManifest([]byte("version: 1\nname: smoke\nunknown: true\n"), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("expected schema error, got %v", err)
	}
}

func TestParseManifestRejectsTraversal(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		errText  string
	}{
		{name: "relative", manifest: "version: 1\nname: smoke\nboot:\n  dataplane: ../secret\n", errText: "escapes"},
		{name: "absolute", manifest: "version: 1\nname: smoke\nboot:\n  dataplane: /etc/passwd\n", errText: "relative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lab.ParseManifest([]byte(tc.manifest), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.errText) {
				t.Fatalf("expected %q error, got %v", tc.errText, err)
			}
		})
	}
}

func TestParseManifestRejectsSymlinkTraversal(t *testing.T) {
	directory := t.TempDir()
	outside := filepath.Join(t.TempDir(), "packet.pcap")
	if err := os.WriteFile(outside, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(directory, "packet.pcap")); err != nil {
		t.Fatal(err)
	}
	_, err := lab.ParseManifest([]byte("version: 1\nname: smoke\nprobes:\n  - name: packet\n    ingress: 0\n    egress: 1\n    send: {pcap: packet.pcap}\n    expect: {drop: true}\n"), directory)
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symlink traversal error, got %v", err)
	}
}

func TestParseManifestRejectsDuplicateNames(t *testing.T) {
	_, err := lab.ParseManifest([]byte(`
version: 1
name: smoke
steps:
  - name: duplicate
    argv: ["true"]
  - name: duplicate
    argv: ["false"]
`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate name error, got %v", err)
	}
}

func TestParseManifestRejectsNonPositiveDurations(t *testing.T) {
	for _, value := range []string{"0s", "-1s"} {
		t.Run(value, func(t *testing.T) {
			_, err := lab.ParseManifest([]byte("version: 1\nname: smoke\nsteps:\n  - name: wait\n    argv: [\"true\"]\n    timeout: "+value+"\n"), t.TempDir())
			require.Error(t, err)
		})
	}
}

func TestBuiltInManifestsLoad(t *testing.T) {
	for _, name := range []string{"forward-route", "decap", "nat64", "l3b-options", "unrdup-a7", "unrdup-a7-samepath", "l3b-five-reals", "l3b-ha"} {
		t.Run(name, func(t *testing.T) {
			if _, err := lab.LoadManifest(filepath.Join("scenarios", name, "manifest.yaml")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Test_L3bOptions_ManifestMatchesTheGenerator verifies that the option
// vectors of the l3b-options scene are declared twice and that the two
// declarations agree: the fixture generator names every frame it writes and
// whether the admission drops it, and the scene manifest names the probes.
// A vector added to one and forgotten in the other fails silently otherwise.
func Test_L3bOptions_ManifestMatchesTheGenerator(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("scenarios", "fixtures", "generate.go"))
	require.NoError(t, err)
	block := regexp.MustCompile(
		`(?s)var l3bOptionVectorDrops = map\[string\]bool\{(.*?)\n\}`,
	).FindStringSubmatch(string(source))
	require.Len(t, block, 2, "the generator has no l3bOptionVectorDrops map")
	declared := map[string]bool{}
	for _, match := range regexp.MustCompile(`"([a-z0-9-]+)"\s*:\s*(true|false)\s*,?`).FindAllStringSubmatch(block[1], -1) {
		declared[match[1]] = match[2] == "true"
	}
	require.NotEmpty(t, declared)

	manifest, err := lab.LoadManifest(filepath.Join("scenarios", "l3b-options", "manifest.yaml"))
	require.NoError(t, err)
	probes := map[string]lab.Probe{}
	for _, probe := range manifest.Probes {
		probes[probe.Name] = probe
	}
	require.Len(t, probes, len(manifest.Probes), "the probe names must be unique")

	used := map[string]bool{}
	for name, drop := range declared {
		suffix := "-replies"
		if drop {
			suffix = "-drops"
		}
		probe, ok := probes[name+suffix]
		require.True(t, ok, "the manifest has no probe for the %s vector", name)
		require.Equal(t, drop, probe.Expect.Drop, "the %s vector disagrees with the manifest", name)
		// The probe must exercise the fixture of its own vector.
		require.Equal(t, name+".pcap", probe.Send.PCAP, "the %s probe sends another frame", name)
		require.FileExists(t, filepath.Join("scenarios", "l3b-options", probe.Send.PCAP), "the %s probe sends a fixture the scene does not carry", name)
		used[probe.Send.PCAP] = true
		if drop {
			require.Empty(t, probe.Expect.PCAP, "the %s probe drops but expects an egress", name)
		} else {
			require.Equal(t, "expected-"+name+".pcap", probe.Expect.PCAP, "the %s probe expects another frame", name)
			require.FileExists(t, filepath.Join("scenarios", "l3b-options", probe.Expect.PCAP), "the %s probe expects a fixture the scene does not carry", name)
			used[probe.Expect.PCAP] = true
		}
		delete(probes, name+suffix)
	}
	require.Empty(t, probes, "the manifest has probes the generator does not declare")

	// A fixture left behind by a withdrawn vector would otherwise stay
	// unnoticed: every file of the scene belongs to a probe.
	files, err := filepath.Glob(filepath.Join("scenarios", "l3b-options", "*.pcap"))
	require.NoError(t, err)
	for _, file := range files {
		name := filepath.Base(file)
		require.True(t, used[name], "the scene carries the fixture %s, which no probe uses", name)
	}
}

func TestTransformationScenariosUseLabExtension(t *testing.T) {
	for _, name := range []string{"decap", "nat64"} {
		t.Run(name, func(t *testing.T) {
			manifest, err := lab.LoadManifest(filepath.Join("scenarios", name, "manifest.yaml"))
			require.NoError(t, err)
			require.NotEmpty(t, manifest.Probes)
			var arguments []string
			for _, step := range manifest.Steps {
				arguments = append(arguments, step.Argv...)
			}
			joined := strings.Join(arguments, " ")
			require.Contains(t, joined, "--name=fn:lab")
			require.NotContains(t, joined, "--name=test")
		})
	}
}
