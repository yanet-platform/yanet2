package lab_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type labPodManifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Labels map[string]string `yaml:"labels"`
	} `yaml:"metadata"`
	Spec struct {
		AutomountServiceAccountToken *bool             `yaml:"automountServiceAccountToken"`
		NodeSelector                 map[string]string `yaml:"nodeSelector"`
		SecurityContext              struct {
			RunAsNonRoot       *bool   `yaml:"runAsNonRoot"`
			RunAsUser          int64   `yaml:"runAsUser"`
			RunAsGroup         int64   `yaml:"runAsGroup"`
			FsGroup            int64   `yaml:"fsGroup"`
			SupplementalGroups []int64 `yaml:"supplementalGroups"`
			SeccompProfile     struct {
				Type string `yaml:"type"`
			} `yaml:"seccompProfile"`
		} `yaml:"securityContext"`
		Containers []struct {
			Name            string   `yaml:"name"`
			Image           string   `yaml:"image"`
			ImagePullPolicy string   `yaml:"imagePullPolicy"`
			Command         []string `yaml:"command"`
			Args            []string `yaml:"args"`
			StartupProbe    *struct {
				Exec struct {
					Command []string `yaml:"command"`
				} `yaml:"exec"`
				PeriodSeconds    int `yaml:"periodSeconds"`
				TimeoutSeconds   int `yaml:"timeoutSeconds"`
				FailureThreshold int `yaml:"failureThreshold"`
			} `yaml:"startupProbe"`
			SecurityContext struct {
				AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
				Privileged               *bool `yaml:"privileged"`
				ReadOnlyRootFilesystem   *bool `yaml:"readOnlyRootFilesystem"`
				Capabilities             struct {
					Drop []string `yaml:"drop"`
				} `yaml:"capabilities"`
			} `yaml:"securityContext"`
			Resources struct {
				Requests map[string]string `yaml:"requests"`
				Limits   map[string]string `yaml:"limits"`
			} `yaml:"resources"`
			VolumeMounts []struct {
				Name      string `yaml:"name"`
				MountPath string `yaml:"mountPath"`
			} `yaml:"volumeMounts"`
		} `yaml:"containers"`
		Volumes []struct {
			Name     string `yaml:"name"`
			EmptyDir *struct {
				SizeLimit string `yaml:"sizeLimit"`
			} `yaml:"emptyDir"`
		} `yaml:"volumes"`
	} `yaml:"spec"`
}

type labNetworkPolicy struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Spec       struct {
		PodSelector struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		} `yaml:"podSelector"`
		PolicyTypes []string `yaml:"policyTypes"`
		Ingress     []any    `yaml:"ingress"`
		Egress      []any    `yaml:"egress"`
	} `yaml:"spec"`
}

// spikeRepoRoot returns the repository root containing the spike artifacts.
func spikeRepoRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(filepath.Dir(filename))
}

// readSpikeManifestDocuments returns the Pod, NetworkPolicy, and raw manifest.
func readSpikeManifestDocuments(t *testing.T) (labPodManifest, labNetworkPolicy, string) {
	t.Helper()
	root := spikeRepoRoot(t)
	path := filepath.Join(root, "deploy", "lab-kubernetes.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var pod labPodManifest
	var policy labNetworkPolicy
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		var kind struct {
			Kind string `yaml:"kind"`
		}
		require.NoError(t, document.Decode(&kind))
		switch kind.Kind {
		case "Pod":
			require.NoError(t, document.Decode(&pod))
		case "NetworkPolicy":
			require.NoError(t, document.Decode(&policy))
		default:
			t.Fatalf("unexpected Kubernetes kind %q", kind.Kind)
		}
	}
	return pod, policy, string(data)
}

// Test_KubernetesManifest_RestrictedDirectQEMUContract verifies that the Pod
// keeps the direct-QEMU security, scheduling, and isolation contract.
func Test_KubernetesManifest_RestrictedDirectQEMUContract(t *testing.T) {
	pod, policy, raw := readSpikeManifestDocuments(t)

	require.Equal(t, "v1", pod.APIVersion)
	require.Equal(t, "Pod", pod.Kind)
	require.Equal(t, "yanet2-lab", pod.Metadata.Labels["app.kubernetes.io/name"])
	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, "lab", container.Name)
	require.Equal(t, "yanet2-lab:spike", container.Image)
	require.Equal(t, "Never", container.ImagePullPolicy)
	require.Empty(t, container.Command)
	require.Empty(t, container.Args)
	require.NotNil(t, container.StartupProbe)
	require.Equal(t, []string{"/bin/sh", "-ec", "test -r /dev/kvm && test -w /dev/kvm"}, container.StartupProbe.Exec.Command)
	require.Equal(t, 5, container.StartupProbe.PeriodSeconds)
	require.Equal(t, 2, container.StartupProbe.TimeoutSeconds)
	require.Equal(t, 12, container.StartupProbe.FailureThreshold)
	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.Equal(t, "linux", pod.Spec.NodeSelector["kubernetes.io/os"])
	require.Equal(t, "amd64", pod.Spec.NodeSelector["kubernetes.io/arch"])
	require.NotNil(t, pod.Spec.SecurityContext.RunAsNonRoot)
	require.True(t, *pod.Spec.SecurityContext.RunAsNonRoot)
	require.Equal(t, int64(10000), pod.Spec.SecurityContext.RunAsUser)
	require.Equal(t, int64(10000), pod.Spec.SecurityContext.RunAsGroup)
	require.Equal(t, int64(10000), pod.Spec.SecurityContext.FsGroup)
	require.Len(t, pod.Spec.SecurityContext.SupplementalGroups, 1)
	require.NotEqual(t, int64(0), pod.Spec.SecurityContext.SupplementalGroups[0])
	require.Equal(t, "RuntimeDefault", pod.Spec.SecurityContext.SeccompProfile.Type)

	require.NotNil(t, container.SecurityContext.AllowPrivilegeEscalation)
	require.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
	require.NotNil(t, container.SecurityContext.Privileged)
	require.False(t, *container.SecurityContext.Privileged)
	require.NotNil(t, container.SecurityContext.ReadOnlyRootFilesystem)
	require.True(t, *container.SecurityContext.ReadOnlyRootFilesystem)
	require.Contains(t, container.SecurityContext.Capabilities.Drop, "ALL")
	require.Equal(t, "1", container.Resources.Requests["devices.kubevirt.io/kvm"])
	require.Equal(t, "1", container.Resources.Limits["devices.kubevirt.io/kvm"])
	require.Contains(t, container.Resources.Requests, "ephemeral-storage")
	require.Contains(t, container.Resources.Limits, "ephemeral-storage")
	require.Len(t, pod.Spec.Volumes, 1)
	require.Equal(t, "tmp", pod.Spec.Volumes[0].Name)
	require.NotNil(t, pod.Spec.Volumes[0].EmptyDir)
	require.Equal(t, "8Gi", pod.Spec.Volumes[0].EmptyDir.SizeLimit)
	require.Len(t, container.VolumeMounts, 1)
	require.Equal(t, "/tmp", container.VolumeMounts[0].MountPath)

	require.Equal(t, "networking.k8s.io/v1", policy.APIVersion)
	require.Equal(t, "NetworkPolicy", policy.Kind)
	require.Equal(t, "yanet2-lab", policy.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"])
	require.ElementsMatch(t, []string{"Ingress", "Egress"}, policy.Spec.PolicyTypes)
	require.Empty(t, policy.Spec.Ingress)
	require.Empty(t, policy.Spec.Egress)

	for _, forbidden := range []string{
		"kind: Service",
		"hostPath:",
		"hostNetwork: true",
		"hostPID: true",
		"hostIPC: true",
		"automountServiceAccountToken: true",
	} {
		require.NotContains(t, raw, forbidden)
	}
}

// Test_KubernetesImage_IncludesLabRuntimeArtifacts verifies that the image
// contains the pinned Lab runtime inputs and rejects privileged execution.
func Test_KubernetesImage_IncludesLabRuntimeArtifacts(t *testing.T) {
	root := spikeRepoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "deploy", "lab.Dockerfile"))
	require.NoError(t, err)
	dockerfile := string(data)

	for _, required := range []string{
		"CGO_ENABLED=0 go build",
		"YANET_LAB_REQUIRE_KVM=1",
		"YANET_QEMU_IMAGE=/tmp/yanet2/tests/functional/yanet-test.qcow2",
		"ADD --checksum=sha256:b9af7890d3a5a9ae2db5780861412d42de96b9e69f9d047631eb81f0d48582a2",
		"qemu-system-x86",
		"qemu-utils",
		"openssh-client",
		"COPY build ./build",
		"COPY target/release ./target/release",
		"COPY tests/functional/*.qcow2 ./tests/functional/",
		"dpdk-devbind.py",
		"COPY deploy/lab-entrypoint.sh /usr/local/bin/lab-entrypoint",
		"USER 10000:10000",
	} {
		require.Contains(t, dockerfile, required)
	}
	require.False(t, strings.Contains(dockerfile, "--privileged"))

	dockerignore, err := os.ReadFile(filepath.Join(root, "deploy", "lab.Dockerfile.dockerignore"))
	require.NoError(t, err)
	require.Contains(t, string(dockerignore), "!subprojects/dpdk/")
	require.Contains(t, string(dockerignore), "!subprojects/dpdk/usertools/dpdk-devbind.py")

	entrypoint, err := os.ReadFile(filepath.Join(root, "deploy", "lab-entrypoint.sh"))
	require.NoError(t, err)
	require.Contains(t, string(entrypoint), "cp --reflink=auto --sparse=always")
	require.Contains(t, string(entrypoint), "export YANET_QEMU_IMAGE=\"$runtime_dir/yanet-test.qcow2\"")

	operators, err := os.ReadFile(filepath.Join(root, "lab", "operators.go"))
	require.NoError(t, err)
	require.Contains(t, string(operators), "/mnt/yanet2/bird.tar.gz")
	require.Contains(t, string(operators), "sha256sum -c -")
}
