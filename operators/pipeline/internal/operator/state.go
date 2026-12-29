package operator

// DeviceKind annotates a device entry with the device adapter that owns it.
type DeviceKind string

const (
	DeviceKindPlain DeviceKind = "plain"
	DeviceKindVlan  DeviceKind = "vlan"
)

// maxVlanID leaves the reserved VID 4095 outside the accepted VLAN range,
// matching the contract of the vlan device service.
const maxVlanID = 4094

// StateConfig is the pipeline operator's whole desired state: the pipeline
// catalogue plus the ordered device list that links pipelines into use.
type StateConfig struct {
	Pipelines []PipelineConfig `yaml:"pipelines"`
	Devices   []DeviceConfig   `yaml:"devices"`
}

type PipelineConfig struct {
	Name      string   `yaml:"name"`
	Functions []string `yaml:"functions"`
}

// DeviceConfig is one device of any kind. Kind selects the device adapter
// the entry is pushed to; VLAN carries the vlan id of the vlan subtype and
// is ignored by the other kinds.
type DeviceConfig struct {
	Kind   DeviceKind          `yaml:"kind"`
	Name   string              `yaml:"name"`
	VLAN   uint32              `yaml:"vlan"`
	Input  []PipelineRefConfig `yaml:"input"`
	Output []PipelineRefConfig `yaml:"output"`
}

type PipelineRefConfig struct {
	BeforeSelection bool   `yaml:"before_selection,omitempty"`
	Name            string `yaml:"name"`
	Weight          uint64 `yaml:"weight"`
}
