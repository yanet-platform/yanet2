package framework

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// QEMUManager handles the complete lifecycle and operations of QEMU virtual machines
// for YANET functional testing. It provides comprehensive VM management including
// startup, networking configuration, filesystem sharing, and graceful shutdown.
//
// The manager supports:
//   - QEMU VM lifecycle management with proper resource cleanup
//   - Unix socket-based networking for packet injection and capture
//   - 9P filesystem sharing for host-VM file exchange
//   - Serial console and monitor interface access
//   - VM readiness detection and synchronization
//   - Parallel test execution with unique instance isolation
//
// All operations are thread-safe and support concurrent access patterns
// required for comprehensive network testing scenarios.
type QEMUManager struct {
	Name             string
	ImagePath        string
	WorkDir          string
	Command          *exec.Cmd
	LogsDir          string
	ConfigDir        string
	BuildDir         string
	TargetDir        string
	ProjectDir       string
	SerialPath       string
	MonitorPath      string
	SocketPaths      []string
	isReady          bool
	readySignal      chan bool
	Ninepmounted     atomic.Bool
	monitorConn      net.Conn
	serialConn       net.Conn
	serialBuffer     bytes.Buffer
	serialMutex      sync.Mutex
	serialLog        atomic.Value
	log              *zap.SugaredLogger
	readyMutex       sync.RWMutex
	instanceID       string
	sshPort          int
	enableSSHForward bool
	forceStop        bool
	serialReaderDone chan struct{}
	// processExit closes after the current process exits and stderr capture
	// finishes, so readiness failures can include its final diagnostics.
	// Each launch creates a fresh channel.
	processExit chan struct{}
	// processExitMsg holds a human-readable classification of the process exit
	// (exit code, signal, core dump) written by the supervisor goroutine before
	// closing processExit. Safe to read after processExit is closed.
	processExitMsg string
	// pidfd is the kernel process handle captured at fork. The numeric PID
	// stays a log-only diagnostic: signals and exit observations go through
	// this handle, so a reused numeric PID can never receive or evade them.
	// A nil handle means no launch happened, so every construction path,
	// including zero-value literals, fails closed.
	pidfd *int
	// TemplateOverlay is an optional path to a qcow2 overlay that already
	// contains a reusable VM snapshot. When set, Start() copies it instead
	// of creating a blank overlay, then boots with -loadvm TemplateSnapshotName.
	TemplateOverlay string
	// TemplateSnapshotName is the snapshot name loaded from TemplateOverlay.
	// When empty, Start() falls back to BootedSnapshotName.
	TemplateSnapshotName string
}

const maxSerialBufferSize = 8 << 20

// serialTrimMargin allows the serial buffer to exceed its cap by up to 2 MiB
// before trimming, so a full-buffer copy happens at most once per 2 MiB of new
// output rather than on every line once the cap is reached. Marker-aware
// trimming is a follow-up; for now, the larger buffer reduces the chance of
// losing an active command's start marker.
const serialTrimMargin = 2 << 20

// NewQEMUManager creates and initializes a new QEMU manager instance for virtual
// machine testing. The manager sets up all necessary directories, generates unique
// instance identifiers for parallel execution, and configures filesystem sharing
// paths for host-VM communication.
//
// The initialization process includes:
//   - Unique instance ID generation for parallel test isolation
//   - Working directory creation in system temporary space
//   - Project root detection for build and target directory sharing
//   - Socket path configuration for VM networking and console access
//
// Parameters:
//   - name: Name of this manager
//   - imagePath: Path to the QEMU disk image file (must exist and be accessible)
//   - logger: Structured logger for debugging and monitoring VM operations
//
// Returns:
//   - *QEMUManager: Configured QEMU manager ready for VM startup
//   - error: An error if project root detection fails or paths are invalid
//
// Example:
//
//	manager, err := NewQEMUManager("main", "/path/to/vm-image.qcow2", logger)
//	if err != nil {
//	    log.Fatalf("Failed to create QEMU manager: %v", err)
//	}
func NewQEMUManager(name string, imagePath string, logger *zap.SugaredLogger) (*QEMUManager, error) {
	return newQEMUManager(name, imagePath, logger, "")
}

func newQEMUManager(name string, imagePath string, logger *zap.SugaredLogger, projectRoot string) (*QEMUManager, error) {
	// Use /tmp directly to keep UNIX socket paths under the 104-byte limit.
	// The macOS TMPDIR (/var/folders/.../) is too long for socket paths.
	workDir, err := os.MkdirTemp("/tmp", fmt.Sprintf("yvm-%s-", name))
	if err != nil {
		return nil, fmt.Errorf("failed to create work directory: %w", err)
	}
	instanceID := filepath.Base(workDir)

	// Determine project root directory
	if projectRoot == "" {
		projectRoot, err = findProjectRoot()
		if err != nil {
			return nil, fmt.Errorf("failed to determine project root directory: %w", err)
		}
	}
	buildDir := filepath.Join(projectRoot, "build")
	targetDir := filepath.Join(projectRoot, "target")

	qemuLog := logger.Named("QEMU")
	q := &QEMUManager{
		Name:        name,
		ImagePath:   imagePath,
		WorkDir:     workDir,
		LogsDir:     filepath.Join(workDir, "logs"),
		ConfigDir:   filepath.Join(workDir, "config"),
		BuildDir:    buildDir,
		TargetDir:   targetDir,
		ProjectDir:  projectRoot,
		readySignal: make(chan bool, 1),
		log:         qemuLog,
		instanceID:  instanceID,
		SerialPath:  filepath.Join(workDir, "serial.sock"),
		MonitorPath: filepath.Join(workDir, "monitor.sock"),
	}
	q.serialLog.Store(qemuLog)
	return q, nil
}

const (
	// BootedSnapshotName is the name of the QEMU snapshot saved after a
	// clean boot. When a pool VM's overlay contains this snapshot, Start()
	// restores it instantly via -loadvm instead of waiting ~44s for boot.
	BootedSnapshotName    = "booted"
	bootedTemplateVersion = "v5"
)

// OverlayHasSnapshot returns true if the given qcow2 image contains a
// snapshot with the given name.
func OverlayHasSnapshot(imagePath, name string) bool {
	out, err := exec.Command("qemu-img", "snapshot", "-l", imagePath).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), name)
}

// Start launches a QEMU virtual machine. When TemplateOverlay is set the
// overlay is copied from it and QEMU starts with -loadvm for the requested
// TemplateSnapshotName, skipping the slow cold boot path.
//
// Returns (true, nil) when booted from snapshot, (false, nil) when doing
// a full cold boot.
func (q *QEMUManager) Start() (bool, error) {
	q.sshPort = 0

	// Check if there's already a running QEMU process with the same VM name
	vmName := "yanet-test-vm-" + q.Name
	if err := q.checkForExistingVM(vmName); err != nil {
		return false, err
	}

	// Check if QEMU is available
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		return false, fmt.Errorf("qemu-system-x86_64 not found in PATH: %w", err)
	}

	// Check if image file exists
	if _, err := os.Stat(q.ImagePath); err != nil {
		return false, fmt.Errorf("QEMU image %s not found: %w", q.ImagePath, err)
	}

	size, err := VMSizeFromEnv()
	if err != nil {
		return false, err
	}

	// Create working directories
	q.log.Debug("Creating logs directory...")
	if err := os.MkdirAll(q.LogsDir, 0755); err != nil {
		return false, fmt.Errorf("failed to create logs directory: %w", err)
	}
	q.log.Debug("Logs directory created.")

	q.log.Debug("Creating config directory...")
	if err := os.MkdirAll(q.ConfigDir, 0755); err != nil {
		return false, fmt.Errorf("failed to create config directory: %w", err)
	}
	q.log.Debug("Config directory created.")

	// Reset readiness and serial state for fresh start.
	q.isReady = false
	q.readySignal = make(chan bool, 1)
	q.serialReaderDone = nil

	// Generate socket paths for Unix stream interface
	q.log.Debug("Generating socket paths...")
	q.SocketPaths = make([]string, 2)
	for i := range q.SocketPaths {
		// Use /tmp/ directory like in working Makefile configuration
		q.SocketPaths[i] = filepath.Join("/tmp", fmt.Sprintf("yanetvm_%s_sockdev_%d.sock", q.instanceID, i))
	}
	q.log.Debug("Socket paths generated.")

	// Detect OS
	osType := runtime.GOOS

	// Create or copy the QCOW2 overlay. When TemplateOverlay is set,
	// copy it (it already contains the "booted" snapshot) and start
	// with -loadvm to skip the ~44s Linux boot. Otherwise create a
	// fresh blank overlay.
	overlayPath := filepath.Join(q.WorkDir, "overlay.qcow2")
	absImagePath, err := filepath.Abs(q.ImagePath)
	if err != nil {
		return false, fmt.Errorf("failed to resolve image path: %w", err)
	}

	fromSnapshot := false
	templateSnapshot := q.TemplateSnapshotName
	if templateSnapshot == "" {
		templateSnapshot = BootedSnapshotName
	}
	if q.TemplateOverlay != "" {
		// Copy the template overlay and load the requested snapshot from it.
		if err := copyFile(q.TemplateOverlay, overlayPath); err != nil {
			return false, fmt.Errorf("failed to copy template overlay: %w", err)
		}
		fromSnapshot = true
		q.log.Infof("Copied template overlay %s; will boot from %q snapshot", q.TemplateOverlay, templateSnapshot)
	} else {
		// Create a blank overlay backed by the base image.
		createOverlay := exec.Command("qemu-img", "create",
			"-f", "qcow2",
			"-F", "qcow2",
			"-b", absImagePath,
			overlayPath,
		)
		if out, err := createOverlay.CombinedOutput(); err != nil {
			return false, fmt.Errorf("failed to create QCOW2 overlay: %w\noutput: %s", err, out)
		}
		q.log.Debugf("Created QCOW2 overlay: %s -> %s", overlayPath, absImagePath)
	}

	args := machineArgs(vmName, size)

	// OS-specific configuration
	if osType == "linux" {
		if KVMAvailable() {
			args = append(args, "-enable-kvm")
		}
	}

	args = append(args, overlayDriveArgs(overlayPath)...)

	// When booting from a template overlay, restore VM state instantly via -loadvm.
	if fromSnapshot {
		args = append(args, "-loadvm", templateSnapshot)
	}

	// Network interface configuration. SSH forwarding, when enabled, is
	// added over the monitor once the monitor and serial consoles are
	// connected, instead of baked into this netdev.
	args = append(args, "-netdev", "user,id=net0")

	args = append(args,
		"-device", "virtio-net-pci,netdev=net0,mac=AA:BB:CC:DD:CA:B0",
		"-netdev", "stream,id=net1,server=on,addr.type=unix,addr.path="+q.SocketPaths[0],
		"-device", "virtio-net-pci,bus=pcie.1,netdev=net1,mac=52:54:00:6b:ff:a5,disable-legacy=on,disable-modern=off,iommu_platform=on,ats=on,vectors=10",
		"-netdev", "stream,id=net2,server=on,addr.type=unix,addr.path="+q.SocketPaths[1],
		"-device", "virtio-net-pci,bus=pcie.2,netdev=net2,mac=52:54:00:11:00:03,disable-legacy=on,disable-modern=off,iommu_platform=on,ats=on,vectors=10",
	)

	// Add 9P filesystem sharing for YANET logs and configuration
	// This allows the VM to access host files for testing
	// Match the mount configuration used in Makefile
	args = append(args,
		// Share temporary directory for logs
		"-fsdev", "local,id=fsdev0,path="+q.LogsDir+",security_model=none",
		"-device", "virtio-9p-pci,fsdev=fsdev0,mount_tag=logs",
		// Share temporary directory for configuration
		"-fsdev", "local,id=fsdev1,path="+q.ConfigDir+",security_model=none",
		"-device", "virtio-9p-pci,fsdev=fsdev1,mount_tag=config",
		// Share build directory
		"-fsdev", "local,id=fsdev2,path="+q.BuildDir+",security_model=none,readonly=on",
		"-device", "virtio-9p-pci,fsdev=fsdev2,mount_tag=build",
		// Share target directory
		"-fsdev", "local,id=fsdev3,path="+q.TargetDir+",security_model=none,readonly=on",
		"-device", "virtio-9p-pci,fsdev=fsdev3,mount_tag=target",
		// Share all code directory
		"-fsdev", "local,id=fsdev4,path="+q.ProjectDir+",security_model=none,readonly=on",
		"-device", "virtio-9p-pci,fsdev=fsdev4,mount_tag=yanet2",
	)

	qemuLogfile := filepath.Join(q.WorkDir, "yanet-test-vm.log")
	// Logging and display options - using unix sockets
	args = append(args,
		"-D", qemuLogfile,
		"-serial", fmt.Sprintf("unix:%s,server=on", q.SerialPath),
		"-monitor", fmt.Sprintf("unix:%s,server=on", q.MonitorPath),
		"-display", "none",
		"-no-reboot",
	)
	// Create log file for QEMU output
	logFile := filepath.Join(q.WorkDir, "qemu-output.log")
	logWriter, err := os.Create(logFile)
	if err != nil {
		return false, fmt.Errorf("failed to create log file: %w", err)
	}

	// Start QEMU
	q.Command = exec.Command("qemu-system-x86_64", args...)

	q.log.Debugf("Starting QEMU with command: %s %s", q.Command.Path, strings.Join(args, " "))
	q.log.Debugf("QEMU logs will be written to: %s", logFile)

	// Create stderr pipe for logging
	stderr, err := q.Command.StderrPipe()
	if err != nil {
		_ = logWriter.Close()
		return false, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	// Initialise process-supervision state for this start after all setup that
	// can fail without starting a process has succeeded.
	q.processExit = make(chan struct{})
	q.processExitMsg = ""
	// The kernel fixes the process identity at fork and hands its handle to
	// this launch; no later path may re-derive the identity from the numeric
	// PID.
	q.armPidfdAtLaunch(q.Command)

	// Start QEMU process
	exitCh := q.processExit
	if err := q.Command.Start(); err != nil {
		_ = stderr.Close()
		_ = logWriter.Close()
		q.processExitMsg = fmt.Sprintf("start failed: %v", err)
		close(exitCh)
		return false, fmt.Errorf("failed to start QEMU: %w", err)
	}

	go q.superviseProcess(q.Command, stderr, logWriter, exitCh)

	// A kernel that cannot hand the pidfd over leaves this launch without an
	// owner-safe signal path: fail closed instead of falling back to the
	// numeric PID. The kill below is the single documented cleanup exception
	// to the handle-only signal rule: the child is this launch's direct,
	// un-reaped child, so the kernel cannot have recycled its numeric PID
	// yet, and the supervisor's terminal wait below reaps it. A failed kill
	// is tolerable, because the child may have died on its own and the
	// launch is failing either way.
	if !q.pidfdCaptured() {
		_ = q.Command.Process.Kill()
		<-exitCh
		return false, fmt.Errorf("qemu launch provided no pidfd; refusing the numeric-PID fallback")
	}

	// Wait a bit and check if process is still running
	time.Sleep(1 * time.Second)

	select {
	case <-exitCh:
		logContent, _ := os.ReadFile(logFile)
		logContentQ, _ := os.ReadFile(qemuLogfile)
		return false, fmt.Errorf("QEMU exited early (%s). Log content: %s; QEMU log content: %s", q.processExitMsg, string(logContent), string(logContentQ))
	default:
	}

	// The exit observation is the launch handle: POLLIN means the kernel
	// reports the process exited, and a poll failure is a diagnostic that
	// fails the launch, never a verdict that the process is alive.
	exited, err := q.pidfdExited()
	if err != nil {
		logContent, _ := os.ReadFile(logFile)
		logContentQ, _ := os.ReadFile(qemuLogfile)
		return false, fmt.Errorf("failed to poll the QEMU pidfd (may be dead): %w. Log content: %s; QEMU log content: %s", err, string(logContent), string(logContentQ))
	}
	if exited {
		logContent, _ := os.ReadFile(logFile)
		logContentQ, _ := os.ReadFile(qemuLogfile)
		return false, fmt.Errorf("QEMU exited early (%s). Log content: %s; QEMU log content: %s", q.exitReason(exitCh), string(logContent), string(logContentQ))
	}

	q.log.Debugf("QEMU process started with PID: %d", q.Command.Process.Pid)

	if err := q.connectToMonitor(); err != nil {
		logContent, _ := os.ReadFile(logFile)
		logContentQ, _ := os.ReadFile(qemuLogfile)
		return false, fmt.Errorf("failed to connect to monitor (may be dead): %w. Log content: %s; QEMU log content: %s", err, string(logContent), string(logContentQ))
	}
	q.log.Debugf("Successfully connected to monitor at %s", q.MonitorPath)

	// Connect to serial console via unix socket
	if err := q.connectToSerial(); err != nil {
		return false, fmt.Errorf("failed to connect to serial console: %w", err)
	}
	q.log.Debugf("Successfully connected to serial console at %s", q.SerialPath)

	// When booting from snapshot, the restored shell produces no output
	// until prompted. Poke the console once so the prompt-aware scanner
	// receives it. During cold boot the prompt arrives naturally and no
	// writes are needed.
	if fromSnapshot {
		if stdin := q.GetStdin(); stdin != nil {
			_, _ = stdin.Write([]byte("\n\n"))
		}
	}

	q.startSerialReader()

	// The monitor gives no reply until a client has also connected to the
	// serial socket, so the forward is added only now that both consoles
	// are wired up.
	if q.enableSSHForward || ShouldKeepVMAlive() {
		if err := q.configureSSHHostForward(q.enableSSHForward, q.SendMonitorCommand); err != nil {
			return false, q.stopAfterStartupError(err)
		}
	}

	return fromSnapshot, nil
}

// overlayDriveArgs attaches the VM's writable overlay as its disk, with host
// flushes turned off.
//
// The overlay is scratch state that is deleted with its VM, so durability
// across a host crash buys nothing. Flushes are not free: the first snapshot
// saved after a restore copies the restored snapshot's clusters on write, and
// with flushes on, each metadata update in that copy waits for the host disk,
// which on a busy shared disk took over two minutes. Pausing the VM still
// hands QEMU's own caches to the host, so a paused VM's overlay copies
// consistently.
func overlayDriveArgs(overlayPath string) []string {
	return []string{
		"-drive", fmt.Sprintf("file=%s,if=virtio,format=qcow2,cache=unsafe", overlayPath),
	}
}

func (q *QEMUManager) stopAfterStartupError(startErr error) error {
	forceStop := q.forceStop
	q.ForceStop()
	stopErr := q.Stop()
	q.forceStop = forceStop
	if stopErr != nil {
		return errors.Join(startErr, fmt.Errorf("stop failed after startup error: %w", stopErr))
	}
	return startErr
}

// addSSHHostForward asks the QEMU monitor to add a hostfwd rule for SSH,
// leaving port 0 for the kernel to assign. QEMU binds and holds that port
// itself, so no other process can race for it the way it could with a port
// picked ahead of time on the host.
func (q *QEMUManager) addSSHHostForward(send func(string) (string, error)) error {
	resp, err := send("hostfwd_add net0 tcp:127.0.0.1:0-:22")
	if err != nil {
		return fmt.Errorf("add SSH host forward: %w", err)
	}
	if resp != "" {
		return fmt.Errorf("add SSH host forward: monitor returned %s", resp)
	}

	info, err := send("info usernet")
	if err != nil {
		return fmt.Errorf("query SSH host forward: %w", err)
	}
	port, err := parseUsernetSSHPort(info)
	if err != nil {
		return fmt.Errorf("parse SSH host forward: %w", err)
	}

	q.sshPort = port
	q.log.Infof("SSH port forwarding enabled: 127.0.0.1:%d -> VM:22", q.sshPort)
	return nil
}

func (q *QEMUManager) configureSSHHostForward(required bool, send func(string) (string, error)) error {
	q.sshPort = 0
	if err := q.addSSHHostForward(send); err != nil {
		if required {
			return fmt.Errorf("required SSH forwarding failed: %w", err)
		}
		q.log.Warnf("Keep VM alive mode: %v; SSH access will be unavailable", err)
	}
	return nil
}

// parseUsernetSSHPort extracts the host-side port of the guest-port-22
// hostfwd row from "info usernet" output, tolerating other forwards being
// listed alongside it. Row format:
//
//	Protocol[State]    FD  Source Address  Port   Dest. Address  Port RecvQ SendQ
//	TCP[HOST_FORWARD]  12       127.0.0.1 43007       10.0.2.15    22     0     0
func parseUsernetSSHPort(output string) (int, error) {
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[0] != "TCP[HOST_FORWARD]" || fields[2] != "127.0.0.1" || fields[5] != "22" {
			continue
		}
		if port, err := strconv.Atoi(fields[3]); err == nil && port > 0 && port <= 65535 {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no SSH (guest port 22) host forward found in %q", output)
}

// Stop performs graceful termination of the QEMU virtual machine and comprehensive
// cleanup of all associated resources. This method ensures proper resource
// deallocation and prevents resource leaks in testing environments.
//
// The cleanup process includes:
//   - Graceful closure of monitor and serial console connections
//   - QEMU process termination with proper signal handling
//   - Working directory and temporary file cleanup
//   - Unix socket file removal from filesystem
//   - Error collection and reporting for failed cleanup operations
//
// Multiple cleanup errors are collected and returned as a combined error
// to provide comprehensive information about any cleanup failures.
//
// Returns:
//   - error: A combined error if any cleanup operations fail, or nil if successful
//
// Example:
//
//	if err := manager.Stop(); err != nil {
//	    log.Errorf("VM cleanup encountered errors: %v", err)
//	}
func (q *QEMUManager) Stop() error {
	var errs []error
	q.stopSerialReader()

	// Close connections first (avoid double closing)
	if q.monitorConn != nil {
		if err := q.monitorConn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close monitor connection: %w", err))
		}
		q.monitorConn = nil
	}
	q.serialMutex.Lock()
	if q.serialConn != nil {
		if err := q.serialConn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close serial connection: %w", err))
		}
		q.serialConn = nil
	}
	q.serialMutex.Unlock()

	// Kill QEMU process if still running (unless VM should be kept alive).
	// If the process already exited on its own, skip Kill and drain the
	// supervisor goroutine so it cannot write to a closed log file after
	// WorkDir cleanup.
	if ShouldKeepVMAlive() && !q.forceStop {
		if q.Command != nil && q.Command.Process != nil {
			q.log.Infof("Keeping VM alive (PID: %d) for manual debugging", q.Command.Process.Pid)
		}
		q.log.Infof("Serial console socket: %s", q.SerialPath)
		q.log.Infof("To connect: socat - UNIX-CONNECT:%s", q.SerialPath)
		if q.sshPort != 0 {
			q.log.Infof("SSH: ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null root@localhost -p %d", q.sshPort)
		}
	} else {
		alreadyExited := false
		if q.processExit != nil {
			select {
			case <-q.processExit:
				alreadyExited = true
			default:
			}
		}
		// The kill goes through the launch handle, so it reaches the identity
		// the kernel fixed at fork; a reused numeric PID can never receive it.
		if !alreadyExited && q.processExit != nil && q.pidfdCaptured() {
			if err := q.signalPidfd(unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
				errs = append(errs, fmt.Errorf("failed to kill QEMU process: %w", err))
			}
		}
		// Wait for the supervisor goroutine to finish so it does not race
		// with WorkDir cleanup below.
		if q.processExit != nil {
			<-q.processExit
			// The handle's job ended with the terminal wait: release it only
			// after the supervisor reaped the process.
			q.releasePidfd()
		}
	}

	// Cleanup working directory and socket files (unless artifacts should be preserved)
	if IsDebugEnabled() {
		q.log.Infof("Preserving QEMU artifacts in: %s", q.WorkDir)
		q.log.Infof("Socket files preserved:")
		for i, path := range q.SocketPaths {
			q.log.Infof("  Interface %d: %s", i, path)
		}
	} else {
		if err := os.RemoveAll(q.WorkDir); err != nil {
			errs = append(errs, fmt.Errorf("failed to cleanup working directory: %w", err))
		}

		// Only remove socket files if not preserving artifacts
		for _, path := range q.SocketPaths {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("failed to remove socket file %s: %w", path, err))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors during cleanup: %v", errs)
	}
	return nil
}

// GetStdin returns the stdin pipe for the QEMU process
func (q *QEMUManager) GetStdin() io.WriteCloser {
	q.serialMutex.Lock()
	conn := q.serialConn
	q.serialMutex.Unlock()
	if conn != nil {
		return conn
	}
	if err := q.connectToSerial(); err != nil {
		q.log.Errorf("Failed to connect to serial console: %v", err)
		return nil
	}
	q.serialMutex.Lock()
	conn = q.serialConn
	q.serialMutex.Unlock()
	return conn
}

// SSHPort returns the loopback port forwarded to the guest SSH server.
func (q *QEMUManager) SSHPort() int {
	return q.sshPort
}

// EnableSSHForward configures a loopback SSH forward for this VM.
func (q *QEMUManager) EnableSSHForward() {
	q.enableSSHForward = true
}

// AttachSerial gives a caller exclusive access to the serial console.
//
// The returned release function restores the framework's serial reader and
// waits for a fresh prompt before another framed command can run.
func (q *QEMUManager) AttachSerial() (net.Conn, func() error, error) {
	q.stopSerialReader()
	if err := q.connectToSerial(); err != nil {
		return nil, nil, fmt.Errorf("connect serial for attachment: %w", err)
	}
	q.serialMutex.Lock()
	connection := q.serialConn
	q.serialMutex.Unlock()
	release := func() error {
		q.serialMutex.Lock()
		if q.serialConn != nil {
			_ = q.serialConn.Close()
			q.serialConn = nil
		}
		q.serialMutex.Unlock()
		q.setVMReady(false)
		q.resetSerialBuffer()
		var lastErr error
		for range 3 {
			q.readySignal = make(chan bool, 1)
			if err := q.connectToSerial(); err != nil {
				lastErr = err
				time.Sleep(200 * time.Millisecond)
				continue
			}
			q.startSerialReader()
			stdin := q.GetStdin()
			if stdin != nil {
				_, lastErr = stdin.Write([]byte("\n"))
			}
			if lastErr == nil {
				lastErr = q.WaitForReady(min(VMReadyTimeout(), 20*time.Second))
			}
			if lastErr == nil {
				return nil
			}
			q.stopSerialReader()
		}
		return fmt.Errorf("restore serial reader after 3 attempts: %w", lastErr)
	}
	return connection, release, nil
}

// ForceStop makes Stop terminate this VM even when the test keep-alive mode is set.
func (q *QEMUManager) ForceStop() {
	q.forceStop = true
}

// AbortSerial stops the serial reader and closes the serial connection,
// causing in-flight ExecuteCommand calls to fail immediately. The caller
// must reconnect (via reset/up) before issuing further guest commands.
func (q *QEMUManager) AbortSerial() {
	q.stopSerialReader()
	q.serialMutex.Lock()
	if q.serialConn != nil {
		_ = q.serialConn.Close()
		q.serialConn = nil
	}
	q.serialMutex.Unlock()
}

// RestartSerial reconnects the serial console and restarts the reader
// goroutine after an AbortSerial call. Use this to restore command execution
// capability after an abort.
func (q *QEMUManager) RestartSerial() error {
	q.setVMReady(false)
	q.readySignal = make(chan bool, 1)
	q.resetSerialBuffer()
	if err := q.connectToSerial(); err != nil {
		return err
	}
	if stdin := q.GetStdin(); stdin != nil {
		_, _ = stdin.Write([]byte("\n\n"))
	}
	q.startSerialReader()
	readyTimeout := VMReadyTimeout()
	readyTimeout = min(readyTimeout, 20*time.Second)
	if err := q.WaitForReady(readyTimeout); err != nil {
		return fmt.Errorf("wait for ready after serial restart: %w", err)
	}
	return nil
}

// resetSerialBuffer clears the accumulated serial console output buffer.
func (q *QEMUManager) resetSerialBuffer() {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	q.serialBuffer.Reset()
}

func (q *QEMUManager) discardSerialThrough(marker string) {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	data := q.serialBuffer.Bytes()
	scanSize := maxSerialBufferSize/2 + len(marker)
	if len(data) > scanSize {
		data = data[len(data)-scanSize:]
	}
	if _, after, ok := bytes.CutLast(data, []byte(marker)); ok {
		remainder := append([]byte(nil), after...)
		remainder = bytes.TrimPrefix(remainder, []byte{'\n'})
		q.serialBuffer.Reset()
		q.serialBuffer.Write(remainder)
	}
}

// serialBufferContains reports whether the serial console buffer contains marker.
func (q *QEMUManager) serialBufferContains(marker string) bool {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	data := q.serialBuffer.Bytes()
	// Scan the full tail retained after trimming so a still-retained marker
	// remains visible until it is explicitly discarded.
	scanSize := maxSerialBufferSize/2 + len(marker)
	if len(data) > scanSize {
		data = data[len(data)-scanSize:]
	}
	return bytes.Contains(data, []byte(marker))
}

func (q *QEMUManager) serialBufferContainsCompletionMarker(startMarker, endMarker string) bool {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	data := q.serialBuffer.Bytes()
	scanSize := maxSerialBufferSize/2 + len(endMarker)
	if len(data) > scanSize {
		data = data[len(data)-scanSize:]
	}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if bytes.Contains(line, []byte(startMarker)) {
			continue
		}
		for rest := line; ; {
			index := bytes.Index(rest, []byte(endMarker))
			if index < 0 {
				break
			}
			prefix := rest[:index]
			if bytes.HasSuffix(prefix, []byte{'='}) {
				digits := prefix[:len(prefix)-1]
				separator := bytes.LastIndexByte(digits, '=')
				if separator < 0 || separator+1 == len(digits) {
					rest = rest[index+len(endMarker):]
					continue
				}
				valid := true
				for _, digit := range digits[separator+1:] {
					if digit < '0' || digit > '9' {
						valid = false
						break
					}
				}
				if valid {
					return true
				}
			}
			rest = rest[index+len(endMarker):]
		}
	}
	return false
}

func (q *QEMUManager) hasSerialConnection() bool {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	return q.serialConn != nil
}

// serialBufferSnapshot returns the current contents of the serial console output buffer.
func (q *QEMUManager) serialBufferSnapshot() string {
	q.serialMutex.Lock()
	defer q.serialMutex.Unlock()
	return q.serialBuffer.String()
}

// setSerialLogger atomically replaces the logger used by the readSerial goroutine.
func (q *QEMUManager) setSerialLogger(log *zap.SugaredLogger) {
	q.serialLog.Store(log)
}

// getSerialLog returns the current serial logger.
func (q *QEMUManager) getSerialLog() *zap.SugaredLogger {
	return q.serialLog.Load().(*zap.SugaredLogger)
}

// classifyProcessExit turns an exec.Cmd exit error into a stable diagnostic
// string distinguishing normal exit, non-zero exit code, and signal death
// (including core-dump state).
func classifyProcessExit(cmd *exec.Cmd, waitErr error) string {
	if waitErr == nil {
		return fmt.Sprintf("exit code %d", cmd.ProcessState.ExitCode())
	}
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		ps := exitErr.ProcessState
		msg := fmt.Sprintf("exit code %d", ps.ExitCode())
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				sig := ws.Signal()
				msg = fmt.Sprintf("killed by signal %d (%s)", sig, sig)
				if ws.CoreDump() {
					msg += " (core dumped)"
				}
			}
		}
		return msg
	}
	return waitErr.Error()
}

// armPidfdAtLaunch asks the kernel to hand the process handle over at fork.
// The handle is the only process identity the signal and exit-observation
// paths use afterwards; the numeric PID stays a log-only diagnostic. A nil
// handle means no launch happened, so zero-value construction stays
// fail-closed.
func (q *QEMUManager) armPidfdAtLaunch(command *exec.Cmd) {
	fd := -1
	q.pidfd = &fd
	command.SysProcAttr = &syscall.SysProcAttr{PidFD: q.pidfd}
}

// pidfdCaptured reports whether the launch holds the kernel process handle.
func (q *QEMUManager) pidfdCaptured() bool {
	return q.pidfd != nil && *q.pidfd >= 0
}

// signalPidfd sends sig to the process identity the kernel fixed at fork, so
// a reused numeric PID can never receive it.
func (q *QEMUManager) signalPidfd(sig unix.Signal) error {
	if !q.pidfdCaptured() {
		return errors.New("no launch pidfd to signal")
	}
	return unix.PidfdSendSignal(*q.pidfd, sig, nil, 0)
}

// pidfdPollVerdict classifies one poll result from the launch handle.
// POLLERR and POLLNVAL mean the observation itself failed, so they surface
// as errors and never as a verdict that the process is alive or dead.
// POLLIN and POLLHUP are the only exit proofs: a pidfd is never readable
// while the process lives, and it keeps reporting readiness after the
// terminal wait reaps the process.
func pidfdPollVerdict(count int, revents int16) (bool, error) {
	if revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
		return false, errors.New("polling the launch pidfd failed")
	}
	return count == 1 && revents&(unix.POLLIN|unix.POLLHUP) != 0, nil
}

// pidfdExited reports whether the kernel marked the process exited. A live
// process reports no event; a poll failure is an error, never a verdict that
// the process is alive or dead.
func (q *QEMUManager) pidfdExited() (bool, error) {
	if !q.pidfdCaptured() {
		return false, errors.New("no launch pidfd to poll")
	}
	fds := []unix.PollFd{{Fd: int32(*q.pidfd), Events: unix.POLLIN}}
	for {
		count, err := unix.Poll(fds, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return false, err
		}
		// Revents is written into the slice element, not a copy kept outside.
		return pidfdPollVerdict(count, fds[0].Revents)
	}
}

// exitReason returns the supervisor's classified exit reason once its
// publication is observable, and a generic kernel observation otherwise.
// processExitMsg is written by the supervisor goroutine, so it is safe to
// read only after a receive from exitCh: the supervisor writes the field
// before closing the channel, and the receive establishes publication. The
// kernel can report the exit while the supervisor still drains stderr, and
// polling the handle synchronizes the kernel, not Go memory.
func (q *QEMUManager) exitReason(exitCh <-chan struct{}) string {
	select {
	case <-exitCh:
		if q.processExitMsg != "" {
			return q.processExitMsg
		}
	default:
	}
	return "pidfd reports the process exited"
}

// releasePidfd closes the launch handle after the terminal wait reaped the
// process; releasing earlier would leave later signals without a safe
// identity.
func (q *QEMUManager) releasePidfd() {
	if q.pidfdCaptured() {
		_ = unix.Close(*q.pidfd)
		*q.pidfd = -1
	}
}

// superviseProcess publishes process completion after its stderr is drained.
//
// Waiting closes the command's pipe, so the reader must finish first. The
// completion signal also protects the log from cleanup while it is written.
func (m *QEMUManager) superviseProcess(command *exec.Cmd, stderr io.ReadCloser, logWriter *os.File, exited chan struct{}) {
	m.captureStderr(stderr, logWriter)
	waitErr := command.Wait()
	m.processExitMsg = classifyProcessExit(command, waitErr)
	m.log.Desugar().Debug("qemu process exited", zap.String("status", m.processExitMsg))
	close(exited)
}

// captureStderr captures QEMU stderr into the per-VM log file and mirrors
// every line through the harness logger so the retained test.log carries
// QEMU diagnostics without requiring a separate artifact upload.
func (q *QEMUManager) captureStderr(stderr io.ReadCloser, logWriter *os.File) {
	defer func() {
		if r := recover(); r != nil {
			q.log.Errorf("captureStderr recovered panic: %v", r)
		}
	}()
	defer func() {
		if err := stderr.Close(); err != nil {
			q.log.Errorf("Failed to close stderr pipe: %v", err)
		}
		if err := logWriter.Close(); err != nil {
			q.log.Errorf("Failed to close log file: %v", err)
		}
	}()
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		line := scanner.Text()
		if _, err := logWriter.WriteString("STDERR: " + line + "\n"); err != nil {
			q.log.Errorf("Failed to write stderr to log file: %v", err)
		}
		q.log.Debugf("QEMU stderr: %s", line)
	}
	if err := scanner.Err(); err != nil {
		q.log.Errorf("Error reading stderr: %v", err)
	}
}

// connectToMonitor connects to QEMU monitor interface via unix socket
func (q *QEMUManager) connectToMonitor() error {
	// Try multiple times to connect to monitor
	for i := range 10 {
		// Create connection for monitoring
		conn, err := net.Dial("unix", q.MonitorPath)
		if err != nil {
			q.log.Debugf("Monitor connection attempt %d to %s failed: %v", i+1, q.MonitorPath, err)
			time.Sleep(1 * time.Second)
			continue
		}

		// Use connection
		q.monitorConn = conn
		q.log.Debugf("Successfully connected to monitor at %s", q.MonitorPath)

		// The first read from an HMP monitor socket includes the banner and
		// initial prompt. Drain it once here so later commands only observe
		// command-specific output. Some environments do not send the banner
		// immediately, so a short timeout here is treated as a valid "nothing
		// to drain yet" outcome.
		if err := q.monitorConn.SetDeadline(time.Now().Add(1 * time.Second)); err != nil {
			_ = conn.Close()
			q.monitorConn = nil
			q.log.Debugf("Failed to set monitor banner drain deadline on attempt %d: %v", i+1, err)
			time.Sleep(1 * time.Second)
			continue
		}
		if _, err := q.readUntilMonitorPrompt(); err != nil {
			_ = q.monitorConn.SetDeadline(time.Time{})
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				q.log.Debug("Monitor banner not sent immediately; continuing without initial drain")
				return nil
			}
			_ = conn.Close()
			q.monitorConn = nil
			q.log.Debugf("Failed to drain monitor banner on attempt %d: %v", i+1, err)
			time.Sleep(1 * time.Second)
			continue
		}
		_ = q.monitorConn.SetDeadline(time.Time{})

		return nil
	}

	return fmt.Errorf("failed to connect to monitor after 10 attempts")
}

// stripMonitorEscapes removes ANSI escape sequences and readline control
// characters from QEMU HMP monitor output. QEMU monitor in readline mode
// echoes each character with backspace/kill sequences (e.g. "l\x1b[K\x08lo...")
// which must be stripped before parsing the response for the (qemu) prompt.
func stripMonitorEscapes(s string) string {
	// Remove ANSI escape sequences: ESC [ ... letter
	ansi := regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	s = ansi.ReplaceAllString(s, "")
	// Remove lone ESC sequences
	s = strings.ReplaceAll(s, "\x1b", "")
	// Remove carriage returns
	s = strings.ReplaceAll(s, "\r", "")
	// Remove backspace and kill-to-end-of-line sequences
	// These appear as \x08 (BS) and \x0b (VT), \x0c (FF), DEL
	ctrl := regexp.MustCompile(`[\x00-\x08\x0b-\x0c\x0e-\x1a\x1c-\x1f\x7f]`)
	s = ctrl.ReplaceAllString(s, "")
	return s
}

func (q *QEMUManager) readUntilMonitorPrompt() (string, error) {
	if q.monitorConn == nil {
		return "", fmt.Errorf("monitor connection is not established")
	}

	var raw strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := q.monitorConn.Read(buf)
		if n > 0 {
			raw.Write(buf[:n])
			// Strip readline escape sequences before checking for the prompt.
			cleaned := stripMonitorEscapes(raw.String())
			// One prompt, at the end, is the normal shape — e.g. the banner read
			// in connectToMonitor, itself exactly one prompt. Two prompts appear
			// when connectToMonitor's banner drain times out: the queued banner
			// prompt survives into the next command's reply. Wait for either
			// shape.
			count := strings.Count(cleaned, "(qemu)")
			if count >= 2 {
				break
			}
			if count == 1 && strings.HasSuffix(strings.TrimRight(cleaned, " \n"), "(qemu)") {
				break
			}
		}
		if err != nil {
			return raw.String(), err
		}
	}

	cleaned := stripMonitorEscapes(raw.String())
	before, after, ok := strings.Cut(cleaned, "(qemu)")
	if !ok {
		return strings.TrimSpace(cleaned), nil
	}
	if content, _, ok := strings.CutLast(after, "(qemu)"); ok {
		// Two prompts: content is between them, command echo + output.
		return stripEchoLine(content), nil
	}
	// One prompt, at the end: content is what precedes it.
	return stripEchoLine(before), nil
}

// stripEchoLine drops the first line of s, the readline echo of the typed
// command, and returns the remaining trimmed output.
func stripEchoLine(s string) string {
	lines := strings.SplitN(strings.TrimLeft(s, " \r\n"), "\n", 2)
	if len(lines) > 1 {
		return strings.TrimSpace(lines[1])
	}
	return ""
}

// connectToSerial connects to QEMU serial console via unix socket
func (q *QEMUManager) connectToSerial() error {
	// Try multiple times to connect to serial console
	for i := range 10 {
		// Create connection for commands
		conn, err := net.Dial("unix", q.SerialPath)
		if err != nil {
			q.log.Debugf("Serial connection attempt %d to %s failed: %v", i+1, q.SerialPath, err)
			time.Sleep(1 * time.Second)
			continue
		}

		// Use connection
		q.serialMutex.Lock()
		q.serialConn = conn
		q.serialMutex.Unlock()
		q.log.Debugf("Successfully connected to serial console at %s", q.SerialPath)

		return nil
	}

	return fmt.Errorf("failed to connect to serial console after 10 attempts")
}

// shellPromptMarker is the autologin bash prompt that does not end with a
// newline. The scanner split function detects it so readiness works without
// writing periodic newlines into the serial console during boot.
const shellPromptMarker = "root@yanet-vm:~#"

// promptAwareSplit is a bufio.SplitFunc that emits normal newline-terminated
// lines and also emits the unterminated shell prompt as soon as it arrives,
// so the reader detects readiness directly from received bytes.
func promptAwareSplit(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	// Check for the shell prompt marker anywhere in the buffer, even without
	// a trailing newline. This is what makes readiness detection reliable
	// during cold boot: the prompt arrives as a bare token at the end of
	// serial output with no terminator.
	if idx := bytes.Index(data, []byte(shellPromptMarker)); idx >= 0 {
		end := idx + len(shellPromptMarker)
		// Return everything up to and including the prompt as one token.
		return end, data[:end], nil
	}
	// Normal newline-terminated line.
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	// Not enough data yet and not at EOF.
	if !atEOF {
		return 0, nil, nil
	}
	// At EOF with remaining non-prompt data: return it as a final token.
	if len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// readSerial is the serial reader goroutine for one VM slot.
//
// Invariant: exactly one readSerial goroutine is active per VM slot at any
// time. Both conn and readySignal are captured at goroutine start so that a
// reconnect (which replaces q.serialConn and q.readySignal) cannot race with
// a running goroutine from the previous connection.
func (q *QEMUManager) readSerial(done chan struct{}) {
	defer func() {
		if r := recover(); r != nil {
			q.log.Errorf("readSerial recovered panic: %v", r)
		}
	}()

	conn := q.serialConn
	if conn == nil {
		q.log.Error("readSerial: serial connection is nil")
		return
	}
	readySig := q.readySignal

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 1024*1024), maxSerialBufferSize+serialTrimMargin)
	scanner.Split(promptAwareSplit)
	readyOnce := false

	defer close(done)

	for scanner.Scan() {
		line := scanner.Text()

		q.serialMutex.Lock()
		q.serialBuffer.WriteString(line + "\n")
		if q.serialBuffer.Len() > maxSerialBufferSize+serialTrimMargin {
			data := q.serialBuffer.Bytes()
			keep := append([]byte(nil), data[len(data)-maxSerialBufferSize/2:]...)
			q.serialBuffer.Reset()
			q.serialBuffer.Write(keep)
		}
		q.serialMutex.Unlock()

		q.getSerialLog().Debugf("VM output: %s", line)

		if strings.Contains(line, "To restore this content, you can run the 'unminimize' command") {
			q.log.Debug("Unminimize message seen, sending Enter to activate prompt")
			if _, err := conn.Write([]byte("\n")); err != nil {
				q.log.Errorf("Failed to send Enter to serial console: %v", err)
			}
		}

		// Detect readiness exactly once; keep reading after signalling.
		if !readyOnce && strings.Contains(line, shellPromptMarker) {
			readyOnce = true
			q.setVMReady(true)
			q.log.Debug("VM is ready!")
			select {
			case <-readySig:
			default:
				close(readySig)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		q.log.Debugf("readSerial: connection closed: %v", err)
	}
}

// stopSerialReader stops the current serial reader goroutine by closing
// the serial connection (which unblocks scanner.Scan) and waits for the
// goroutine to exit. Must be called before starting a new readSerial.
func (q *QEMUManager) stopSerialReader() {
	if q.serialReaderDone == nil {
		return
	}

	// Close the connection to unblock scanner.Scan() in the goroutine.
	q.serialMutex.Lock()
	if q.serialConn != nil {
		q.serialConn.Close()
		q.serialConn = nil
	}
	q.serialMutex.Unlock()

	// Wait for the goroutine to exit.
	<-q.serialReaderDone
	q.log.Debug("Serial reader stopped")
	q.serialReaderDone = nil
}

func (q *QEMUManager) startSerialReader() {
	q.serialMutex.Lock()
	conn := q.serialConn
	q.serialMutex.Unlock()
	if conn == nil {
		return
	}
	q.serialReaderDone = make(chan struct{})
	go q.readSerial(q.serialReaderDone)
}

// WaitForReady blocks until the virtual machine becomes ready for command
// execution or the specified timeout expires. This method provides synchronous
// waiting for VM readiness with proper timeout handling.
//
// The method first checks if the VM is already ready to avoid unnecessary
// waiting. If not ready, it waits for the readiness signal from the background
// monitoring goroutine.
//
// Parameters:
//   - timeout: Maximum time to wait for VM readiness
//
// Returns:
//   - error: An error if the timeout expires before VM becomes ready, or nil if ready
//
// Example:
//
//	if err := manager.WaitForReady(60 * time.Second); err != nil {
//	    log.Fatalf("VM failed to become ready: %v", err)
//	}
func (q *QEMUManager) WaitForReady(timeout time.Duration) error {
	if q.IsVMReady() {
		q.log.Debug("VM is already ready")
		return nil
	}

	select {
	case <-q.readySignal:
		q.log.Debug("Got ready signal")
		return nil
	case <-q.processExit:
		logContent, _ := os.ReadFile(filepath.Join(q.WorkDir, "qemu-output.log"))
		return fmt.Errorf("QEMU process exited before VM became ready (%s). stderr: %s", q.processExitMsg, string(logContent))
	case <-time.After(timeout):
		return fmt.Errorf("VM did not become ready within %v", timeout)
	}
}

// IsVMReady returns the current readiness state of the virtual machine in a
// thread-safe manner. This method can be called from multiple goroutines
// without synchronization concerns.
//
// VM readiness indicates that the virtual machine has completed its boot
// process and is ready to accept and execute commands through the serial console.
//
// Returns:
//   - bool: True if the VM is ready for command execution, false otherwise
//
// Example:
//
//	if manager.IsVMReady() {
//	    // Safe to execute commands
//	    output, err := cli.ExecuteCommand("ls -la")
//	}
func (q *QEMUManager) IsVMReady() bool {
	q.readyMutex.RLock()
	defer q.readyMutex.RUnlock()
	return q.isReady
}

// setVMReady updates the VM readiness state in a thread-safe manner. This method
// is used internally by the readiness monitoring goroutine to update the VM
// state when readiness conditions are detected.
//
// The method uses a write lock to ensure exclusive access during state updates
// and prevent race conditions with concurrent readiness checks.
//
// Parameters:
//   - ready: New readiness state to set (true when VM is ready, false otherwise)
func (q *QEMUManager) setVMReady(ready bool) {
	q.readyMutex.Lock()
	defer q.readyMutex.Unlock()
	q.isReady = ready
}

const (
	// snapshotMonitorTimeout bounds saving or loading a VM snapshot.
	//
	// Their duration follows the host disk rather than the command: a
	// snapshot moves the whole guest memory through the overlay, and a busy
	// shared disk stretched one save past two minutes.
	snapshotMonitorTimeout = 10 * time.Minute
	// defaultMonitorTimeout bounds every other monitor command.
	defaultMonitorTimeout = 120 * time.Second
)

// monitorTimeout returns how long the monitor may take to answer command.
func monitorTimeout(command string) time.Duration {
	verb, _, _ := strings.Cut(command, " ")
	switch verb {
	case "savevm", "loadvm":
		return snapshotMonitorTimeout
	default:
		return defaultMonitorTimeout
	}
}

// SendMonitorCommand sends a command to the QEMU monitor (HMP) and returns
// the response. The monitor socket must already be connected via Start().
// Commands are terminated with a newline; the method waits for the next
// "(qemu) " prompt to determine when the response is complete.
func (q *QEMUManager) SendMonitorCommand(cmd string) (string, error) {
	if q.monitorConn == nil {
		return "", fmt.Errorf("monitor connection is not established")
	}

	// Drain any residual buffered data from previous commands.
	// Without this, readUntilMonitorPrompt may count stale (qemu)
	// prompts as part of the response and return early.
	_ = q.monitorConn.SetDeadline(time.Now().Add(50 * time.Millisecond))
	drainBuf := make([]byte, 4096)
	for {
		_, err := q.monitorConn.Read(drainBuf)
		if err != nil {
			break // timeout or EOF — buffer drained
		}
	}

	if err := q.monitorConn.SetDeadline(time.Now().Add(monitorTimeout(cmd))); err != nil {
		return "", fmt.Errorf("failed to set monitor deadline: %w", err)
	}
	defer func() {
		_ = q.monitorConn.SetDeadline(time.Time{})
	}()

	// Send the command.
	if _, err := fmt.Fprintf(q.monitorConn, "%s\n", cmd); err != nil {
		return "", fmt.Errorf("failed to send monitor command %q: %w", cmd, err)
	}

	resp, err := q.readUntilMonitorPrompt()
	if err != nil {
		return resp, fmt.Errorf("error reading monitor response for %q: %w", cmd, err)
	}

	return resp, nil
}

// SaveSnapshot creates a named QEMU VM snapshot via the monitor. The
// snapshot captures the full VM state (CPU, RAM, devices) and can be
// restored later with RestoreSnapshot. This is the key primitive for
// per-test state isolation.
func (q *QEMUManager) SaveSnapshot(name string) error {
	q.log.Infof("Saving VM snapshot %q...", name)
	start := time.Now()
	resp, err := q.SendMonitorCommand("savevm " + name)
	if err != nil {
		return fmt.Errorf("savevm %q failed: %w", name, err)
	}
	elapsed := time.Since(start)
	// The savevm command prints nothing on success. Any output indicates an error.
	if resp != "" {
		return fmt.Errorf("savevm %q returned unexpected output: %s", name, resp)
	}
	q.log.Infof("Snapshot %q saved in %v", name, elapsed)
	return nil
}

// RestoreSnapshot restores the VM to a previously saved snapshot. After
// restore, the serial console connection is broken (the guest-side state
// reverts) and must be re-established via ReconnectSerial.
//
// The monitor connection itself survives because it is external to the
// guest state.
func (q *QEMUManager) RestoreSnapshot(name string) error {
	q.log.Infof("Restoring VM snapshot %q...", name)
	start := time.Now()
	resp, err := q.SendMonitorCommand("loadvm " + name)
	if err != nil {
		return fmt.Errorf("loadvm %q failed: %w", name, err)
	}
	if resp != "" {
		return fmt.Errorf("loadvm %q returned unexpected output: %s", name, resp)
	}
	// Resume the VM after loadvm. If the VM was paused (e.g. by StopAllCPU),
	// loadvm restores the snapshot state but may not automatically resume the
	// CPU. Sending "cont" ensures the VM runs regardless of prior state.
	if _, err := q.SendMonitorCommand("cont"); err != nil {
		q.log.Debugf("cont after loadvm returned error (VM may already be running): %v", err)
	}
	elapsed := time.Since(start)
	q.log.Infof("Snapshot %q restored in %v", name, elapsed)
	return nil
}

// ReconnectSerial closes the current serial connection and opens a new one.
// The caller is responsible for resetting readySignal and launching a new
// readSerial goroutine after this returns.
func (q *QEMUManager) ReconnectSerial() error {
	// Close old connection — the running readSerial goroutine will detect
	// EOF/error and exit cleanly.
	q.serialMutex.Lock()
	if q.serialConn != nil {
		q.serialConn.Close()
		q.serialConn = nil
	}
	q.serialMutex.Unlock()
	return q.connectToSerial()
}

// RestoreBooted restores the VM to the "booted" snapshot without going through
// the full framework-level RestoreAndReconnect. It handles the monitor loadvm,
// serial reconnect, and ready wait at the QEMUManager level.
//
// Callers are responsible for unmounting 9P before calling and remounting after.
func (q *QEMUManager) RestoreBooted() error {
	q.log.Infof("Restoring booted snapshot...")
	start := time.Now()

	// Restore the booted snapshot via monitor.
	if _, err := q.SendMonitorCommand("loadvm " + BootedSnapshotName); err != nil {
		return fmt.Errorf("loadvm booted: %w", err)
	}
	// Resume the VM (loadvm may leave it paused).
	if _, err := q.SendMonitorCommand("cont"); err != nil {
		q.log.Debugf("cont after loadvm booted: %v (non-fatal)", err)
	}

	// Stop the old serial reader goroutine (also closes serialConn).
	q.stopSerialReader()

	// Reset readiness state and serial buffer for the fresh connection.
	q.setVMReady(false)
	q.readySignal = make(chan bool, 1)
	q.resetSerialBuffer()

	// Open new serial connection.
	if err := q.connectToSerial(); err != nil {
		return fmt.Errorf("reconnect serial after booted restore: %w", err)
	}

	// Poke the console to flush the prompt through the scanner.
	if stdin := q.GetStdin(); stdin != nil {
		_, _ = stdin.Write([]byte("\n\n"))
	}

	// Launch the new reader goroutine.
	q.startSerialReader()

	// Wait for shell readiness.
	if err := q.WaitForReady(VMReadyTimeout()); err != nil {
		return fmt.Errorf("wait for ready after booted restore: %w", err)
	}

	q.log.Infof("Booted snapshot restored in %v", time.Since(start))
	return nil
}

// SaveSnapshotOverlay saves the named snapshot to the VM's current overlay
// and returns the overlay file path. The caller can copy this path to a
// cache location and use it as TemplateOverlay for other VMs.
//
// The 9P shares must be unmounted before calling (savevm blocks when
// VirtFS mounts are active).
func (q *QEMUManager) SaveSnapshotOverlay(name string) (string, error) {
	overlayPath := filepath.Join(q.WorkDir, "overlay.qcow2")
	if err := q.SaveSnapshot(name); err != nil {
		return "", err
	}
	return overlayPath, nil
}

// SaveBootedOverlay saves the "booted" snapshot to the VM's current
// overlay and returns the overlay file path. The caller can copy this
// path to a cache location and use it as TemplateOverlay for other VMs.
func (q *QEMUManager) SaveBootedOverlay() (string, error) {
	return q.SaveSnapshotOverlay(BootedSnapshotName)
}

// BootedImagePath returns the versioned path to the booted snapshot image
// of a VM of the default size.
func BootedImagePath(baseImagePath string) string {
	return BootedImagePathFor(baseImagePath, DefaultVMSize())
}

// BootedImagePathFor returns the versioned path to the booted snapshot
// image of a VM of size.
//
// Other vCPUs or RAM name a template of their own: a saved snapshot loads
// only into a machine of the shape it was taken on.
func BootedImagePathFor(baseImagePath string, size VMSize) string {
	return SnapshotImagePath(baseImagePath, BootedSnapshotName+"-"+bootedTemplateVersion+size.machineSuffix())
}

// BaselineImagePath returns the versioned path to the cached baseline snapshot.
func BaselineImagePath(baseImagePath string) string {
	return SnapshotImagePath(baseImagePath, "baseline-"+baselineTemplateVersion)
}

// SnapshotImagePath returns the path to the cached image containing the
// named snapshot next to the base image.
func SnapshotImagePath(baseImagePath string, snapshotName string) string {
	dir := filepath.Dir(baseImagePath)
	base := filepath.Base(baseImagePath)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	return filepath.Join(dir, name+"-"+snapshotName+".qcow2")
}

// HasBootedSnapshot checks if the given overlay file contains a
// snapshot named "booted". Returns true if the snapshot exists.
func HasBootedSnapshot(overlayPath string) bool {
	return OverlayHasSnapshot(overlayPath, BootedSnapshotName)
}

// copyFile copies src to dst using a buffered file copy.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open src: %w", err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create dst: %w", err)
	}
	defer out.Close()
	if _, err := out.ReadFrom(in); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	return out.Sync()
}

// KVMAvailable reports whether the current process can use the Linux KVM device.
func KVMAvailable() bool {
	return isKVMDeviceAccessible("/dev/kvm")
}

func isKVMDeviceAccessible(path string) bool {
	device, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer device.Close()
	return true
}

// existingVMPattern builds the pgrep -f pattern that detects a real QEMU
// process running the given VM name. The opening [q] class prevents pgrep
// from matching its own command line on macOS and Linux alike, and the
// trailing ([[:space:]]|$) anchor stops "yanet-test-vm-foo" from matching
// "yanet-test-vm-foobar".
func existingVMPattern(vmName string) string {
	return "[q]emu-system-x86_64.*[[:space:]]-name[[:space:]]+" +
		regexp.QuoteMeta(vmName) + "([[:space:]]|$)"
}

// regexpMatch is a tiny indirection used by the unit tests so they can
// compare a POSIX ERE pattern against a representative command line. The
// patterns we ship only rely on literal tokens, [[:space:]] classes, and
// basic quantifiers that Go's regexp engine handles equivalently.
func regexpMatch(pattern, s string) (bool, error) {
	return regexp.MatchString(pattern, s)
}

// pgrepRunner abstracts exec.Command so unit tests can substitute a fake.
// It mirrors pgrep's contract: ("", nil) when nothing matches, a populated
// stdout on matches, and a non-nil error when pgrep itself cannot run.
type pgrepRunner func(pattern string) (string, error)

// realPgrepRunner is the production runner: shell out to pgrep -f. Exit
// status 1 is pgrep's "no process matched" and is not an error; anything
// else (missing binary, exit 2, signal) must surface to the caller instead
// of silently passing the duplicate-VM check.
func realPgrepRunner(pattern string) (string, error) {
	out, err := exec.Command("pgrep", "-f", pattern).Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("pgrep -f %q: %w", pattern, err)
	}
	return string(out), nil
}

// checkForExistingVM checks if there's already a running QEMU process with the given VM name.
// This prevents conflicts when running tests in parallel or when a previous test didn't clean up properly.
func (q *QEMUManager) checkForExistingVM(vmName string) error {
	return checkForExistingVMRun(q, vmName, realPgrepRunner)
}

// checkForExistingVMRun is the testable core. When pgrep finds no matches it
// returns an empty string and we treat that as success. Any non-empty result
// is an existing QEMU with our name and we return a duplicate-name error. A
// runner error means the check itself failed and is propagated so a host
// without pgrep fails loudly instead of racing a second VM into existence.
func checkForExistingVMRun(
	q *QEMUManager,
	vmName string,
	run pgrepRunner,
) error {
	output, err := run(existingVMPattern(vmName))
	if err != nil {
		return fmt.Errorf(
			"cannot check for existing VM '%s': %w", vmName, err,
		)
	}
	if len(output) == 0 {
		return nil
	}
	processes := strings.TrimSpace(output)
	q.log.Errorf("Found existing QEMU process(es) with VM name '%s':", vmName)
	q.log.Errorf("%s", processes)
	return fmt.Errorf(
		"cannot start VM '%s': a QEMU process with this name is already running. Please stop the existing VM or use a different name. Process details:\n%s",
		vmName, processes,
	)
}
