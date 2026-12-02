package guest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// commandRunner is the execution capability needed by systemd supervision.
type commandRunner interface {
	Run(context.Context, string, ...string) (Result, error)
}

// ServiceManager owns Linux service operations independently of the transport.
type ServiceManager struct {
	runner commandRunner
}

func NewServiceManager(runner commandRunner) *ServiceManager {
	return &ServiceManager{runner: runner}
}

// WaitBoot waits until systemd has finished its initial job transaction.
//
// A responding guest agent can precede network filesystem mounts. Degraded
// boot is allowed; individual services and mounts have their own checks.
func (m *ServiceManager) WaitBoot(ctx context.Context) error {
	result, err := m.runner.Run(ctx, "/usr/bin/systemctl", "is-system-running", "--wait")
	state := strings.TrimSpace(string(result.Stdout))
	if err == nil && state == "running" {
		return nil
	}
	if failure, ok := errors.AsType[*ExitError](err); ok && failure.Result.ExitCode == 1 && failure.Result.Signal == 0 && state == "degraded" {
		return nil
	}
	return fmt.Errorf("wait for guest boot (%s): %w", state, errors.Join(err, errors.New("systemd has not completed boot")))
}

var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Service identifies a unit and the log belonging to one launch.
type Service struct {
	Unit    string
	LogPath string
}

// ServiceState preserves execution failure separately from the active state.
type ServiceState struct {
	LoadState    string
	ActiveState  string
	SubState     string
	Result       string
	ExitCode     string
	ExitStatus   string
	InvocationID string
}

// Running requires a live main process, not merely a successful earlier exit.
func (m ServiceState) Running() bool { return m.ActiveState == "active" && m.SubState == "running" }

// Validate rejects unit patterns and relative log destinations.
func (m Service) Validate() error {
	if !serviceName.MatchString(m.Unit) || !strings.HasPrefix(m.LogPath, "/") || strings.ContainsRune(m.LogPath, 0) {
		return fmt.Errorf("invalid guest service: %q", m.Unit)
	}
	return nil
}

// Start returns launch failures even when systemd never creates the unit.
func (m *ServiceManager) Start(ctx context.Context, service Service, argv ...string) error {
	if service.Validate() != nil || len(argv) == 0 {
		return fmt.Errorf("invalid guest service: %q", service.Unit)
	}
	arguments := []string{"--quiet", "--expand-environment=no", "--unit=" + service.Unit,
		"--property=Type=exec", "--property=Restart=no", "--property=RemainAfterExit=yes",
		"--property=KillMode=control-group", "--property=TimeoutStopSec=3s", "--property=LimitMEMLOCK=infinity",
		"--property=StandardOutput=append:" + strings.ReplaceAll(service.LogPath, "%", "%%"), "--property=StandardError=inherit", "--"}
	arguments = append(arguments, argv...)
	result, err := m.runner.Run(ctx, "/usr/bin/systemd-run", arguments...)
	if err != nil {
		return fmt.Errorf("start %s: %w: %s", service.Unit, err, result.Stderr)
	}
	return nil
}

// Status reads current guest state rather than cached PIDs or invocations.
func (m *ServiceManager) Status(ctx context.Context, unit string) (ServiceState, error) {
	var state ServiceState
	if !serviceName.MatchString(unit) {
		return state, fmt.Errorf("invalid guest service unit: %q", unit)
	}
	result, err := m.runner.Run(ctx, "/usr/bin/systemctl", "show", unit,
		"--property=LoadState,ActiveState,SubState,Result,ExecMainCode,ExecMainStatus,InvocationID",
	)
	if err != nil {
		return state, fmt.Errorf("inspect %s: %w: %s", unit, err, result.Stderr)
	}
	properties := map[string]string{}
	for line := range strings.SplitSeq(string(result.Stdout), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			properties[key] = value
		}
	}
	state = ServiceState{
		LoadState:    properties["LoadState"],
		ActiveState:  properties["ActiveState"],
		SubState:     properties["SubState"],
		Result:       properties["Result"],
		ExitCode:     properties["ExecMainCode"],
		ExitStatus:   properties["ExecMainStatus"],
		InvocationID: properties["InvocationID"],
	}
	if state.LoadState == "" {
		return state, fmt.Errorf("inspect %s: missing LoadState", unit)
	}
	return state, nil
}

// Stop waits for systemd to terminate the entire service cgroup.
func (m *ServiceManager) Stop(ctx context.Context, unit string) error {
	if !serviceName.MatchString(unit) {
		return fmt.Errorf("invalid guest service unit: %q", unit)
	}
	state, err := m.Status(ctx, unit)
	if err != nil {
		return err
	}
	if state.LoadState == "not-found" {
		return nil
	}
	result, err := m.runner.Run(ctx, "/usr/bin/systemctl", "stop", unit)
	if err != nil {
		return fmt.Errorf("stop %s: %w: %s", unit, err, result.Stderr)
	}
	state, err = m.Status(ctx, unit)
	if err != nil {
		return err
	}
	if state.ActiveState == "failed" {
		result, err = m.runner.Run(ctx, "/usr/bin/systemctl", "reset-failed", unit)
		if err != nil {
			return fmt.Errorf("reset %s: %w: %s", unit, err, result.Stderr)
		}
	}
	return nil
}
