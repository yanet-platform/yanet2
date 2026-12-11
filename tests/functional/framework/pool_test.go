package framework

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Test_VMPool_Bootstrap_WaitsForLateMounts verifies that the cached boot image
// includes completed boot jobs even when the guest agent responds much earlier.
func Test_VMPool_Bootstrap_WaitsForLateMounts(t *testing.T) {
	image := os.Getenv("YANET_GUEST_LIFECYCLE_IMAGE")
	if image == "" {
		t.Skip("set YANET_GUEST_LIFECYCLE_IMAGE to run the real-VM boot test")
	}
	logger := zap.NewNop().Sugar()
	manager, err := NewQEMUManager("late-mount-setup", image, logger)
	require.NoError(t, err)
	manager.ForceStop()
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	_, err = manager.Start()
	require.NoError(t, err)
	require.NoError(t, manager.WaitForReady(time.Minute))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	require.NoError(t, manager.Services().WaitBoot(ctx))
	cli, err := NewCLIManager(manager)
	require.NoError(t, err)
	_, err = cli.ExecuteCommand(`mkdir -p /etc/systemd/system/mnt-target.mount.d
cat > /etc/systemd/system/late-mount.service <<'EOF'
[Unit]
After=qemu-guest-agent.service
[Service]
Type=oneshot
ExecStart=/bin/sh -c 'sleep 10; touch /run/boot-jobs-complete'
EOF
cat > /etc/systemd/system/mnt-target.mount.d/delay.conf <<'EOF'
[Unit]
Requires=late-mount.service
After=late-mount.service
EOF
sync`)
	require.NoError(t, err)
	directory := t.TempDir()
	delayedImage := filepath.Join(directory, "delayed.qcow2")
	require.NoError(t, manager.Guest().SaveSnapshot(ctx, func() error {
		if _, err := manager.SendMonitorCommand("stop"); err != nil {
			return err
		}
		copyError := copyFile(filepath.Join(manager.WorkDir, "overlay.qcow2"), delayedImage)
		_, resumeError := manager.SendMonitorCommand("cont")
		return errors.Join(copyError, resumeError)
	}))
	require.NoError(t, manager.Stop())
	pool, err := NewVMPool(1, "late-mount-bootstrap", delayedImage, filepath.Join(directory, "booted.qcow2"), "", "", false, logger)
	require.NoError(t, err)
	pool.ForceStop()
	t.Cleanup(func() { require.NoError(t, pool.Shutdown()) })
	require.NoError(t, pool.StartAll())
	framework := pool.Acquire()
	defer pool.Release(framework)
	_, err = framework.ExecuteCommand("test -f /run/boot-jobs-complete")
	require.NoError(t, err, "booted snapshot was captured before initial mount jobs completed")
}

func TestConfigureTemplateSetsGuestPathsForSelectedSnapshot(t *testing.T) {
	pool := &VMPool{
		vms: []*poolEntry{{
			manager: &QEMUManager{},
			fw:      &TestFramework{},
		}},
	}
	templateOverlay := "template.qcow2"

	testCases := []struct {
		name             string
		snapshotName     string
		expectedPaths    GuestPaths
		expectedCommands []string
	}{
		{
			name:             "baseline",
			snapshotName:     "baseline",
			expectedPaths:    LocalGuestPaths(),
			expectedCommands: []string{"/tmp/yanet/forward.yaml", "/tmp/yanet/config/route0.yaml"},
		},
		{
			name:             "versioned baseline",
			snapshotName:     "baseline-custom-v3",
			expectedPaths:    LocalGuestPaths(),
			expectedCommands: []string{"/tmp/yanet/forward.yaml", "/tmp/yanet/config/route0.yaml"},
		},
		{
			name:             "booted fallback",
			snapshotName:     BootedSnapshotName,
			expectedPaths:    DefaultGuestPaths(),
			expectedCommands: []string{"/mnt/config/forward.yaml", "/mnt/config/route0.yaml"},
		},
		{
			name:             "provisioned template before local storage",
			snapshotName:     provisionedSnapshotName,
			expectedPaths:    DefaultGuestPaths(),
			expectedCommands: []string{"/mnt/config/forward.yaml", "/mnt/config/route0.yaml"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pool.configureTemplate(templateOverlay, testCase.snapshotName)

			entry := pool.vms[0]
			if entry.manager.TemplateOverlay != templateOverlay {
				t.Errorf("template overlay = %q, want %q", entry.manager.TemplateOverlay, templateOverlay)
			}
			if entry.manager.TemplateSnapshotName != testCase.snapshotName {
				t.Errorf("template snapshot = %q, want %q", entry.manager.TemplateSnapshotName, testCase.snapshotName)
			}
			if entry.fw.Paths != testCase.expectedPaths {
				t.Errorf("guest paths = %#v, want %#v", entry.fw.Paths, testCase.expectedPaths)
			}

			commands := strings.Join(entry.fw.CommonConfigCommands(), "\n")
			for _, expectedCommand := range testCase.expectedCommands {
				if !strings.Contains(commands, expectedCommand) {
					t.Errorf("common configuration commands do not contain %q", expectedCommand)
				}
			}
		})
	}
}

// Test_ResolveCLIPaths_GuestStorageMode verifies that snapshot-backed guests
// use copied CLIs while booted guests use the shared mount.
func Test_ResolveCLIPaths_GuestStorageMode(t *testing.T) {
	command := "/mnt/target/release/yanet-cli-route list"

	local := &TestFramework{Paths: LocalGuestPaths()}
	if got, want := local.resolveCLIPaths(command), "/tmp/yanet/cli/yanet-cli-route list"; got != want {
		t.Errorf("resolveCLIPaths() = %q, want %q", got, want)
	}

	mounted := &TestFramework{Paths: DefaultGuestPaths()}
	if got := mounted.resolveCLIPaths(command); got != command {
		t.Errorf("resolveCLIPaths() = %q, want %q", got, command)
	}
}

func TestNewVMPoolUsesProvidedProjectRoot(t *testing.T) {
	root := t.TempDir()
	pool, err := newVMPool(1, "root-test", "image.qcow2", "", "", "", false, zap.NewNop().Sugar(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Shutdown() })

	if got := pool.vms[0].manager.ProjectDir; got != root {
		t.Fatalf("project directory = %q, want %q", got, root)
	}
}
