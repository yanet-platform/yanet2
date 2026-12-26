package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/lab"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
	"golang.org/x/sync/errgroup"
)

type recordingManifestRuntime struct {
	lab.ManifestRuntime
	restoreSnapshot string
	restoreError    error
	captureTimeout  time.Duration
	captureCalls    int
	commandCalls    int
	commandTimeout  time.Duration
}

func (m *recordingManifestRuntime) RestoreClean(snapshot string) error {
	m.restoreSnapshot = snapshot
	return m.restoreError
}

func (m *recordingManifestRuntime) SendPacketAndCaptureAllUnfiltered(
	_ int,
	_ int,
	_ []byte,
	timeout time.Duration,
) ([][]byte, error) {
	m.captureCalls++
	m.captureTimeout = timeout
	return nil, nil
}

func (m *recordingManifestRuntime) ExecuteCommandWithTimeout(_ string, timeout time.Duration) (string, error) {
	m.commandCalls++
	m.commandTimeout = timeout
	return "", nil
}

func TestValidSessionName(t *testing.T) {
	for _, name := range []string{"default", "experiment-1", "lab.v2"} {
		if !validSessionName(name) {
			t.Errorf("validSessionName(%q) = false", name)
		}
	}
	for _, name := range []string{"", ".", "..", "../escape", "/tmp/lab", "two words"} {
		if validSessionName(name) {
			t.Errorf("validSessionName(%q) = true", name)
		}
	}
	// Names that would push supervisor.sock past sun_path on darwin.
	longName := strings.Repeat("a", maxSessionNameLen+1)
	if validSessionName(longName) {
		t.Errorf("validSessionName(%d-char) = true, want false for sun_path", len(longName))
	}
}

func TestRootDigest(t *testing.T) {
	// First 12 hex chars of sha256 are an AC contract: the runtime
	// directory namespace is keyed by this prefix.
	const root = "/yanet2-fixture-root"
	got := rootDigest(root)
	sum := sha256.Sum256([]byte(root))
	want := fmt.Sprintf("%x", sum[:6])
	if got != want {
		t.Errorf("rootDigest(%q) = %q, want sha256 prefix %q", root, got, want)
	}
	if len(got) != 12 {
		t.Errorf("rootDigest length = %d, want 12", len(got))
	}
}

func TestSSHKeygenCleanErrorWhenMissing(t *testing.T) {
	prev := lookupKeygen
	t.Cleanup(func() { lookupKeygen = prev })
	lookupKeygen = func() (string, error) {
		return "", errors.New("ssh-keygen: not in PATH")
	}
	_, err := ensureSSHKey(t.TempDir())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "ssh-keygen not found") {
		t.Errorf("error %q does not mention missing ssh-keygen", err.Error())
	}
}

func TestResolveProjectRootWalksToCanonicalGoMod(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested", "work")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lab\n"), 0o644))

	got, err := resolveProjectRoot(nested)
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestResolveProjectRootAcceptsSystemPrefixAlias(t *testing.T) {
	resolvedPrefix, err := filepath.EvalSymlinks(string(filepath.Separator) + "var")
	if err != nil || resolvedPrefix == string(filepath.Separator)+"var" {
		t.Skip("host has no /var prefix alias")
	}
	canonicalRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	privateVar := string(filepath.Separator) + "private" + string(filepath.Separator) + "var" + string(filepath.Separator)
	if !strings.HasPrefix(canonicalRoot, privateVar) {
		t.Skip("temporary directory is not under /private/var")
	}
	logicalRoot := string(filepath.Separator) + "var" + string(filepath.Separator) + strings.TrimPrefix(canonicalRoot, privateVar)
	require.NoError(t, os.WriteFile(filepath.Join(canonicalRoot, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	logicalStart := filepath.Join(logicalRoot, "nested")
	require.NoError(t, os.Mkdir(filepath.Join(canonicalRoot, "nested"), 0o755))

	got, err := resolveProjectRoot(logicalStart)
	require.NoError(t, err)
	require.Equal(t, canonicalRoot, got)
}

func TestResolveProjectRootReportsMissingGoMod(t *testing.T) {
	start, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	_, err = resolveProjectRoot(start)
	require.EqualError(t, err, "cannot find go.mod walking up from "+start)
}

func TestResolveProjectRootRejectsIntermediateSymlinkAcrossRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "go.mod"), []byte("module example.com/outside\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "nested"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsSymlinkEscapeAndReentry(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "real", "nested"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(root, "real", "nested"), filepath.Join(outside, "nested")))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsExternalSymlinkWithoutLogicalGoMod(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.WriteFile(filepath.Join(outside, "go.mod"), []byte("module example.com/outside\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "nested"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsGoModBelowExternalSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.Mkdir(filepath.Join(outside, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "nested", "go.mod"), []byte("module example.com/outside\n"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsSymlinkWithoutGoMod(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.Mkdir(filepath.Join(outside, "nested"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsSymlinkedGoModThroughExternalSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	marker := t.TempDir()
	start := filepath.Join(root, "link", "nested")
	require.NoError(t, os.WriteFile(filepath.Join(marker, "go.mod"), []byte("module example.com/outside\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(marker, "go.mod"), filepath.Join(outside, "go.mod")))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "nested"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsDanglingGoModSymlink(t *testing.T) {
	root := t.TempDir()
	start := filepath.Join(root, "nested")
	require.NoError(t, os.Mkdir(start, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(root, "missing-go.mod"), filepath.Join(root, "go.mod")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootRejectsSymlinkedGoMod(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	start := filepath.Join(root, "nested")
	require.NoError(t, os.Mkdir(start, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(root, "go.mod")))

	_, err := resolveProjectRoot(start)
	require.EqualError(t, err, "project root is not canonical; resolve symlinks before running")
}

func TestResolveProjectRootCachesResult(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(firstRoot, "go.mod"), []byte("module example.com/first\n"), 0o644))

	projectRootCache = projectRootState{}
	t.Cleanup(func() { projectRootCache = projectRootState{} })

	t.Chdir(firstRoot)
	got, err := projectRoot()
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(firstRoot)
	require.NoError(t, err)
	require.Equal(t, want, got)

	t.Chdir(secondRoot)
	got, err = projectRoot()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestCollectDoctorReportChecksRequiredToolsSeparately(t *testing.T) {
	root := prepareDoctorFiles(t)
	image := filepath.Join(root, "yanet-test.qcow2")
	toolPaths := map[string]string{
		"go":                 "/usr/bin/go",
		"just":               "/usr/bin/just",
		"qemu-system-x86_64": "/usr/bin/qemu-system-x86_64",
		"qemu-img":           "/usr/bin/qemu-img",
		"ssh":                "/usr/bin/ssh",
		"ssh-keygen":         "/usr/bin/ssh-keygen",
	}
	report := collectDoctorReport(doctorConfig{
		Root:       root,
		Image:      image,
		ImageCheck: readableRegularFile,
		LookPath: func(name string) (string, error) {
			if name == "qemu-system-x86_64" {
				return "", errors.New("tool missing")
			}
			return toolPaths[name], nil
		},
		Platform:     "darwin",
		KVMAvailable: func() bool { return false },
	})

	require.False(t, report.OK)
	require.Equal(t, doctorStatusFailed, doctorCheckStatus(report, "tool:qemu-system-x86_64"))
	require.Equal(t, doctorStatusOK, doctorCheckStatus(report, "tool:qemu-img"))
	require.Equal(t, doctorStatusOK, doctorCheckStatus(report, "qemu-image"))
	require.Equal(t, doctorStatusOK, doctorCheckStatus(report, "artifact:build/controlplane/libyanet_pdump_bpf.so.1"))
	kvm := doctorCheckFor(report, "kvm")
	require.Equal(t, doctorStatusWarning, kvm.Status)
	require.Contains(t, kvm.Reason, "TCG fallback")
}

func TestCollectDoctorReportReportsImageAndArtifactFailures(t *testing.T) {
	root := prepareDoctorFiles(t)
	image := filepath.Join(root, "yanet-test.qcow2")
	require.NoError(t, os.Chmod(image, 0o000))
	compiler := filepath.Join(root, "build", "controlplane", "libyanet_pdump_bpf.so.1")
	require.NoError(t, os.Remove(compiler))
	operatorArtifact := filepath.Join(root, "build", "operators", "route", "yanet-route-operator")
	operatorCLI := filepath.Join(root, "target", "release", "yanet-cli-ready")
	emptyArtifact := filepath.Join(root, "target", "release", "yanet-cli")
	require.NoError(t, os.Remove(operatorArtifact))
	require.NoError(t, os.WriteFile(operatorCLI, []byte("not an executable"), 0o755))
	require.NoError(t, os.WriteFile(emptyArtifact, nil, 0o755))

	report := collectDoctorReport(doctorConfig{
		Root:         root,
		Image:        image,
		ImageCheck:   readableRegularFile,
		LookPath:     func(string) (string, error) { return "/usr/bin/tool", nil },
		Platform:     "linux",
		KVMAvailable: func() bool { return false },
	})

	require.False(t, report.OK)
	imageCheck := doctorCheckFor(report, "qemu-image")
	require.Equal(t, doctorStatusFailed, imageCheck.Status)
	require.Contains(t, imageCheck.Reason, image)
	require.Equal(t, doctorStatusFailed, doctorCheckStatus(report, "artifact:build/controlplane/libyanet_pdump_bpf.so.1"))
	operatorCheck := doctorCheckFor(report, "artifact:build/operators/route/yanet-route-operator")
	require.Equal(t, doctorStatusFailed, operatorCheck.Status)
	require.Contains(t, operatorCheck.Reason, "candidate source: build/operators/")
	cliCheck := doctorCheckFor(report, "artifact:target/release/yanet-cli-ready")
	require.Equal(t, doctorStatusFailed, cliCheck.Status)
	require.Contains(t, cliCheck.Reason, "file is not ELF")
	emptyCheck := doctorCheckFor(report, "artifact:target/release/yanet-cli")
	require.Equal(t, doctorStatusFailed, emptyCheck.Status)
	require.Contains(t, emptyCheck.Reason, "file is empty")
	require.Equal(t, doctorStatusWarning, doctorCheckStatus(report, "kvm"))
}

func TestValidateQEMUImageIncludesCommandDiagnostics(t *testing.T) {
	root := t.TempDir()
	image := filepath.Join(root, "yanet-test.qcow2")
	tool := filepath.Join(root, "qemu-img")
	require.NoError(t, os.WriteFile(image, []byte("image"), 0o600))
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\nprintf 'invalid image metadata\\n' >&2\nexit 1\n"), 0o755))
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := validateQEMUImage(image)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid image metadata")
}

func TestValidateGuestArtifactRequiresGuestArchitecture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact")
	header := validELFHeader()
	header[4] = byte(elf.ELFCLASS32)
	require.NoError(t, os.WriteFile(path, header, 0o755))
	err := validateGuestArtifact(path)
	require.ErrorContains(t, err, "64-bit")

	header = validELFHeader()
	binary.LittleEndian.PutUint16(header[18:], uint16(elf.EM_AARCH64))
	require.NoError(t, os.WriteFile(path, header, 0o755))
	err = validateGuestArtifact(path)
	require.ErrorContains(t, err, "x86_64")

	header = validELFHeader()
	binary.LittleEndian.PutUint16(header[16:], uint16(elf.ET_REL))
	require.NoError(t, os.WriteFile(path, header, 0o755))
	err = validateGuestArtifact(path)
	require.ErrorContains(t, err, "runnable")

	header = validELFHeader()
	binary.LittleEndian.PutUint16(header[16:], uint16(elf.ET_DYN))
	require.NoError(t, os.WriteFile(path, header, 0o755))
	require.NoError(t, validateGuestArtifact(path))

	libraryPath := filepath.Join(t.TempDir(), "libexample.so.1")
	require.NoError(t, os.WriteFile(libraryPath, validELFHeader(), 0o644))
	require.ErrorContains(t, validateGuestArtifact(libraryPath), "shared object")

	header = validELFHeader()
	header[5] = byte(elf.ELFDATA2MSB)
	binary.BigEndian.PutUint16(header[16:], uint16(elf.ET_EXEC))
	binary.BigEndian.PutUint16(header[18:], uint16(elf.EM_X86_64))
	binary.BigEndian.PutUint32(header[20:], uint32(elf.EV_CURRENT))
	require.NoError(t, os.WriteFile(path, header, 0o755))
	err = validateGuestArtifact(path)
	require.ErrorContains(t, err, "little-endian")

	scriptPath := filepath.Join(t.TempDir(), "dpdk-devbind.py")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!\n"), 0o755))
	err = validateGuestArtifact(scriptPath)
	require.ErrorContains(t, err, "no interpreter")
}

func TestDoctorReportJSONHasCheckStatusAndReason(t *testing.T) {
	report := doctorReport{
		OK:     true,
		Checks: []doctorCheck{{Name: "kvm", Status: doctorStatusWarning, Reason: "KVM unavailable; using TCG fallback"}},
	}
	data, err := json.Marshal(report)
	require.NoError(t, err)
	var decoded struct {
		Checks []map[string]string `json:"checks"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Len(t, decoded.Checks, 1)
	require.Equal(t, "kvm", decoded.Checks[0]["name"])
	require.Equal(t, doctorStatusWarning, decoded.Checks[0]["status"])
	require.NotEmpty(t, decoded.Checks[0]["reason"])
}

func TestDoctorAccelerationCheckMissingKVMIsWarning(t *testing.T) {
	check := doctorAccelerationCheck("linux", func() bool { return false })
	require.Equal(t, doctorStatusWarning, check.Status)
	require.Contains(t, check.Reason, "TCG fallback")

	check = doctorAccelerationCheck("darwin", func() bool { return true })
	require.Equal(t, doctorStatusWarning, check.Status)
	require.Contains(t, check.Reason, "TCG fallback")
}

func prepareDoctorFiles(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	image := filepath.Join(root, "yanet-test.qcow2")
	require.NoError(t, os.WriteFile(image, []byte("image"), 0o600))
	for _, path := range lab.RequiredArtifacts(root) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		contents := validELFHeader()
		mode := os.FileMode(0o755)
		if strings.HasSuffix(path, ".py") {
			contents = []byte("#!/u")
		} else if strings.Contains(filepath.Base(path), ".so.") {
			binary.LittleEndian.PutUint16(contents[16:], uint16(elf.ET_DYN))
			mode = 0o644
		}
		require.NoError(t, os.WriteFile(path, contents, mode))
	}
	return root
}

func validELFHeader() []byte {
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	binary.LittleEndian.PutUint16(header[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(header[18:], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(header[20:], uint32(elf.EV_CURRENT))
	return header
}

func doctorCheckFor(report doctorReport, name string) doctorCheck {
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	return doctorCheck{}
}

func doctorCheckStatus(report doctorReport, name string) string {
	return doctorCheckFor(report, name).Status
}

func TestRootCommandHasUpSubcommand(t *testing.T) {
	application := newApplication()
	command := application.command()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(nil)

	require.NoError(t, command.Execute())
	found := false
	for _, sub := range command.Commands() {
		if sub.Name() == "up" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("root command has no 'up' subcommand")
	}
}

func TestExecCommandConsumesSeparator(t *testing.T) {
	command := newApplication().execCommand()
	var got []string
	command.RunE = func(_ *cobra.Command, args []string) error {
		got = args
		return nil
	}
	command.SetArgs([]string{"--", "printf", "--value"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "printf" || got[1] != "--value" {
		t.Fatalf("args = %#v", got)
	}
}

func TestSessionPathsSeparateCheckouts(t *testing.T) {
	first, _, err := sessionPathsForRoot("/tmp/first/yanet2", "default")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := sessionPathsForRoot("/tmp/second/yanet2", "default")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("session paths collide: %q", first)
	}
}

func TestStartupTimeoutIncludesColdBootstrapBudget(t *testing.T) {
	t.Setenv("YANET_VM_READY_TIMEOUT", "5m")
	require.Equal(t, 15*time.Minute, startupTimeout())
}

func TestStartupFailureIncludesLastStatusError(t *testing.T) {
	err := startupFailure("operator profile is not ready", "/tmp/supervisor.log")
	require.EqualError(t, err, "lab did not start: operator profile is not ready; see /tmp/supervisor.log")
}

func TestStartupStatusErrorDropsBusy(t *testing.T) {
	require.Equal(t, "", startupStatusError("", labBusyError))
	require.Equal(t, "operator profile is not ready", startupStatusError("", "operator profile is not ready"))
	require.Equal(t, "operator profile is not ready", startupStatusError("operator profile is not ready", labBusyError))
	require.Equal(t, "baseline snapshot missing; run up again", startupStatusError("operator profile is not ready", "baseline snapshot missing; run up again"))
}

func TestExitedDuringStartupError(t *testing.T) {
	processErr := errors.New("exit status 1")
	logPath := "/tmp/supervisor.log"

	t.Run("free lock produces generic error", func(t *testing.T) {
		dir := t.TempDir()
		err := exitedDuringStartupError(dir, nil, processErr, logPath)
		require.EqualError(t, err, "lab supervisor exited during startup: exit status 1; see /tmp/supervisor.log")
	})

	t.Run("held lock produces exact busy error", func(t *testing.T) {
		dir := t.TempDir()
		holder, err := os.OpenFile(filepath.Join(dir, "supervisor.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		require.NoError(t, err)
		defer holder.Close()
		require.NoError(t, syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
		err = exitedDuringStartupError(dir, nil, processErr, logPath)
		require.EqualError(t, err, labBusyError)
	})

	t.Run("session path error bypasses probe", func(t *testing.T) {
		err := exitedDuringStartupError("", errors.New("invalid session path"), processErr, logPath)
		require.EqualError(t, err, "lab supervisor exited during startup: exit status 1; see /tmp/supervisor.log")
	})
}

func TestHandleRuntimeConnectionReturnsBusyWhileStarting(t *testing.T) {
	for _, action := range []string{"status", "reset", "exec", "shell", "serial", "report", "manifest"} {
		t.Run(action, func(t *testing.T) {
			runtime := &sessionRuntime{Ready: make(chan struct{}), State: &supervisor{}}
			server, client := net.Pipe()
			defer client.Close()
			go handleRuntimeConnection(server, t.TempDir(), runtime, func() {})
			require.NoError(t, json.NewEncoder(client).Encode(request{Action: action}))
			var reply response
			require.NoError(t, decodeReply(client, &reply))
			require.False(t, reply.OK)
			require.Equal(t, labBusyError, reply.Error)
		})
	}
}

func TestHandleRuntimeConnectionIncludesProtocolVersion(t *testing.T) {
	runtime := &sessionRuntime{Ready: make(chan struct{}), State: &supervisor{}}
	server, client := net.Pipe()
	defer client.Close()
	go handleRuntimeConnection(server, t.TempDir(), runtime, func() {})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "status"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
	require.Equal(t, 0, reply.Protocol)
}

func TestRequestTimeoutMatchesActionBudget(t *testing.T) {
	assert.Equal(t, 5*time.Minute, supervisorExecTimeout)
	fast := []string{"shell", "serial"}
	for _, action := range fast {
		require.Equal(t, supervisorRequestTimeout, requestTimeout(action), "fast action %q", action)
	}
	assert.Equal(t, supervisorStatusTimeout, requestTimeout("status"))
	assert.Greater(t, requestTimeout("status"), 30*time.Second)
	assert.Equal(t, supervisorStatusTimeout, requestTimeout("report"))
	assert.Equal(t, supervisorManifestTimeout+30*time.Second, requestTimeout("manifest"))
	assert.Equal(t, supervisorExecTimeout+30*time.Second, requestTimeout("exec"))
	assert.Equal(t, supervisorResetTimeout+30*time.Second, requestTimeout("reset"))
	assert.Equal(t, supervisorShutdownTimeout, requestTimeout("down"))
}

// Test_DeadlineManifestRuntime_RestoresGuestShell verifies that shell access
// is prepared after snapshot rollback, and that either failure stops boot.
func Test_DeadlineManifestRuntime_RestoresGuestShell(t *testing.T) {
	snapshotFailure := errors.New("snapshot unavailable")
	shellFailure := errors.New("SSH setup failed")
	for _, tc := range []struct {
		name          string
		restoreError  error
		shellError    error
		wantError     error
		wantShellCall bool
	}{
		{name: "successful rollback reinstalls guest access", wantShellCall: true},
		{name: "failed rollback does not touch guest access", restoreError: snapshotFailure, wantError: snapshotFailure},
		{name: "failed guest access is reported", shellError: shellFailure, wantError: shellFailure, wantShellCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recordingRuntime := &recordingManifestRuntime{restoreError: tc.restoreError}
			shellCalled := false
			runtime := &deadlineManifestRuntime{
				ManifestRuntime: recordingRuntime,
				restoreGuestShell: func() error {
					require.Equal(t, "preyanet", recordingRuntime.restoreSnapshot)
					shellCalled = true
					return tc.shellError
				},
			}
			require.ErrorIs(t, runtime.RestoreClean("preyanet"), tc.wantError)
			require.Equal(t, tc.wantShellCall, shellCalled)
		})
	}
}

// Test_DeadlineManifestRuntime_LongCaptureUsesRemainingBudget verifies that a
// packet capture cannot outlive the server-side manifest deadline.
func Test_DeadlineManifestRuntime_LongCaptureUsesRemainingBudget(t *testing.T) {
	recordingRuntime := &recordingManifestRuntime{}
	deadline := time.Now().Add(time.Hour)
	runtime := &deadlineManifestRuntime{
		ManifestRuntime: recordingRuntime,
		deadline:        deadline,
	}

	beforeCapture := time.Now()
	_, err := runtime.SendPacketAndCaptureAllUnfiltered(0, 1, nil, 2*time.Hour)
	afterCapture := time.Now()
	require.NoError(t, err)
	require.Equal(t, 1, recordingRuntime.captureCalls)
	require.GreaterOrEqual(t, recordingRuntime.captureTimeout, deadline.Sub(afterCapture))
	require.LessOrEqual(t, recordingRuntime.captureTimeout, deadline.Sub(beforeCapture))
}

// Test_DeadlineManifestRuntime_ExpiredCaptureDoesNotDelegate verifies that an
// exhausted manifest budget fails before packet capture reaches the framework.
func Test_DeadlineManifestRuntime_ExpiredCaptureDoesNotDelegate(t *testing.T) {
	recordingRuntime := &recordingManifestRuntime{}
	runtime := &deadlineManifestRuntime{
		ManifestRuntime: recordingRuntime,
		deadline:        time.Now().Add(-time.Second),
	}

	_, err := runtime.SendPacketAndCaptureAllUnfiltered(0, 1, nil, time.Hour)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, recordingRuntime.captureCalls)
}

// Test_HandleConnection_ManifestUsesDeadlineRuntime verifies that supervisor
// execution applies the server deadline before running a manifest.
func Test_HandleConnection_ManifestUsesDeadlineRuntime(t *testing.T) {
	original := runManifest
	t.Cleanup(func() { runManifest = original })
	runtimeSeen := make(chan lab.ManifestRuntime, 1)
	runManifest = func(runtime lab.ManifestRuntime, _ string) lab.RunReport {
		runtimeSeen <- runtime
		return lab.RunReport{Success: true}
	}

	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()
	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, &supervisor{}, nil, nil, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "manifest", Manifest: "unused"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.NoError(t, handlers.Wait())

	runtime, ok := (<-runtimeSeen).(*deadlineManifestRuntime)
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(supervisorManifestTimeout), runtime.deadline, time.Second)
}

// Test_HandleConnection_ExecUsesActionBudget verifies that exec requests pass
// the full guest action budget while retaining time to return the reply.
func Test_HandleConnection_ExecUsesActionBudget(t *testing.T) {
	original := executeSupervisorCommand
	t.Cleanup(func() { executeSupervisorCommand = original })

	var command string
	var timeout time.Duration
	executeSupervisorCommand = func(_ *framework.TestFramework, value string, valueTimeout time.Duration) (string, error) {
		command = value
		timeout = valueTimeout
		return "complete", nil
	}

	server, client := net.Pipe()
	defer client.Close()
	go handleConnection(server, nil, t.TempDir(), &supervisor{}, nil, nil, func() {})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "exec", Argv: []string{"sleep", "31"}}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))

	require.Equal(t, "'sleep' '31'", command)
	require.Equal(t, supervisorExecTimeout, timeout)
	require.Equal(t, "complete", reply.Output)
}

// Test_HandleConnection_ReportUsesFullProcessPatterns verifies that report
// captures full command lines for both long YANET process names.
func Test_HandleConnection_ReportUsesFullProcessPatterns(t *testing.T) {
	original := executeSupervisorCommand
	t.Cleanup(func() { executeSupervisorCommand = original })

	var command string
	var timeout time.Duration
	executeSupervisorCommand = func(_ *framework.TestFramework, value string, valueTimeout time.Duration) (string, error) {
		command = value
		timeout = valueTimeout
		return "123 /tmp/yanet-dataplane\n456 /tmp/yanet-controlplane\nkni0 UP", nil
	}

	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()
	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, &supervisor{}, nil, nil, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "report"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.NoError(t, handlers.Wait())

	require.True(t, reply.OK)
	require.Equal(t, supervisorStatusTimeout, timeout)
	require.Equal(t, "pgrep -af '[y]anet-dataplane'; pgrep -af '[y]anet-controlplane'; ip -brief address show kni0", command)
	report, err := os.ReadFile(reply.Output)
	require.NoError(t, err)
	require.Equal(t, "123 /tmp/yanet-dataplane\n456 /tmp/yanet-controlplane\nkni0 UP", string(report))
}

func TestWriteReportOverwritesLastReport(t *testing.T) {
	dir := t.TempDir()
	first, err := writeReport(dir, []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := writeReport(dir, []byte("second"))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("report paths differ: %q vs %q", first, second)
	}
	data, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "second" {
		t.Fatalf("report = %q", data)
	}
}

// Test_WriteReport_RejectsSymlinkDestination verifies that report output cannot
// follow a session-path symlink to an unrelated file.
func Test_WriteReport_RejectsSymlinkDestination(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	report := filepath.Join(directory, "last-report.txt")
	require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0o600))
	require.NoError(t, os.Symlink(target, report))

	_, err := writeReport(directory, []byte("replaced"))
	require.Error(t, err)
	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "unchanged", string(data))
}

func TestCopySerialInputDetachesOnEscape(t *testing.T) {
	var output bytes.Buffer
	err := copySerialInput(&output, bytes.NewReader([]byte("echo ok\x1dignored")))
	if err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "echo ok" {
		t.Fatalf("serial input = %q", got)
	}
}

func TestSerialDimensionsUseTerminalHeightAndWidth(t *testing.T) {
	rows, columns := serialDimensions(80, 24)
	if rows != 24 || columns != 80 {
		t.Fatalf("rows=%d columns=%d", rows, columns)
	}
}

// heldReplyConnection delivers the response but holds its writer until cleanup.
type heldReplyConnection struct {
	net.Conn
	release <-chan struct{}
}

func (m *heldReplyConnection) Write(data []byte) (int, error) {
	written, err := m.Conn.Write(data)
	if err == nil {
		<-m.release
	}
	return written, err
}

// decodeReply reads one newline-terminated reply in full.
//
// A pipe write blocks until every byte is read, so the reply is consumed
// through its newline for the handler to finish.
func decodeReply(connection io.Reader, reply any) error {
	line, err := bufio.NewReader(connection).ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(line, reply)
}

// startHandlerConnection runs a guest-free handler and joins it during cleanup.
func startHandlerConnection(
	t *testing.T,
	state *supervisor,
	directory string,
	restore func() error,
	holdReply bool,
) (net.Conn, <-chan struct{}) {
	t.Helper()
	server, client := net.Pipe()
	release := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = client.Close()
		_ = server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("connection handler did not finish")
		}
	})
	var connection net.Conn = server
	if holdReply {
		connection = &heldReplyConnection{Conn: server, release: release}
	}
	go func() {
		defer close(done)
		handleConnection(connection, nil, directory, state, restore, nil, func() {})
	}()
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	return client, done
}

// Test_HandleConnection_ReplyReleasesOperationBeforeNextRequest verifies that
// a delivered final response permits new work before its writer returns.
func Test_HandleConnection_ReplyReleasesOperationBeforeNextRequest(t *testing.T) {
	savedProbe, savedStatus, savedManifest := baselineReadyProbe, checkOperatorStatus, runManifest
	t.Cleanup(func() {
		baselineReadyProbe, checkOperatorStatus, runManifest = savedProbe, savedStatus, savedManifest
	})
	baselineReadyProbe = func() bool { return true }
	checkOperatorStatus = func(*framework.TestFramework) ([]lab.ScopeResult, error) {
		return readyScopes(), nil
	}
	runManifest = func(lab.ManifestRuntime, string) lab.RunReport {
		return lab.RunReport{Success: true}
	}
	for _, testCase := range []struct {
		name       string
		first      string
		next       string
		restoreErr error
		wantError  string
	}{
		{name: "reset followed by status", first: "reset", next: "status"},
		{name: "status followed by manifest", first: "status", next: "manifest"},
		{
			name: "failed reset followed by status", first: "reset", next: "status",
			restoreErr: errors.New("restore failed"), wantError: "restore failed",
		},
		{
			name: "unknown action followed by status", first: "unknown", next: "status",
			wantError: "unknown action: unknown",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			state := &supervisor{}
			directory := t.TempDir()
			first, firstDone := startHandlerConnection(t, state, directory, func() error {
				return testCase.restoreErr
			}, true)
			require.NoError(t, json.NewEncoder(first).Encode(request{Action: testCase.first}))
			var firstReply response
			require.NoError(t, decodeReply(first, &firstReply))
			require.Equal(t, testCase.wantError == "", firstReply.OK)
			require.Equal(t, testCase.wantError, firstReply.Error)
			if testCase.first == "status" {
				require.Equal(t, statusReady, firstReply.Status)
			}
			select {
			case <-firstDone:
				t.Fatal("first handler returned before its response write was released")
			default:
			}

			next, _ := startHandlerConnection(t, state, directory, nil, false)
			require.NoError(t, json.NewEncoder(next).Encode(request{Action: testCase.next}))
			var nextReply response
			require.NoError(t, decodeReply(next, &nextReply))
			require.True(t, nextReply.OK, "next request failed: %s", nextReply.Error)
			if testCase.next == "status" {
				require.Equal(t, statusReady, nextReply.Status)
			} else {
				require.NotNil(t, nextReply.Report)
				require.True(t, nextReply.Report.Success)
				data, err := os.ReadFile(filepath.Join(directory, "last-report.json"))
				require.NoError(t, err)
				var persisted lab.RunReport
				require.NoError(t, json.Unmarshal(data, &persisted))
				require.Equal(t, *nextReply.Report, persisted)
			}
		})
	}
}

// Test_HandleConnection_ActiveResetRejectsConcurrentReset verifies that work
// remains exclusive until the restore callback finishes.
func Test_HandleConnection_ActiveResetRejectsConcurrentReset(t *testing.T) {
	savedProbe := baselineReadyProbe
	t.Cleanup(func() { baselineReadyProbe = savedProbe })
	baselineReadyProbe = func() bool { return true }
	state := &supervisor{}
	directory := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	first, _ := startHandlerConnection(t, state, directory, func() error {
		close(started)
		<-release
		return nil
	}, false)
	t.Cleanup(func() { close(release) })
	require.NoError(t, json.NewEncoder(first).Encode(request{Action: "reset"}))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not start")
	}
	var concurrentRestore atomic.Bool
	next, _ := startHandlerConnection(t, state, directory, func() error {
		concurrentRestore.Store(true)
		return nil
	}, false)
	require.NoError(t, json.NewEncoder(next).Encode(request{Action: "reset"}))
	var reply response
	require.NoError(t, decodeReply(next, &reply))
	require.False(t, reply.OK)
	require.Equal(t, labBusyError, reply.Error)
	require.False(t, concurrentRestore.Load())
}

// Test_HandleConnection_SerialAckKeepsOperationExclusive verifies that a serial
// acknowledgement retains ownership until the client disconnects.
func Test_HandleConnection_SerialAckKeepsOperationExclusive(t *testing.T) {
	state := &supervisor{}
	directory := t.TempDir()
	serial, serialDone := startHandlerConnection(t, state, directory, nil, false)
	require.NoError(t, json.NewEncoder(serial).Encode(request{Action: "serial"}))
	var reply response
	require.NoError(t, decodeReply(serial, &reply))
	require.True(t, reply.OK)
	next, _ := startHandlerConnection(t, state, directory, nil, false)
	require.NoError(t, json.NewEncoder(next).Encode(request{Action: "status"}))
	require.NoError(t, decodeReply(next, &reply))
	require.False(t, reply.OK)
	require.Equal(t, labBusyError, reply.Error)
	require.NoError(t, serial.Close())
	select {
	case <-serialDone:
	case <-time.After(5 * time.Second):
		t.Fatal("serial handler did not finish after disconnect")
	}
	require.True(t, state.TryOperation())
	state.ReleaseOperation()
}

func TestHandleConnectionReturnsBusy(t *testing.T) {
	for _, action := range []string{"status", "reset", "exec", "shell", "serial", "report", "manifest"} {
		t.Run(action, func(t *testing.T) {
			state := &supervisor{}
			require.True(t, state.TryOperation())
			defer state.ReleaseOperation()
			server, client := net.Pipe()
			defer client.Close()
			directory := t.TempDir()
			var handlers errgroup.Group
			handlers.Go(func() error {
				handleConnection(server, nil, directory, state, nil, nil, func() {})
				return nil
			})
			require.NoError(t, json.NewEncoder(client).Encode(request{Action: action}))
			var reply response
			require.NoError(t, decodeReply(client, &reply))
			require.False(t, reply.OK)
			require.Equal(t, labBusyError, reply.Error)
			require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
			require.NoError(t, handlers.Wait())
		})
	}
}

func TestDownWaitsForActiveOperation(t *testing.T) {
	state := &supervisor{}
	require.True(t, state.TryOperation())
	operationReleased := false
	t.Cleanup(func() {
		if !operationReleased {
			state.ReleaseOperation()
		}
	})

	shutdownStarted := make(chan struct{})
	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()
	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, nil, func() error {
			close(shutdownStarted)
			return nil
		}, func() {})
		return nil
	})

	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "down"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)
	require.Equal(t, "lab stopped", reply.Output)
	require.Eventually(t, func() bool {
		state.serialMutex.Lock()
		defer state.serialMutex.Unlock()
		return state.stopping
	}, time.Second, time.Millisecond)

	busyServer, busyClient := net.Pipe()
	var busyHandlers errgroup.Group
	busyHandlers.Go(func() error {
		handleConnection(busyServer, nil, directory, state, nil, nil, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(busyClient).Encode(request{Action: "status"}))
	var busyReply response
	require.NoError(t, decodeReply(busyClient, &busyReply))
	require.False(t, busyReply.OK)
	require.Equal(t, labBusyError, busyReply.Error)
	require.NoError(t, busyHandlers.Wait())
	require.NoError(t, busyClient.Close())
	require.NoError(t, busyServer.Close())
	select {
	case <-shutdownStarted:
		t.Fatal("shutdown started before active operation released")
	default:
	}

	state.ReleaseOperation()
	operationReleased = true
	select {
	case <-shutdownStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not start after active operation released")
	}
	require.NoError(t, handlers.Wait())
}

func TestSupervisorOperationCanRetryAfterRelease(t *testing.T) {
	savedProbe := baselineReadyProbe
	t.Cleanup(func() { baselineReadyProbe = savedProbe })
	baselineReadyProbe = func() bool { return true }

	state := &supervisor{}
	require.True(t, state.TryOperation())
	busyServer, busyClient := net.Pipe()
	directory := t.TempDir()
	restoreRanWhileBusy := make(chan struct{}, 1)
	var busyHandlers errgroup.Group
	busyHandlers.Go(func() error {
		handleConnection(busyServer, nil, directory, state, func() error {
			restoreRanWhileBusy <- struct{}{}
			return nil
		}, nil, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(busyClient).Encode(request{Action: "reset"}))
	var busyReply response
	require.NoError(t, decodeReply(busyClient, &busyReply))
	require.False(t, busyReply.OK)
	require.Equal(t, labBusyError, busyReply.Error)
	require.NoError(t, busyHandlers.Wait())
	require.NoError(t, busyClient.Close())
	require.NoError(t, busyServer.Close())
	select {
	case <-restoreRanWhileBusy:
		t.Fatal("restore ran while reset was busy")
	default:
	}

	state.ReleaseOperation()

	restoreRan := 0
	server, client := net.Pipe()
	defer client.Close()
	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, func() error {
			restoreRan++
			return nil
		}, nil, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "reset"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)
	require.Equal(t, "baseline restored", reply.Output)
	require.NoError(t, handlers.Wait())
	require.Equal(t, 1, restoreRan)
}

func TestHandleConnectionDownAcksBeforeShutdown(t *testing.T) {
	state := &supervisor{}
	shutdownStarted := make(chan struct{})
	shutdownReturned := make(chan struct{})
	shutdown := func() error {
		close(shutdownStarted)
		<-shutdownReturned
		return nil
	}
	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()
	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, nil, shutdown, func() {})
		return nil
	})
	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "down"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)
	require.Equal(t, "lab stopped", reply.Output)
	require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
	// The response was decoded while shutdown was still blocked — proving
	// the early ack-before-shutdown ordering.
	close(shutdownReturned)
	require.NoError(t, handlers.Wait())
}

func TestSupervisorClosesSerial(t *testing.T) {
	state := &supervisor{}
	server, client := net.Pipe()
	defer client.Close()
	require.True(t, state.TrySerial(server))
	state.CloseSerial()
	_, err := client.Write([]byte("closed"))
	require.Error(t, err)
	state.ReleaseSerial(server)
}

func TestSupervisorShutdownClosesAttachedSerial(t *testing.T) {
	state := &supervisor{}
	server, client := net.Pipe()
	defer client.Close()
	require.True(t, state.TrySerial(server))

	shutdownDone := make(chan struct{})
	go func() {
		_ = state.Shutdown(func() error { return nil })
		close(shutdownDone)
	}()

	// Stop must close the attached serial connection so the serial io.Copy
	// returns and handleConnection's deferred ReleaseSerial can release the
	// operation mutex the shutdown is waiting on. Once stopping is visible
	// the close already happened (both live under the same serialMutex
	// critical section), so a blocking read on the peer must fail with EOF.
	require.Eventually(t, func() bool {
		state.serialMutex.Lock()
		defer state.serialMutex.Unlock()
		return state.stopping
	}, time.Second, time.Millisecond)
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)

	state.ReleaseSerial(server)
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete after the attached serial was closed")
	}
}

func TestSupervisorRejectsOperationsAfterShutdown(t *testing.T) {
	state := &supervisor{}
	require.NoError(t, state.Shutdown(func() error { return nil }))
	require.False(t, state.TryOperation())
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	require.False(t, state.TrySerial(server))
}

func TestSupervisorSignalWaitsForActiveOperation(t *testing.T) {
	state := &supervisor{}
	require.True(t, state.TryOperation())

	interrupted := &atomic.Bool{}
	runtime := &sessionRuntime{Ready: make(chan struct{}), State: state, Interrupted: interrupted}
	listenerClosed := make(chan struct{})
	close(runtime.Ready)

	signalReturned := make(chan struct{})
	go func() {
		handleTerminationSignal(runtime, func() { close(listenerClosed) })
		close(signalReturned)
	}()
	require.Eventually(t, func() bool {
		state.serialMutex.Lock()
		defer state.serialMutex.Unlock()
		return state.stopping
	}, time.Second, time.Millisecond)
	select {
	case <-signalReturned:
		t.Fatal("signal shutdown returned before active operation released")
	default:
	}
	require.Eventually(t, func() bool {
		select {
		case <-listenerClosed:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)

	state.ReleaseOperation()
	require.Eventually(t, func() bool {
		select {
		case <-signalReturned:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		select {
		case <-listenerClosed:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	require.True(t, interrupted.Load())
}

func TestSupervisorShutdownHooksAreSerialized(t *testing.T) {
	state := &supervisor{}

	var order []string
	var orderMutex sync.Mutex
	record := func(name string) {
		orderMutex.Lock()
		defer orderMutex.Unlock()
		order = append(order, name)
	}
	orderSnapshot := func() []string {
		orderMutex.Lock()
		defer orderMutex.Unlock()
		return append([]string(nil), order...)
	}

	downHookStarted := make(chan struct{})
	releaseDownHook := make(chan struct{})
	resultHookStarted := make(chan struct{})
	releaseResultHook := make(chan struct{})
	go func() {
		_ = state.ShutdownWithBeforeWaitAndResult(func() {
			record("down-before-wait")
			close(downHookStarted)
			<-releaseDownHook
		}, func() error {
			record("down-cleanup")
			return nil
		}, func(error) {
			record("down-result")
			close(resultHookStarted)
			<-releaseResultHook
		})
	}()
	<-downHookStarted

	signalAttempted := make(chan struct{})
	go func() {
		close(signalAttempted)
		_ = state.ShutdownWithBeforeWait(func() {
			record("signal-before-wait")
		}, func() error { return nil })
	}()
	<-signalAttempted

	close(releaseDownHook)
	require.Eventually(t, func() bool {
		return len(orderSnapshot()) == 3
	}, time.Second, time.Millisecond)
	// The second shutdown must be blocked on shutdownMutex until the first
	// completes: its hook cannot have run while the result hook is held.
	require.Equal(t, []string{"down-before-wait", "down-cleanup", "down-result"}, orderSnapshot())
	close(releaseResultHook)
	require.Eventually(t, func() bool {
		return len(orderSnapshot()) == 4
	}, time.Second, time.Millisecond)
	require.Equal(t, []string{"down-before-wait", "down-cleanup", "down-result", "signal-before-wait"}, orderSnapshot())
}

// Test_HandleConnection_DownFailureKeepsSupervisorForRetry verifies that a
// failed cleanup keeps the supervisor socket available for the documented retry.
func Test_HandleConnection_DownFailureKeepsSupervisorForRetry(t *testing.T) {
	directory := t.TempDir()
	state := &supervisor{}
	shutdownCalls := 0
	shutdown := func() error {
		shutdownCalls++
		if shutdownCalls == 1 {
			return errors.New("cleanup failed")
		}
		return nil
	}
	stopCalled := false
	stop := func() { stopCalled = true }

	callDown := func() response {
		server, client := net.Pipe()
		done := make(chan struct{})
		go func() {
			handleConnection(server, nil, directory, state, nil, shutdown, stop)
			close(done)
		}()
		require.NoError(t, json.NewEncoder(client).Encode(request{Action: "down"}))
		var reply response
		require.NoError(t, decodeReply(client, &reply))
		require.NoError(t, client.Close())
		<-done
		return reply
	}

	require.True(t, callDown().OK)
	require.False(t, stopCalled)
	require.FileExists(t, filepath.Join(directory, shutdownMarkerName))

	require.True(t, callDown().OK)
	require.True(t, stopCalled)
	require.NoFileExists(t, filepath.Join(directory, shutdownMarkerName))
}

func TestEnsurePrivateDirectoryRejectsUnsafePaths(t *testing.T) {
	testCases := []struct {
		name    string
		prepare func(string) error
	}{
		{
			name: "wrong mode",
			prepare: func(path string) error {
				return os.Mkdir(path, 0o755)
			},
		},
		{
			name: "regular file",
			prepare: func(path string) error {
				return os.WriteFile(path, nil, 0o600)
			},
		},
		{
			name: "symbolic link",
			prepare: func(path string) error {
				return os.Symlink(t.TempDir(), path)
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime")
			require.NoError(t, testCase.prepare(path))
			require.Error(t, ensurePrivateDirectory(path))
		})
	}
}

func TestValidatePublicFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519.pub")
	require.NoError(t, os.WriteFile(path, []byte("public"), 0o644))
	require.NoError(t, validatePublicFile(path))
	require.NoError(t, os.Chmod(path, 0o600))
	require.NoError(t, validatePublicFile(path))
	require.NoError(t, os.Chmod(path, 0o666))
	require.Error(t, validatePublicFile(path))
}

func TestEnsureSSHKeyRejectsAsymmetricState(t *testing.T) {
	directory := t.TempDir()
	pubPath := filepath.Join(directory, "id_ed25519.pub")
	require.NoError(t, os.WriteFile(pubPath, []byte("ssh-ed25519 AAAA"), 0o644))
	_, err := ensureSSHKey(directory)
	require.Error(t, err)
	require.Contains(t, err.Error(), "private key missing")
}

func TestEnsureSSHKeyRejectsMissingPub(t *testing.T) {
	directory := t.TempDir()
	keyPath := filepath.Join(directory, "id_ed25519")
	require.NoError(t, os.WriteFile(keyPath, []byte("PRIVATE KEY"), 0o600))
	_, err := ensureSSHKey(directory)
	require.Error(t, err)
}

// Test_EnsureSSHKey_GenerationFailureRemovesPartialPair verifies that a failed
// generator cannot leave state that blocks the next startup attempt.
func Test_EnsureSSHKey_GenerationFailureRemovesPartialPair(t *testing.T) {
	original := lookupKeygen
	t.Cleanup(func() { lookupKeygen = original })

	testCases := []struct {
		name       string
		createBoth bool
	}{
		{name: "private file only"},
		{name: "private and public files", createBoth: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			directory := t.TempDir()
			generator := filepath.Join(directory, "ssh-keygen")
			script := "#!/bin/sh\nprintf private > \"$7\"\n"
			if testCase.createBoth {
				script += "printf public > \"$7.pub\"\n"
			}
			script += "exit 1\n"
			require.NoError(t, os.WriteFile(generator, []byte(script), 0o700))
			lookupKeygen = func() (string, error) { return generator, nil }

			privatePath := filepath.Join(directory, "id_ed25519")
			_, err := ensureSSHKey(directory)
			require.ErrorContains(t, err, "generate lab SSH key")
			require.NoFileExists(t, privatePath)
			require.NoFileExists(t, privatePath+".pub")
		})
	}
}

// Test_EnsureSSHKey_CleanupFailurePreservesGenerationError verifies that
// cleanup diagnostics augment rather than replace the generator failure.
func Test_EnsureSSHKey_CleanupFailurePreservesGenerationError(t *testing.T) {
	original := lookupKeygen
	t.Cleanup(func() { lookupKeygen = original })

	directory := t.TempDir()
	generator := filepath.Join(directory, "ssh-keygen")
	script := "#!/bin/sh\nmkdir \"$7\"\nprintf retained > \"$7/child\"\nexit 1\n"
	require.NoError(t, os.WriteFile(generator, []byte(script), 0o700))
	lookupKeygen = func() (string, error) { return generator, nil }

	_, err := ensureSSHKey(directory)
	require.ErrorContains(t, err, "generate lab SSH key")
	require.ErrorContains(t, err, "remove partial SSH key")
}

// Test_EnsureSSHKey_InvalidGeneratedPairIsRemoved verifies that validation
// failures cannot persist malformed generated credentials.
func Test_EnsureSSHKey_InvalidGeneratedPairIsRemoved(t *testing.T) {
	original := lookupKeygen
	t.Cleanup(func() { lookupKeygen = original })

	testCases := []struct {
		name        string
		privateMode string
		publicMode  string
	}{
		{name: "invalid private mode", privateMode: "644", publicMode: "644"},
		{name: "invalid public mode", privateMode: "600", publicMode: "666"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			directory := t.TempDir()
			generator := filepath.Join(directory, "ssh-keygen")
			script := fmt.Sprintf(
				"#!/bin/sh\nprintf private > \"$7\"\nprintf public > \"$7.pub\"\nchmod %s \"$7\"\nchmod %s \"$7.pub\"\n",
				testCase.privateMode,
				testCase.publicMode,
			)
			require.NoError(t, os.WriteFile(generator, []byte(script), 0o700))
			lookupKeygen = func() (string, error) { return generator, nil }

			privatePath := filepath.Join(directory, "id_ed25519")
			_, err := ensureSSHKey(directory)
			require.Error(t, err)
			require.NoFileExists(t, privatePath)
			require.NoFileExists(t, privatePath+".pub")
		})
	}
}

func TestClassifyStaleSupervisor(t *testing.T) {
	cases := []struct {
		name     string
		resp     *response
		callErr  error
		expected staleSupervisorDecision
	}{
		{name: "no supervisor", resp: nil, callErr: errors.New("connect: connection refused"), expected: staleSupervisorAbsent},
		{name: "current version", resp: &response{SupervisorProtocolVersion: supervisorProtocolVersion}, callErr: nil, expected: staleSupervisorCurrent},
		{name: "stale version", resp: &response{SupervisorProtocolVersion: supervisorProtocolVersion + 1}, callErr: nil, expected: staleSupervisorStale},
		{name: "old supervisor (protocol 0)", resp: &response{SupervisorProtocolVersion: 0}, callErr: nil, expected: staleSupervisorStale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, classifyStaleSupervisor(tc.resp, tc.callErr))
		})
	}
}

func TestResponseEnvelopeCarriesBothProtocolVersions(t *testing.T) {
	data, err := json.Marshal(response{
		OK:                        true,
		Output:                    "VM: running; YANET: ready; operators: ready",
		Protocol:                  cliProtocolVersion,
		SupervisorProtocolVersion: supervisorProtocolVersion,
	})
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.EqualValues(t, cliProtocolVersion, decoded["protocol"])
	require.EqualValues(t, supervisorProtocolVersion, decoded["supervisorProtocolVersion"])
	require.Equal(t, true, decoded["ok"])
}

func TestStatusVerdict(t *testing.T) {
	require.Equal(t, statusNotReady, statusVerdict(nil))
	require.Equal(t, statusReady, statusVerdict(readyScopes()))
	require.Equal(t, statusNotReady, statusVerdict(failingScopes("bird", "bird process is not running")))
}

func TestStatusVerdictRejectsUnknownScopeName(t *testing.T) {
	scopes := readyScopes()
	scopes[0].Name = "ghost"
	require.Equal(t, statusNotReady, statusVerdict(scopes))
}

func TestStatusVerdictRejectsDuplicateScope(t *testing.T) {
	scopes := readyScopes()
	scopes[len(scopes)-1] = scopes[0]
	require.Equal(t, statusNotReady, statusVerdict(scopes))
}

func TestStatusVerdictRejectsShortScopeCount(t *testing.T) {
	scopes := readyScopes()[:len(readyScopes())-1]
	require.Equal(t, statusNotReady, statusVerdict(scopes))
}

func TestStatusReadyJSONListsEveryScope(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{OK: true, SupervisorProtocolVersion: supervisorProtocolVersion, Scopes: readyScopes()}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.NoError(t, err)
	var decoded struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
		Scopes []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"scopes"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, true, decoded.OK)
	require.Equal(t, statusReady, decoded.Status)
	require.Len(t, decoded.Scopes, len(lab.ScopeNames()))
	for _, scope := range decoded.Scopes {
		require.Equal(t, string(lab.StateReady), scope.State)
	}
}

func TestStatusNotReadyJSONListsReasonsAndFails(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        false,
			Error:                     "operator profile is not ready: bird",
			Status:                    statusNotReady,
			SupervisorProtocolVersion: supervisorProtocolVersion,
			Scopes:                    failingScopes("bird", "bird process is not running"),
		}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "operator profile is not ready")
	var decoded struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
		Error  string `json:"error"`
		Scopes []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"scopes"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, false, decoded.OK)
	require.Equal(t, statusNotReady, decoded.Status)
	require.Contains(t, decoded.Error, "bird")
	for _, scope := range decoded.Scopes {
		if scope.Name == "bird" {
			require.Equal(t, string(lab.StateNotReady), scope.State)
			require.Equal(t, "bird process is not running", scope.Reason)
		} else {
			require.Equal(t, string(lab.StateReady), scope.State)
		}
	}
}

func TestStatusHumanSummaryHealthyExitsZero(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{OK: true, SupervisorProtocolVersion: supervisorProtocolVersion, Scopes: readyScopes()}, nil
	}, nil)
	application := newApplication()
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.NoError(t, err)
	require.Contains(t, string(stdout), statusReady)
}

func TestStatusHumanSummaryNotReadyFailsAndShowsFailingScope(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        false,
			Error:                     "operator profile is not ready: route0-session",
			Status:                    statusNotReady,
			SupervisorProtocolVersion: supervisorProtocolVersion,
			Scopes:                    failingScopes("route0-session", "route0 adapter session is not connected"),
		}, nil
	}, nil)
	application := newApplication()
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.Error(t, err)
	require.Contains(t, string(stdout), statusNotReady)
	require.Contains(t, string(stdout), "route0-session")
	require.Contains(t, string(stdout), "route0 adapter session is not connected")
	require.NotContains(t, string(stdout), "\n"+statusReady)
}

func TestStatusProtocolMismatchWithoutStateChange(t *testing.T) {
	calls := make([]request, 0)
	stubCallAndServe(t, func(_ *application, value request) (*response, error) {
		calls = append(calls, value)
		return &response{OK: true, SupervisorProtocolVersion: supervisorProtocolVersion - 1}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "protocol mismatch")
	require.Len(t, calls, 1)
	require.Equal(t, "status", calls[0].Action)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.EqualValues(t, supervisorProtocolVersion-1, decoded["supervisorProtocolVersion"])
	require.Equal(t, statusNotReady, decoded["status"])
	require.Equal(t, false, decoded["ok"])
	require.Contains(t, decoded["error"], "protocol mismatch")
}

func TestStatusProtocolZeroIsPreservedInJSON(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{OK: true}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.Error(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Contains(t, decoded, "supervisorProtocolVersion")
	require.EqualValues(t, 0, decoded["supervisorProtocolVersion"])
}

func TestStatusCurrentProtocolHealthy(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{OK: true, SupervisorProtocolVersion: supervisorProtocolVersion, Scopes: readyScopes()}, nil
	}, nil)
	application := newApplication()
	require.NoError(t, application.status())
}

// TestStatusTrustsNoReplyStatus pins the fail-closed CLI boundary: a reply
// that claims OK and Status READY while a scope is failing must exit non-zero
// and report NOT_READY, never trust the supervisor's verdict verbatim.
func TestStatusTrustsNoReplyStatus(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        true,
			Status:                    statusReady,
			SupervisorProtocolVersion: supervisorProtocolVersion,
			Scopes:                    failingScopes("bird", "bird process is not running"),
		}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "bird")
	var decoded struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, false, decoded.OK)
	require.Equal(t, statusNotReady, decoded.Status)
}

// TestStatusErrorMessageAlwaysIncludesFailingScopeNames pins the shared
// NOT_READY message producer on the CLI fallback: an error-only-inconsistent
// reply must carry the failing scope names, matching the handler's shape.
func TestStatusErrorMessageAlwaysIncludesFailingScopeNames(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        false,
			SupervisorProtocolVersion: supervisorProtocolVersion,
			Scopes:                    failingScopes("route0-session", "route0 adapter session is not connected"),
		}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.EqualError(t, err, "operator profile is not ready: route0-session")
	var decoded struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, "operator profile is not ready: route0-session", decoded.Error)
}

func TestStatusFailedReplyNeverRendersReady(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        false,
			Error:                     "status probe failed",
			Status:                    statusReady,
			SupervisorProtocolVersion: supervisorProtocolVersion,
			Scopes:                    readyScopes(),
		}, nil
	}, nil)
	application := newApplication()
	application.json = true
	stdout, err := captureStdout(t, func() error {
		return application.status()
	})
	require.EqualError(t, err, "status probe failed")
	var decoded struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.False(t, decoded.OK)
	require.Equal(t, statusNotReady, decoded.Status)
}

func TestStatusHandlerPopulatesScopes(t *testing.T) {
	cases := []struct {
		name       string
		results    []lab.ScopeResult
		checkErr   error
		wantOK     bool
		wantStatus string
		wantError  string
	}{
		{
			name:       "ready",
			results:    readyScopes(),
			wantOK:     true,
			wantStatus: statusReady,
		},
		{
			name:       "not ready",
			results:    failingScopes("bird", "bird process is not running"),
			wantOK:     false,
			wantStatus: statusNotReady,
			wantError:  "operator profile is not ready: bird",
		},
		{
			name:       "probe error",
			results:    readyScopes(),
			checkErr:   errors.New("status probe failed"),
			wantOK:     false,
			wantStatus: statusNotReady,
			wantError:  "status probe failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			saved := checkOperatorStatus
			checkOperatorStatus = func(*framework.TestFramework) ([]lab.ScopeResult, error) {
				return tc.results, tc.checkErr
			}
			t.Cleanup(func() { checkOperatorStatus = saved })
			state := &supervisor{}
			stateChanges := 0
			server, client := net.Pipe()
			defer client.Close()
			var handlers errgroup.Group
			handlers.Go(func() error {
				handleConnection(server, nil, t.TempDir(), state, func() error {
					stateChanges++
					return nil
				}, func() error {
					stateChanges++
					return nil
				}, func() { stateChanges++ })
				return nil
			})
			require.NoError(t, json.NewEncoder(client).Encode(request{Action: "status"}))
			var reply response
			require.NoError(t, decodeReply(client, &reply))
			require.Equal(t, tc.wantOK, reply.OK)
			require.Equal(t, tc.wantStatus, reply.Status)
			require.Equal(t, tc.wantError, reply.Error)
			require.Equal(t, tc.results, reply.Scopes)
			require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
			require.NoError(t, handlers.Wait())
			require.Zero(t, stateChanges)
		})
	}
}

// readyScopes returns the full AD-11 scope list in ready state.
func readyScopes() []lab.ScopeResult {
	scopes := make([]lab.ScopeResult, 0, len(lab.ScopeNames()))
	for _, name := range lab.ScopeNames() {
		scopes = append(scopes, lab.ScopeResult{Name: name, State: lab.StateReady})
	}
	return scopes
}

// failingScopes returns the full AD-11 scope list with one named scope failed.
func failingScopes(notReadyName, reason string) []lab.ScopeResult {
	scopes := readyScopes()
	for idx := range scopes {
		if scopes[idx].Name == notReadyName {
			scopes[idx].State = lab.StateNotReady
			scopes[idx].Reason = reason
		}
	}
	return scopes
}

func TestUpCommandPassesPositionalToRunE(t *testing.T) {
	command := newApplication().upCommand()
	require.Equal(t, "up [SESSION]", command.Use)
	var seen []string
	command.RunE = func(_ *cobra.Command, args []string) error {
		seen = args
		return nil
	}
	command.SetArgs([]string{"my-session"})
	require.NoError(t, command.Execute())
	require.Equal(t, []string{"my-session"}, seen)
	command.SetArgs([]string{"my-session", "extra"})
	err := command.Execute()
	require.Error(t, err)
}

func TestStatusCommandAcceptsPositionalSession(t *testing.T) {
	stubCallAndServe(t, func(app *application, value request) (*response, error) {
		require.Equal(t, "my-session", app.session)
		require.Equal(t, "status", value.Action)
		return &response{OK: true, SupervisorProtocolVersion: supervisorProtocolVersion, Scopes: readyScopes()}, nil
	}, nil)
	command := newApplication().statusCommand()
	require.Equal(t, "status [SESSION]", command.Use)
	command.SetArgs([]string{"my-session"})
	require.NoError(t, command.Execute())
	command.SetArgs([]string{"my-session", "extra"})
	require.Error(t, command.Execute())
}

// Test_ApplicationSelectSession_PositionalOverrideAndEmptyArgsPreserveSelection verifies that
// a positional session overrides the default and an empty argument list keeps it.
func Test_ApplicationSelectSession_PositionalOverrideAndEmptyArgsPreserveSelection(t *testing.T) {
	application := newApplication()
	require.Equal(t, defaultSession, application.session)
	application.selectSession([]string{"my-session"})
	require.Equal(t, "my-session", application.session)
	application.selectSession(nil)
	require.Equal(t, "my-session", application.session)
}

func TestUpRejectsShutdownMarkerBeforeSpawn(t *testing.T) {
	// Reset the cached project root so this test can pin it to the temp dir.
	projectRootCache = projectRootState{}
	t.Cleanup(func() { projectRootCache = projectRootState{} })

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	t.Chdir(root)

	session := "marker-reject"
	dir, _, err := sessionPaths(session)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	require.NoError(t, os.WriteFile(filepath.Join(dir, shutdownMarkerName),
		[]byte(`{"status":"FAILED","step":"stop-vm","reason":"qemu timed out"}`), 0o600))

	stubCallAndServe(t, nil, func(*application, string) (*response, error) {
		t.Fatal("serveRunner must not run when shutdown-failed.json rejects up")
		return nil, nil
	})

	application := newApplication()
	application.session = session
	err = application.up()
	require.EqualError(t, err, `previous down failed at step "stop-vm": qemu timed out; run 'yanet-lab down' to retry cleanup`)
}

func TestPrintResponseStampsCLIProtocol(t *testing.T) {
	t.Run("ok path", func(t *testing.T) {
		application := newApplication()
		application.json = true
		value := &response{OK: true, Output: "VM: running", SupervisorProtocolVersion: supervisorProtocolVersion}
		stdout, err := captureStdout(t, func() error {
			return application.printResponse(value)
		})
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(stdout, &decoded))
		require.EqualValues(t, cliProtocolVersion, decoded["protocol"])
		require.EqualValues(t, supervisorProtocolVersion, decoded["supervisorProtocolVersion"])
		require.Equal(t, true, decoded["ok"])
		require.Equal(t, "VM: running", decoded["output"])
		// The caller's struct must not have been mutated.
		require.Equal(t, 0, value.Protocol)
	})
	t.Run("error path", func(t *testing.T) {
		application := newApplication()
		application.json = true
		value := &response{OK: false, Error: "lab stopped", SupervisorProtocolVersion: supervisorProtocolVersion}
		stdout, callErr := captureStdout(t, func() error {
			return application.printResponse(value)
		})
		require.EqualError(t, callErr, "lab stopped")
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(stdout, &decoded))
		require.EqualValues(t, cliProtocolVersion, decoded["protocol"])
		require.EqualValues(t, supervisorProtocolVersion, decoded["supervisorProtocolVersion"])
		require.Equal(t, false, decoded["ok"])
		require.Equal(t, "lab stopped", decoded["error"])
		require.Equal(t, 0, value.Protocol)
	})
}

// Test_ApplicationRun_JSONPreRenderFailureWritesOneStdoutDocument verifies
// that setup failures use stdout once and leave stderr empty in JSON mode.
func Test_ApplicationRun_JSONPreRenderFailureWritesOneStdoutDocument(t *testing.T) {
	originalArguments := os.Args
	t.Cleanup(func() { os.Args = originalArguments })
	os.Args = []string{"yanet-lab", "--json", "manifest", "validate", filepath.Join(t.TempDir(), "missing.yaml")}

	stdout, stderr, exitCode := captureApplicationOutput(t, newApplication().Run)
	require.Equal(t, 1, exitCode)
	require.Empty(t, stderr)
	var decoded response
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.NotEmpty(t, decoded.Error)
	require.Equal(t, cliProtocolVersion, decoded.Protocol)
}

// Test_ApplicationRun_JSONRenderedFailureWritesOneStdoutDocument verifies that
// a rendered command failure is not followed by a top-level error envelope.
func Test_ApplicationRun_JSONRenderedFailureWritesOneStdoutDocument(t *testing.T) {
	stubCallAndServe(t, func(*application, request) (*response, error) {
		return &response{
			OK:                        false,
			Error:                     "lab stopped",
			SupervisorProtocolVersion: supervisorProtocolVersion,
		}, nil
	}, nil)
	originalArguments := os.Args
	t.Cleanup(func() { os.Args = originalArguments })
	os.Args = []string{"yanet-lab", "--json", "down"}

	stdout, stderr, exitCode := captureApplicationOutput(t, newApplication().Run)
	require.Equal(t, 1, exitCode)
	require.Empty(t, stderr)
	var decoded response
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, "lab stopped", decoded.Error)
	require.Equal(t, cliProtocolVersion, decoded.Protocol)
}

// Test_ApplicationRun_JSONEncodingFailureDoesNotRenderFallback verifies that
// a failed stdout write is not followed by another output attempt or stderr.
func Test_ApplicationRun_JSONEncodingFailureDoesNotRenderFallback(t *testing.T) {
	originalArguments := os.Args
	t.Cleanup(func() { os.Args = originalArguments })
	os.Args = []string{"yanet-lab", "--json", "scenario", "list"}

	originalStdout, originalStderr := os.Stdout, os.Stderr
	stdoutRead, stdoutWrite, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, stdoutRead.Close())
	stderrRead, stderrWrite, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = stdoutWrite, stderrWrite
	t.Cleanup(func() {
		os.Stdout, os.Stderr = originalStdout, originalStderr
		_ = stdoutWrite.Close()
		_ = stderrRead.Close()
		_ = stderrWrite.Close()
	})

	application := newApplication()
	require.Equal(t, 1, application.Run())
	require.Equal(t, 1, application.jsonOutputAttempts)
	require.NoError(t, stderrWrite.Close())
	stderr, err := io.ReadAll(stderrRead)
	require.NoError(t, err)
	require.Empty(t, stderr)
}

func TestAnnotateReplacementOnlyFiresOnStaleTeardown(t *testing.T) {
	resp := &response{Output: "VM: running"}
	annotateReplacement(resp, noStaleTeardown)
	require.Equal(t, "VM: running", resp.Output)
	annotateReplacement(resp, 1)
	require.Equal(t, "replaced stale supervisor (protocol 1); VM: running", resp.Output)
	resp = &response{Output: "VM: running"}
	annotateReplacement(resp, 0)
	require.Equal(t, "replaced stale supervisor (protocol 0); VM: running", resp.Output)
	resp = &response{}
	annotateReplacement(resp, 2)
	require.Equal(t, "replaced stale supervisor (protocol 2)", resp.Output)
}

// captureStdout redirects os.Stdout during fn and returns whatever was written.
func captureStdout(t *testing.T, fn func() error) ([]byte, error) {
	t.Helper()
	original := os.Stdout
	readEnd, writeEnd, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writeEnd
	defer func() {
		os.Stdout = original
		_ = readEnd.Close()
		_ = writeEnd.Close()
	}()
	runErr := fn()
	require.NoError(t, writeEnd.Close())
	data, readErr := io.ReadAll(readEnd)
	return data, errors.Join(runErr, readErr)
}

// captureApplicationOutput returns both process streams and the application
// exit code without starting a subprocess.
func captureApplicationOutput(t *testing.T, fn func() int) ([]byte, []byte, int) {
	t.Helper()
	originalStdout, originalStderr := os.Stdout, os.Stderr
	stdoutRead, stdoutWrite, err := os.Pipe()
	require.NoError(t, err)
	stderrRead, stderrWrite, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = stdoutWrite, stderrWrite
	defer func() {
		os.Stdout, os.Stderr = originalStdout, originalStderr
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		_ = stderrRead.Close()
		_ = stderrWrite.Close()
	}()

	exitCode := fn()
	require.NoError(t, stdoutWrite.Close())
	require.NoError(t, stderrWrite.Close())
	stdout, err := io.ReadAll(stdoutRead)
	require.NoError(t, err)
	stderr, err := io.ReadAll(stderrRead)
	require.NoError(t, err)
	return stdout, stderr, exitCode
}

// stubCallAndServe swaps the package-level callSupervisor and serveRunner
// functions for the duration of a test, restoring the originals on cleanup.
// Tests that exercise up()'s wire-ups use this to drive the production flow
// without standing up a real Unix-domain socket or forking a QEMU subprocess.
func stubCallAndServe(t *testing.T, call func(*application, request) (*response, error), run func(*application, string) (*response, error)) {
	t.Helper()
	savedCall, savedRun := callSupervisor, serveRunner
	t.Cleanup(func() {
		callSupervisor = savedCall
		serveRunner = savedRun
	})
	if call != nil {
		callSupervisor = call
	}
	if run != nil {
		serveRunner = run
	}
}

// tempUp sets projectRootCache to a temp repo and chdir's into it, returning
// the resolved session runtime directory and a cleanup func.
func tempUp(t *testing.T, session string) (string, func()) {
	t.Helper()
	projectRootCache = projectRootState{}
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lab\n"), 0o644))
	t.Chdir(root)
	dir, _, err := sessionPaths(session)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return dir, func() {
		_ = os.RemoveAll(dir)
		projectRootCache = projectRootState{}
	}
}

func TestUpRejectsBusySupervisorWithoutSpawningReplacement(t *testing.T) {
	_, cleanup := tempUp(t, "unhealthy-running")
	defer cleanup()
	serveRunnerCalled := false
	stubCallAndServe(t,
		func(*application, request) (*response, error) {
			return &response{
				OK:                        false,
				Error:                     "lab is busy",
				SupervisorProtocolVersion: supervisorProtocolVersion,
			}, nil
		},
		func(*application, string) (*response, error) {
			serveRunnerCalled = true
			return nil, errors.New("serveRunner must not run for a busy Supervisor")
		},
	)
	application := newApplication()
	application.session = "unhealthy-running"
	err := application.up()
	require.EqualError(t, err, labBusyError)
	require.False(t, serveRunnerCalled)
}

func TestUpRejectsNonBusyUnhealthySupervisor(t *testing.T) {
	dir, cleanup := tempUp(t, "unhealthy-operators")
	defer cleanup()
	serveRunnerCalled := false
	stubCallAndServe(t,
		func(*application, request) (*response, error) {
			return &response{
				OK:                        false,
				Error:                     "operator profile is not ready",
				SupervisorProtocolVersion: supervisorProtocolVersion,
			}, nil
		},
		func(*application, string) (*response, error) {
			serveRunnerCalled = true
			return nil, errors.New("serveRunner must not run for an unhealthy Supervisor")
		},
	)
	application := newApplication()
	application.session = "unhealthy-operators"
	err := application.up()
	require.EqualError(t, err, "session unhealthy: operator profile is not ready; see "+filepath.Join(dir, "supervisor.log"))
	require.False(t, serveRunnerCalled)
}

func TestUpRejectsLockedButSilentSession(t *testing.T) {
	dir, cleanup := tempUp(t, "locked-silent")
	defer cleanup()
	holder, err := os.OpenFile(filepath.Join(dir, "supervisor.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	require.NoError(t, err)
	defer holder.Close()
	require.NoError(t, syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	stubCallAndServe(t,
		func(*application, request) (*response, error) {
			return nil, errors.New("connect: no such file or directory")
		},
		nil,
	)
	application := newApplication()
	application.session = "locked-silent"
	err = application.up()
	require.EqualError(t, err, labBusyError)
}

// holdSessionLock takes the session lock in directory the way a running
// supervisor does and returns the file whose close releases it.
func holdSessionLock(t *testing.T, directory string) *os.File {
	t.Helper()
	holder, err := os.OpenFile(filepath.Join(directory, "supervisor.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Close() })
	require.NoError(t, syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	return holder
}

// stubAcknowledgedDown makes the supervisor acknowledge down the way it does
// before it stops its VM, running beforeReply first if set; any other action
// fails.
func stubAcknowledgedDown(t *testing.T, beforeReply func() error) {
	t.Helper()
	stubCallAndServe(t, func(_ *application, value request) (*response, error) {
		if value.Action != "down" {
			return nil, fmt.Errorf("unexpected action %q", value.Action)
		}
		if beforeReply != nil {
			if err := beforeReply(); err != nil {
				return nil, err
			}
		}
		return &response{OK: true, Output: "lab stopped", SupervisorProtocolVersion: supervisorProtocolVersion}, nil
	}, nil)
}

// runDown starts down for session in the background and returns the channel
// that receives its result; the test does not finish before down returns.
func runDown(t *testing.T, session string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		application := newApplication()
		application.session = session
		done <- application.down()
	}()
	t.Cleanup(func() { <-finished })
	return done
}

// Test_ApplicationDown_WaitsForSupervisorExit verifies that down returns only
// after the acknowledging supervisor has released the session lock, so the
// next up does not find the session busy.
func Test_ApplicationDown_WaitsForSupervisorExit(t *testing.T) {
	directory, cleanup := tempUp(t, "down-wait")
	defer cleanup()
	holder := holdSessionLock(t, directory)
	stubAcknowledgedDown(t, nil)

	done := runDown(t, "down-wait")
	select {
	case err := <-done:
		t.Fatalf("down returned while the supervisor still held the session: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, holder.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("down did not return after the supervisor released the session")
	}
	require.NoError(t, probeSessionLock(directory))
}

// Test_ApplicationDown_SupervisorExitTimeout verifies that down fails with a
// bounded wait when the supervisor keeps the session lock.
func Test_ApplicationDown_SupervisorExitTimeout(t *testing.T) {
	directory, cleanup := tempUp(t, "down-timeout")
	defer cleanup()
	holdSessionLock(t, directory)
	stubAcknowledgedDown(t, nil)
	savedTimeout := supervisorExitTimeout
	t.Cleanup(func() { supervisorExitTimeout = savedTimeout })
	supervisorExitTimeout = 100 * time.Millisecond

	err := <-runDown(t, "down-timeout")
	require.EqualError(t, err, "lab supervisor did not exit within 100ms; it may still be finishing startup or shutdown; see "+filepath.Join(directory, "supervisor.log"))
}

// Test_ApplicationDown_FailedShutdownEndsWait verifies that a shutdown marker
// written during down ends the wait at once with the recorded failure.
func Test_ApplicationDown_FailedShutdownEndsWait(t *testing.T) {
	directory, cleanup := tempUp(t, "down-failed")
	defer cleanup()
	holdSessionLock(t, directory)
	stubAcknowledgedDown(t, func() error {
		return writeShutdownMarker(directory, "down", "sentinel failure")
	})

	select {
	case err := <-runDown(t, "down-failed"):
		require.EqualError(t, err, `lab shutdown failed at step "down": sentinel failure; run 'yanet-lab down' to retry cleanup`)
	case <-time.After(5 * time.Second):
		t.Fatal("down kept waiting after the supervisor recorded a failed shutdown")
	}
}

// Test_ApplicationDown_PriorShutdownMarkerKeepsWaiting verifies that a marker
// left by an earlier failed down does not end the wait of a retry.
func Test_ApplicationDown_PriorShutdownMarkerKeepsWaiting(t *testing.T) {
	directory, cleanup := tempUp(t, "down-retry")
	defer cleanup()
	require.NoError(t, writeShutdownMarker(directory, "down", "prior failure"))
	holder := holdSessionLock(t, directory)
	stubAcknowledgedDown(t, nil)

	done := runDown(t, "down-retry")
	select {
	case err := <-done:
		t.Fatalf("down returned on the prior shutdown marker: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, os.Remove(filepath.Join(directory, shutdownMarkerName)))
	require.NoError(t, holder.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("down did not return after the retried shutdown succeeded")
	}
}

// Test_ApplicationDown_LeftoverShutdownMarkerFails verifies that down fails
// when the supervisor has exited but left a shutdown marker that would block
// the next up.
func Test_ApplicationDown_LeftoverShutdownMarkerFails(t *testing.T) {
	directory, cleanup := tempUp(t, "down-leftover")
	defer cleanup()
	require.NoError(t, writeShutdownMarker(directory, "down", "prior failure"))
	stubAcknowledgedDown(t, nil)

	err := <-runDown(t, "down-leftover")
	require.EqualError(t, err, `lab shutdown failed at step "down": prior failure; run 'yanet-lab down' to retry cleanup`)
}

func TestUpReusesHealthyRunningSupervisor(t *testing.T) {
	_, cleanup := tempUp(t, "healthy-reuse")
	defer cleanup()
	var serveRunnerCalled bool
	stubCallAndServe(t,
		func(*application, request) (*response, error) {
			return &response{
				OK:                        true,
				Status:                    statusReady,
				Scopes:                    readyScopes(),
				SupervisorProtocolVersion: supervisorProtocolVersion,
			}, nil
		},
		func(*application, string) (*response, error) {
			serveRunnerCalled = true
			return nil, errors.New("serveRunner must not run on reuse")
		},
	)
	application := newApplication()
	application.json = true
	application.session = "healthy-reuse"
	stdout, err := captureStdout(t, func() error {
		return application.up()
	})
	require.NoError(t, err)
	require.False(t, serveRunnerCalled, "serveRunner must not run when a current-protocol Supervisor already answers OK")
	var decoded struct {
		OK                        bool   `json:"ok"`
		Status                    string `json:"status"`
		Protocol                  int    `json:"protocol"`
		SupervisorProtocolVersion int    `json:"supervisorProtocolVersion"`
		Scopes                    []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"scopes"`
	}
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.True(t, decoded.OK)
	require.Equal(t, statusReady, decoded.Status)
	require.Len(t, decoded.Scopes, len(lab.ScopeNames()))
	for _, scope := range decoded.Scopes {
		require.Equal(t, string(lab.StateReady), scope.State)
	}
	require.EqualValues(t, cliProtocolVersion, decoded.Protocol)
	require.EqualValues(t, supervisorProtocolVersion, decoded.SupervisorProtocolVersion)
}

func TestUpRechecksShutdownMarkerBeforeSpawn(t *testing.T) {
	// Marker is absent at the first check (so up proceeds past the gate) but
	// the test stub plants it before the second check (the TOCTOU re-check
	// immediately before serveRunner). The serveRunner stub would t.Fatal
	// if invoked, proving the re-check blocked the spawn.
	_, cleanup := tempUp(t, "marker-recheck")
	defer cleanup()

	stubCallAndServe(t,
		func(*application, request) (*response, error) {
			return nil, errors.New("connect: no such file or directory")
		},
		func(*application, string) (*response, error) {
			t.Fatal("serveRunner must not run when the second marker check rejects up")
			return nil, nil
		},
	)

	session := "marker-recheck"
	dir, _, err := sessionPaths(session)
	require.NoError(t, err)
	_ = dir

	var callCount int
	savedCheck := shutdownMarkerCheck
	t.Cleanup(func() { shutdownMarkerCheck = savedCheck })
	shutdownMarkerCheck = func(directory string) error {
		callCount++
		if callCount == 1 {
			return nil
		}
		require.NoError(t, os.WriteFile(filepath.Join(directory, shutdownMarkerName),
			[]byte(`{"status":"FAILED","step":"stop-vm","reason":"qemu timed out"}`), 0o600))
		return checkShutdownMarker(directory)
	}

	application := newApplication()
	application.session = session
	err = application.up()
	require.EqualError(t, err, `previous down failed at step "stop-vm": qemu timed out; run 'yanet-lab down' to retry cleanup`)
	require.GreaterOrEqual(t, callCount, 2, "up must invoke the marker check at least twice (initial + re-check before spawn)")
}

func TestUpAnnotatesReplacementAfterStaleTeardown(t *testing.T) {
	_, cleanup := tempUp(t, "replacement-test")
	defer cleanup()
	var callIndex int
	stubCallAndServe(t,
		func(m *application, value request) (*response, error) {
			callIndex++
			switch callIndex {
			case 1:
				// shutdownStaleSupervisor's initial status: stale protocol.
				return &response{OK: true, SupervisorProtocolVersion: 1}, nil
			case 2:
				// shutdownStaleSupervisor's down: success.
				return &response{OK: true, Output: "lab stopped"}, nil
			case 3:
				// shutdownStaleSupervisor's post-teardown poll: socket gone.
				return nil, errors.New("connect: no such file or directory")
			}
			return nil, errors.New("unexpected call")
		},
		func(*application, string) (*response, error) {
			return &response{
				OK:                        true,
				Output:                    "VM: running",
				SupervisorProtocolVersion: supervisorProtocolVersion,
			}, nil
		},
	)
	application := newApplication()
	application.json = true
	application.session = "replacement-test"
	stdout, err := captureStdout(t, func() error {
		return application.up()
	})
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(stdout, &decoded))
	require.Equal(t, "replaced stale supervisor (protocol 1); VM: running", decoded["output"])
	require.EqualValues(t, cliProtocolVersion, decoded["protocol"])
	require.EqualValues(t, supervisorProtocolVersion, decoded["supervisorProtocolVersion"])
	require.Equal(t, true, decoded["ok"])
}

func TestSessionUnhealthyIncludesReasonAndLogPath(t *testing.T) {
	err := sessionUnhealthy("lab is busy", "/tmp/yanet2-lab-0/abc/default/supervisor.log")
	require.EqualError(t, err, "session unhealthy: lab is busy; see /tmp/yanet2-lab-0/abc/default/supervisor.log")
}

func TestNoteProtocolReplacement(t *testing.T) {
	require.Equal(t, "replaced stale supervisor (protocol 1)", noteProtocolReplacement("", 1))
	require.Equal(t, "replaced stale supervisor (protocol 1); VM: running", noteProtocolReplacement("VM: running", 1))
	require.Equal(t, "replaced stale supervisor (protocol 0)", noteProtocolReplacement("", 0))
}

func TestProbeSessionLock(t *testing.T) {
	t.Run("absent lock file", func(t *testing.T) {
		require.NoError(t, probeSessionLock(t.TempDir()))
	})
	t.Run("free lock file", func(t *testing.T) {
		dir := t.TempDir()
		lock, err := os.OpenFile(filepath.Join(dir, "supervisor.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		require.NoError(t, err)
		require.NoError(t, lock.Close())
		require.NoError(t, probeSessionLock(dir))
	})
	t.Run("held lock file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "supervisor.lock")
		holder, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		require.NoError(t, err)
		defer holder.Close()
		require.NoError(t, syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
		err = probeSessionLock(dir)
		require.ErrorIs(t, err, errLabBusy)
		require.EqualError(t, err, labBusyError)
	})
}

func TestCheckShutdownMarkerAbsentIsNotBlocking(t *testing.T) {
	require.NoError(t, checkShutdownMarker(t.TempDir()))
}

func TestCheckShutdownMarkerAcceptsValidMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, shutdownMarkerName)
	require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"stop-vm","reason":"qemu timed out"}`), 0o600))
	err := checkShutdownMarker(dir)
	require.EqualError(t, err, `previous down failed at step "stop-vm": qemu timed out; run 'yanet-lab down' to retry cleanup`)
}

func TestCheckShutdownMarkerRejectsInvalidStates(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(string) string
	}{
		{
			name: "wrong mode",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"stop-vm","reason":"qemu timed out"}`), 0o600))
				// Open with explicit chmod after write so a restrictive umask
				// cannot silently turn this into a 0600 success case.
				require.NoError(t, os.Chmod(path, 0o644))
				return path
			},
		},
		{
			name: "symlink",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.Symlink("/etc/passwd", path))
				return path
			},
		},
		{
			name: "malformed JSON",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
				return path
			},
		},
		{
			name: "extra field",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"stop-vm","reason":"qemu timed out","extra":"x"}`), 0o600))
				return path
			},
		},
		{
			name: "missing field",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"stop-vm"}`), 0o600))
				return path
			},
		},
		{
			name: "wrong status",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"OK","step":"stop-vm","reason":"qemu timed out"}`), 0o600))
				return path
			},
		},
		{
			name: "empty step",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"","reason":"qemu timed out"}`), 0o600))
				return path
			},
		},
		{
			name: "non-string reason",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"stop-vm","reason":5}`), 0o600))
				return path
			},
		},
		{
			name: "oversize marker",
			prepare: func(dir string) string {
				path := filepath.Join(dir, shutdownMarkerName)
				padding := strings.Repeat("x", maxShutdownMarkerBytes+1)
				require.NoError(t, os.WriteFile(path, []byte(`{"status":"FAILED","step":"`+padding+`","reason":"r"}`), 0o600))
				return path
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.prepare(dir)
			err := checkShutdownMarker(dir)
			require.Error(t, err)
			require.Contains(t, err.Error(), "shutdown state unknown")
			require.Contains(t, err.Error(), "yanet-lab down")
		})
	}
}

func TestResetHappyPath(t *testing.T) {
	savedProbe := baselineReadyProbe
	t.Cleanup(func() { baselineReadyProbe = savedProbe })
	baselineReadyProbe = func() bool { return true }

	state := &supervisor{}

	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()

	restoreRan := 0
	restore := func() error {
		restoreRan++
		return nil
	}

	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, restore, nil, func() {})
		return nil
	})

	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "reset"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)
	require.Equal(t, "baseline restored", reply.Output)
	require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
	require.NoError(t, handlers.Wait())
	require.Equal(t, 1, restoreRan)
}

func TestResetRejectsMissingBaseline(t *testing.T) {
	savedProbe := baselineReadyProbe
	t.Cleanup(func() { baselineReadyProbe = savedProbe })
	baselineReadyProbe = func() bool { return false }

	state := &supervisor{}

	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()

	restore := func() error {
		t.Fatal("restore must not run when baselineReadyProbe returns false")
		return nil
	}

	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, restore, nil, func() {})
		return nil
	})

	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "reset"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.False(t, reply.OK)
	require.Equal(t, "baseline snapshot missing; run up again", reply.Error)
	require.Equal(t, supervisorProtocolVersion, reply.SupervisorProtocolVersion)
	require.NoError(t, handlers.Wait())

	_, statErr := os.Stat(filepath.Join(directory, shutdownMarkerName))
	require.True(t, os.IsNotExist(statErr), "no shutdown marker should be written when reset is rejected, got err=%v", statErr)
}

func TestWriteShutdownMarker(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writeShutdownMarker(dir, "down", "sentinel failure"))

	path := filepath.Join(dir, shutdownMarkerName)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "marker must be a regular file")
	require.Zero(t, info.Mode()&os.ModeSymlink, "marker must not be a symlink")
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got map[string]string
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, map[string]string{"status": "FAILED", "step": "down", "reason": "sentinel failure"}, got)
}

func TestDownWritesShutdownMarkerOnError(t *testing.T) {
	state := &supervisor{}
	sentinel := errors.New("test sentinel failure")
	shutdown := func() error { return sentinel }

	server, client := net.Pipe()
	defer client.Close()
	directory := t.TempDir()
	stopCalled := make(chan struct{})

	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, nil, shutdown, func() { close(stopCalled) })
		return nil
	})

	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "down"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)
	require.Equal(t, "lab stopped", reply.Output)
	require.NoError(t, handlers.Wait())
	select {
	case <-stopCalled:
		t.Fatal("failed shutdown must keep the supervisor available for retry")
	default:
	}

	path := filepath.Join(directory, shutdownMarkerName)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "marker must be a regular file")
	require.Zero(t, info.Mode()&os.ModeSymlink, "marker must not be a symlink")
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got map[string]string
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, map[string]string{"status": "FAILED", "step": "down", "reason": sentinel.Error()}, got)

	require.EqualError(t, checkShutdownMarker(directory),
		fmt.Sprintf("previous down failed at step \"down\": %s; run 'yanet-lab down' to retry cleanup", sentinel.Error()))
}

func TestDownRemovesPriorMarkerOnSuccess(t *testing.T) {
	state := &supervisor{}
	shutdown := func() error { return nil }

	directory := t.TempDir()
	require.NoError(t, writeShutdownMarker(directory, "down", "prior failure"))
	_, err := os.Stat(filepath.Join(directory, shutdownMarkerName))
	require.NoError(t, err)

	server, client := net.Pipe()
	defer client.Close()
	stopCalled := make(chan struct{})

	var handlers errgroup.Group
	handlers.Go(func() error {
		handleConnection(server, nil, directory, state, nil, shutdown, func() { close(stopCalled) })
		return nil
	})

	require.NoError(t, json.NewEncoder(client).Encode(request{Action: "down"}))
	var reply response
	require.NoError(t, decodeReply(client, &reply))
	require.True(t, reply.OK)

	select {
	case <-stopCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("stop callback not invoked within 5s")
	}
	require.NoError(t, handlers.Wait())

	_, err = os.Stat(filepath.Join(directory, shutdownMarkerName))
	require.True(t, os.IsNotExist(err), "prior marker should be gone after successful down, got err=%v", err)
}

// Test_ApplicationRun_JSONManifestEmitsOnlyFinalResult verifies that automatic
// startup never adds a second JSON document or masks a later transport error.
func Test_ApplicationRun_JSONManifestEmitsOnlyFinalResult(t *testing.T) {
	for _, command := range []string{"manifest", "scenario"} {
		for _, running := range []bool{false, true} {
			for _, outcome := range []string{"success", "manifest failure", "transport failure"} {
				t.Run(fmt.Sprintf("%s/running=%t/%s", command, running, outcome), func(t *testing.T) {
					_, cleanup := tempUp(t, "json-manifest")
					defer cleanup()
					path := filepath.Join("lab", "scenarios", "example", "manifest.yaml")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte("version: 1\nname: example\nsteps:\n  - name: inspect\n    argv: [/bin/true]\n"), 0o644))
					ready := &response{OK: true, Status: statusReady, SupervisorProtocolVersion: supervisorProtocolVersion}
					stubCallAndServe(t, func(_ *application, value request) (*response, error) {
						if value.Action == "status" {
							if !running {
								return nil, errors.New("not running")
							}
							return ready, nil
						}
						require.Equal(t, "manifest", value.Action)
						if outcome == "transport failure" {
							return nil, errors.New(outcome)
						}
						result := &response{OK: outcome == "success", Report: &lab.RunReport{Success: outcome == "success"}}
						if !result.OK {
							result.Error = outcome
						}
						return result, nil
					}, func(*application, string) (*response, error) {
						require.False(t, running)
						return ready, nil
					})
					argument := path
					if command == "scenario" {
						argument = "example"
					}
					originalArguments := os.Args
					t.Cleanup(func() { os.Args = originalArguments })
					os.Args = []string{"yanet-lab", "--json", "--session", "json-manifest", command, "run", argument}
					stdout, stderr, exitCode := captureApplicationOutput(t, newApplication().Run)
					require.Empty(t, stderr)
					var decoded response
					require.NoError(t, json.Unmarshal(stdout, &decoded))
					require.Equal(t, cliProtocolVersion, decoded.Protocol)
					if outcome == "success" {
						require.Zero(t, exitCode)
						require.True(t, decoded.OK)
						require.NotNil(t, decoded.Report)
					} else {
						require.Equal(t, 1, exitCode)
						require.False(t, decoded.OK)
						require.Equal(t, outcome, decoded.Error)
					}
				})
			}
		}
	}
}

// Test_DeadlineManifestRuntime_CommandsShareBudget verifies that cancellation
// between steps prevents the next command from receiving a fresh deadline.
func Test_DeadlineManifestRuntime_CommandsShareBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recording := &recordingManifestRuntime{}
		runtime := &deadlineManifestRuntime{ManifestRuntime: recording, deadline: time.Now().Add(time.Second)}
		_, err := runtime.ExecuteCommandWithTimeout("first", time.Hour)
		require.NoError(t, err)
		require.Equal(t, time.Second, recording.commandTimeout)
		time.Sleep(time.Second)
		_, err = runtime.ExecuteCommands("second", "third")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, recording.commandCalls)
	})
}
