package framework

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
	"gopkg.in/yaml.v3"
)

const serviceLogTailLimit = 8192

func guestUnit(name string) string { return "yanet-test-" + name + ".service" }

// StartGuestService launches long-lived work under the guest's process manager.
//
// A stable log symlink preserves paths used by lab tools and log exporters;
// the underlying file belongs exclusively to this launch.
func (m *TestFramework) StartGuestService(name string, argv ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	service, err := m.startGuestService(ctx, name, m.resolveCLICommands(argv)...)
	if err != nil {
		return m.startupFailure("start "+name, err, []guest.Service{service})
	}
	return nil
}

func (m *TestFramework) startGuestService(ctx context.Context, name string, argv ...string) (guest.Service, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return guest.Service{}, err
	}
	service := guest.Service{Unit: guestUnit(name), LogPath: filepath.Join(m.Paths.LogDir, name+"-"+hex.EncodeToString(token[:])+".log")}
	if err := service.Validate(); err != nil {
		return service, err
	}
	client := m.qemu.Guest()
	if err := m.qemu.Services().Stop(ctx, service.Unit); err != nil {
		return service, err
	}
	if _, err := client.Run(ctx, "/usr/bin/mkdir", "-p", m.Paths.LogDir); err != nil {
		return service, err
	}
	if _, err := client.Run(ctx, "/usr/bin/touch", service.LogPath); err != nil {
		return service, err
	}
	if _, err := client.Run(ctx, "/usr/bin/ln", "-sfn", service.LogPath, filepath.Join(m.Paths.LogDir, name+".log")); err != nil {
		return service, err
	}
	return service, m.qemu.Services().Start(ctx, service, argv...)
}

// StopGuestService waits for termination of the service and its children.
func (m *TestFramework) StopGuestService(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return m.qemu.Services().Stop(ctx, guestUnit(name))
}

func (m *TestFramework) waitGuestService(ctx context.Context, service guest.Service, probe func(context.Context) (bool, error)) error {
	for {
		state, err := m.qemu.Services().Status(ctx, service.Unit)
		if err != nil {
			return err
		}
		if !state.Running() {
			return fmt.Errorf("%s is %s/%s: result=%s code=%s status=%s", service.Unit, state.ActiveState, state.SubState, state.Result, state.ExitCode, state.ExitStatus)
		}
		ready, err := probe(ctx)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type serviceDiagnostic struct {
	Service    guest.Service
	State      guest.ServiceState
	StateError string `json:",omitempty"`
	Log        string
	Truncated  bool
	LogError   string `json:",omitempty"`
}

type startupDiagnostic struct {
	Stage    string
	Failure  string
	Services []serviceDiagnostic
}

func (m *TestFramework) startupFailure(stage string, cause error, services []guest.Service) error {
	// Evidence collection has its own bounded budget after the startup deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := startupDiagnostic{Stage: stage, Failure: cause.Error()}
	for _, service := range services {
		if service.Unit == "" {
			continue
		}
		diagnostic := serviceDiagnostic{Service: service}
		state, err := m.qemu.Services().Status(ctx, service.Unit)
		diagnostic.State = state
		if err != nil {
			diagnostic.StateError = err.Error()
		}
		tail, err := m.qemu.Guest().ReadTail(ctx, service.LogPath, serviceLogTailLimit)
		diagnostic.Log = string(tail.Data)
		diagnostic.Truncated = tail.Truncated
		if err != nil {
			diagnostic.LogError = err.Error()
		}
		report.Services = append(report.Services, diagnostic)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("%s: %w; encode evidence: %v", stage, cause, err)
	}
	// The artifact lives outside the VM work directory, which Stop removes.
	file, err := os.CreateTemp("", "yanet-startup-*.json")
	if err != nil {
		return fmt.Errorf("%s: %w; persist evidence: %v\n%s", stage, cause, err, data)
	}
	_, writeError := file.Write(data)
	closeError := file.Close()
	if writeError != nil || closeError != nil {
		return fmt.Errorf("%s: %w; persist evidence: %v / %v\n%s", stage, cause, writeError, closeError, data)
	}
	return fmt.Errorf("%s: %w; evidence: %s\n%s", stage, cause, file.Name(), data)
}

// GuestServiceFailure retains current service evidence after a caller's
// application-specific readiness check fails.
func (m *TestFramework) GuestServiceFailure(stage string, cause error, names ...string) error {
	services := make([]guest.Service, 0, len(names))
	for _, name := range names {
		services = append(services, guest.Service{Unit: guestUnit(name), LogPath: filepath.Join(m.Paths.LogDir, name+".log")})
	}
	return m.startupFailure(stage, cause, services)
}

// controlplaneEndpoint follows listener precedence without loading module
// configuration or its native dependencies into the test harness.
func controlplaneEndpoint(contents string) (string, error) {
	type listener struct {
		Endpoint string `yaml:"endpoint"`
		TLS      *struct {
			Endpoint string `yaml:"endpoint"`
		} `yaml:"tls"`
	}
	var config struct {
		Gateway struct {
			Server struct {
				listener `yaml:",inline"`
				GRPC     *listener `yaml:"grpc"`
			} `yaml:"server"`
		} `yaml:"gateway"`
	}
	if err := yaml.Unmarshal([]byte(contents), &config); err != nil {
		return "", fmt.Errorf("controlplane config: %w", err)
	}
	server := config.Gateway.Server
	endpoint, scheme := server.Endpoint, "grpc://"
	if server.GRPC != nil {
		endpoint = server.GRPC.Endpoint
		if endpoint == "" && server.GRPC.TLS != nil {
			endpoint, scheme = server.GRPC.TLS.Endpoint, "grpcs://"
		}
		if endpoint == "" {
			return "", fmt.Errorf("controlplane config has no gRPC listener")
		}
	} else {
		if endpoint == "" {
			endpoint = "[::1]:8080"
		}
		if server.TLS != nil {
			scheme = "grpcs://"
		}
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", fmt.Errorf("controlplane endpoint: %w", err)
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if strings.Trim(host, "[]") == "::" {
		host = "::1"
	}
	return scheme + net.JoinHostPort(host, port), nil
}
