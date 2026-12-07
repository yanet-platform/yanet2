package framework

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/yanet-platform/xnetip"
)

// hostBuildDir is the host directory mounted at /mnt/build in the guest.
func hostBuildDir(projectRoot string) string {
	return filepath.Join(projectRoot, "build")
}

// findProjectRoot locates the YANET project root directory by traversing up the
// directory tree from the current working directory and searching for project
// markers. This function is essential for establishing proper filesystem paths
// for build artifacts and project resources.
//
// The detection algorithm searches for both:
//   - meson.build file (indicating a Meson build system project)
//   - build/ directory (containing compiled artifacts and build outputs)
//
// The method starts from the current working directory and walks up the directory
// hierarchy until it finds a directory containing both required markers, or
// reaches the filesystem root.
//
// This approach ensures that tests can be executed from any subdirectory within
// the project while still correctly locating build artifacts and project resources.
//
// Returns:
//   - string: Absolute path to the project root directory
//   - error: An error if the current directory cannot be determined or project root is not found
//
// Example:
//
//	projectRoot, err := findProjectRoot()
//	if err != nil {
//	    log.Fatalf("Cannot locate project root: %v", err)
//	}
//	buildDir := hostBuildDir(projectRoot)
func findProjectRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	// Walk up the directory tree looking for meson.build and build directory
	for {
		mesonFile := filepath.Join(dir, "meson.build")
		buildDir := hostBuildDir(dir)

		// Check if both meson.build and build directory exist
		if _, err := os.Stat(mesonFile); err == nil {
			if _, err := os.Stat(buildDir); err == nil {
				return dir, nil
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached root directory
			break
		}
		dir = parent
	}

	return "", fmt.Errorf("project root not found (no meson.build with build directory)")
}

// IsDebugEnabled checks if debug mode is enabled for tests.
// Returns true if the YANET_TEST_DEBUG environment variable is set.
//
// Example:
//
//	if IsDebugEnabled() {
//	    log.Info("Debug mode enabled")
//	    // Enable verbose logging
//	}
func IsDebugEnabled() bool {
	_, ok := os.LookupEnv("YANET_TEST_DEBUG")
	return ShouldKeepVMAlive() || ok
}

// ShouldKeepVMAlive checks if the VM should be kept running after tests.
// Returns true if the YANET_KEEP_VM_ALIVE environment variable is set.
// When enabled, the QEMU process will not be killed, allowing manual
// connection to the serial console for debugging.
//
// Example:
//
//	if ShouldKeepVMAlive() {
//	    log.Info("VM will remain running for manual debugging")
//	    // Skip QEMU process termination
//	}
func ShouldKeepVMAlive() bool {
	_, ok := os.LookupEnv("YANET_KEEP_VM_ALIVE")
	return ok
}

// PrefixRange converts a CIDR prefix into its masked start and end address
// strings, matching the FIB YAML's range-native "start"/"end" keys.
//
// It masks host bits before taking the start address, so an unmasked prefix
// such as "10.0.0.5/24" yields "10.0.0.0" rather than "10.0.0.5" as the
// range start. The end address is derived from the same masked network.
func PrefixRange(prefix string) (start, end string, err error) {
	contiguous, err := xnetip.ParseContiguous(prefix)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse prefix %q: %w", prefix, err)
	}
	network := contiguous.Network()
	return network.Addr().String(), network.LastAddr().String(), nil
}

// MustPrefixRange is PrefixRange, panicking on a malformed prefix.
//
// For call sites converting a compile-time-known CIDR literal, matching this
// package's existing MustParseMAC panic-on-literal convention.
func MustPrefixRange(prefix string) (start, end string) {
	start, end, err := PrefixRange(prefix)
	if err != nil {
		panic(err)
	}
	return start, end
}

// VMReadyTimeout returns how long to wait for a VM to reach the shell prompt.
//
// It defaults to 120 seconds and is overridable via YANET_VM_READY_TIMEOUT, a
// Go duration string such as "5m" or "300s". An unset, empty, unparseable, or
// non-positive value falls back to the default, which slow TCG (no-KVM) runners
// routinely need to raise.
func VMReadyTimeout() time.Duration {
	const defaultTimeout = 120 * time.Second
	raw, ok := os.LookupEnv("YANET_VM_READY_TIMEOUT")
	if !ok {
		return defaultTimeout
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return defaultTimeout
	}
	return timeout
}
