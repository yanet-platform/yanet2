package l3b

import (
	"errors"
	"reflect"
	"time"

	"github.com/c2h5oh/datasize"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

type Config struct {
	agent.AttachConfig `yaml:",inline"`

	Endpoint xcfg.NonEmptyString `yaml:"endpoint"`
	Health   []HealthAssignment  `yaml:"health"`
	SetMSS   []MSSStep           `yaml:"set_mss"`
	Policy   PolicyConfig        `yaml:"policy"`
}

// PolicyConfig supplies creation defaults without resizing existing services.
type PolicyConfig struct {
	AdmissionWaitMs        *uint32           `yaml:"admission_wait_ms"`
	WLCRecomputeIntervalMs *uint32           `yaml:"wlc_recompute_interval_ms"`
	SessionDefaultSlots    *uint32           `yaml:"session_default_slots"`
	MaxSessionSlots        *uint32           `yaml:"max_session_slots"`
	ListDefaultRecords     *uint32           `yaml:"list_default_records"`
	ListMaxRecords         *uint32           `yaml:"list_max_records"`
	ListMaxScanSteps       *uint32           `yaml:"list_max_scan_steps"`
	StatusMaxCounterCells  *uint32           `yaml:"status_max_counter_cells"`
	ReadMaxResponseBytes   *uint32           `yaml:"read_max_response_bytes"`
	ConfigMaxExportBytes   *uint32           `yaml:"config_max_export_bytes"`
	ModuleMaxBindings      *uint32           `yaml:"module_max_bindings"`
	CreatePermitLifetimeMs *uint32           `yaml:"create_permit_lifetime_ms"`
	SessionTimeouts        *TCPTimeoutConfig `yaml:"session_timeouts"`
}

// TCPTimeoutConfig distinguishes an inherited duration from immediate expiry.
type TCPTimeoutConfig struct {
	TCP         *uint32 `yaml:"tcp"`
	Syn         *uint32 `yaml:"tcp_syn"`
	Established *uint32 `yaml:"tcp_established"`
	TimeWait    *uint32 `yaml:"tcp_time_wait"`
}

// UnmarshalYAML rejects unknown policy keys even when the parent loader
// permits extensions. Durations must not be coerced from floating point.
func (m *PolicyConfig) UnmarshalYAML(node *yaml.Node) error {
	type fields PolicyConfig
	return decodeFields(node, (*fields)(m))
}

func (m *TCPTimeoutConfig) UnmarshalYAML(node *yaml.Node) error {
	type fields TCPTimeoutConfig
	return decodeFields(node, (*fields)(m))
}

// Validate checks resource limits before attaching to shared memory.
func (m PolicyConfig) Validate() error {
	_, err := m.Resolve()
	return err
}

type operationPolicy struct {
	AdmissionWait, WLCInterval              time.Duration
	SessionDefault, SessionCeiling          uint32
	DefaultRecords, MaxRecords, ScanSteps   int
	CounterCells                            int
	ResponseBytes, ExportBytes, MaxBindings int
	PermitLifetimeMs                        uint32
	Syn, Established, TimeWait              uint32
}

func durationMillis(values ...*uint32) uint32 {
	for _, value := range values {
		if value != nil {
			return *value
		}
	}
	return 60_000
}

func (m PolicyConfig) Resolve() (operationPolicy, error) {
	value := func(setting *uint32, fallback int) int {
		if setting != nil {
			return int(*setting)
		}
		return fallback
	}
	timeouts := m.SessionTimeouts
	if timeouts == nil {
		timeouts = &TCPTimeoutConfig{}
	}
	policy := operationPolicy{
		AdmissionWait:  time.Duration(value(m.AdmissionWaitMs, 100)) * time.Millisecond,
		WLCInterval:    time.Duration(value(m.WLCRecomputeIntervalMs, 20)) * time.Millisecond,
		SessionDefault: uint32(value(m.SessionDefaultSlots, int(layout.L3sIndexSize))),
		SessionCeiling: uint32(value(m.MaxSessionSlots, 0)),
		CounterCells:   value(m.StatusMaxCounterCells, 65536),
		DefaultRecords: value(m.ListDefaultRecords, 100), MaxRecords: value(m.ListMaxRecords, 1000),
		ScanSteps: value(m.ListMaxScanSteps, 4096), ResponseBytes: value(m.ReadMaxResponseBytes, 256<<10),
		ExportBytes: value(m.ConfigMaxExportBytes, 4<<20), MaxBindings: value(m.ModuleMaxBindings, 16384),
		PermitLifetimeMs: uint32(value(m.CreatePermitLifetimeMs, 300000)),
		Syn:              durationMillis(timeouts.Syn, timeouts.TCP), Established: durationMillis(timeouts.Established, timeouts.TCP),
		TimeWait: durationMillis(timeouts.TimeWait, timeouts.TCP),
	}
	if policy.DefaultRecords == 0 || policy.DefaultRecords > policy.MaxRecords || policy.ScanSteps == 0 || policy.CounterCells == 0 ||
		policy.ExportBytes == 0 || policy.MaxBindings == 0 || policy.PermitLifetimeMs == 0 {
		return operationPolicy{}, errors.New("invalid L3B policy: positive limits and list_default_records <= list_max_records required")
	}
	// Allow for two maximum names, runtime groups, a cursor and a real row.
	if policy.ResponseBytes < 4096 {
		return operationPolicy{}, errors.New("read_max_response_bytes must fit a full status record (4096 bytes)")
	}
	if policy.WLCInterval < 10*time.Millisecond || policy.WLCInterval > 20*time.Millisecond {
		return operationPolicy{}, errors.New("wlc_recompute_interval_ms must be 10..20")
	}
	if policy.AdmissionWait == 0 {
		return operationPolicy{}, errors.New("admission_wait_ms must be positive")
	}
	if policy.SessionDefault == 0 || policy.SessionDefault > statemap.MaxIndexSize {
		return operationPolicy{}, errors.New("invalid L3B session_default_slots")
	}
	if m.MaxSessionSlots != nil {
		ceiling := policy.SessionCeiling
		if ceiling < max(16, policy.SessionDefault) || ceiling > statemap.MaxIndexSize || ceiling&(ceiling-1) != 0 {
			return operationPolicy{}, errors.New("invalid L3B deployment ceiling")
		}
	}
	return policy, nil
}

func (m operationPolicy) Records(requested uint32) (int, error) {
	if int(requested) > m.MaxRecords {
		return 0, status.Errorf(codes.InvalidArgument, "limit must be at most %d", m.MaxRecords)
	}
	if requested == 0 {
		return m.DefaultRecords, nil
	}
	return int(requested), nil
}

// HealthAssignment defines the checks for one virtual service.
type HealthAssignment struct {
	ID          string        `yaml:"id"`
	VS          string        `yaml:"vs"`
	Revision    string        `yaml:"revision"`
	ClockDomain string        `yaml:"clock_domain"`
	LeaseMs     uint32        `yaml:"lease_ms"`
	Checks      []HealthCheck `yaml:"checks"`
}

// HealthCheck defines the evidence expected from an external checker for each real in the VS.
type HealthCheck struct {
	QuorumSource     bool    `yaml:"quorum_source"`
	ID               string  `yaml:"id"`
	Retries          *uint8  `yaml:"retries"`
	MaxAgeMs         uint32  `yaml:"max_age_ms"`
	AttemptTimeoutMs *uint32 `yaml:"attempt_timeout_ms"`
}

// UnmarshalYAML prevents fractional leases from being rounded down.
func (m *HealthAssignment) UnmarshalYAML(node *yaml.Node) error {
	type fields HealthAssignment
	return decodeFields(node, (*fields)(m))
}

// UnmarshalYAML keeps the configured retry threshold and timeouts exact.
func (m *HealthCheck) UnmarshalYAML(node *yaml.Node) error {
	type fields HealthCheck
	return decodeFields(node, (*fields)(m))
}

func decodeFields[T any](node *yaml.Node, target *T) error {
	// Decode in the original document so aliases and merged fields keep their anchors.
	var values map[string]yaml.Node
	if err := node.Decode(&values); err != nil {
		return err
	}
	for field := range reflect.TypeFor[T]().Fields() {
		key := field.Tag.Get("yaml")
		value, ok := values[key]
		if !ok {
			continue
		}
		delete(values, key)
		typ := field.Type
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		switch typ.Kind() {
		case reflect.Uint8, reflect.Uint16, reflect.Uint32:
			if tag := value.ShortTag(); tag != "!!int" && tag != "!!null" {
				return errors.New("expected integer field: " + key)
			}
		}
	}
	for key := range values {
		return errors.New("unknown L3B field: " + key)
	}
	return node.Decode(target)
}

func DefaultConfig() *Config {
	return &Config{
		// A service's session table is the dominant allocation; the
		// default arena must hold at least one complete service.
		AttachConfig: agent.DefaultAttachConfig(64 * datasize.MB),
		Endpoint:     xcfg.MustNonEmptyString("[::1]:0"),
	}
}

// Default resets Config to DefaultConfig.
func (m *Config) Default() {
	*m = *DefaultConfig()
}
