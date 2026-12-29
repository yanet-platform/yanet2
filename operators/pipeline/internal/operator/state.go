package operator

// DeviceKind annotates a device entry with the device adapter that owns it.
type DeviceKind string

const (
	DeviceKindPlain DeviceKind = "plain"
)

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

type DeviceConfig struct {
	Kind   DeviceKind          `yaml:"kind"`
	Name   string              `yaml:"name"`
	Input  []PipelineRefConfig `yaml:"input"`
	Output []PipelineRefConfig `yaml:"output"`
}

type PipelineRefConfig struct {
	Name   string `yaml:"name"`
	Weight uint64 `yaml:"weight"`
}
