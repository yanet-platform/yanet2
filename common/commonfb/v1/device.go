package commonfb

import (
	"fmt"
	"math"
)

// Validate checks each direction independently. An absent device clears
// both directions. Zero weights exclude bindings from the hash map.
func (m *Device) Validate() error {
	if m == nil {
		return nil
	}
	if err := validatePipelines("input", m.InputLength(), m.Input); err != nil {
		return err
	}
	return validatePipelines("output", m.OutputLength(), m.Output)
}

func validatePipelines(field string, count int, at func(*DevicePipeline, int) bool) error {
	var sum uint64
	var pipeline DevicePipeline
	for idx := range count {
		at(&pipeline, idx)
		if name := pipeline.Name(); len(name) != 0 {
			if err := ValidateTargetName("name", name, MaxPipelineNameLen); err != nil {
				return fmt.Errorf("%s[%d].%w", field, idx, err)
			}
		}
		weight := pipeline.Weight()
		if pipeline.BeforeSelection() && (idx != 0 || weight != 0) {
			return fmt.Errorf("%s[%d] must be first with zero weight to run before selection", field, idx)
		}
		if weight > math.MaxUint16 {
			return fmt.Errorf("%s[%d].weight %d must be in range 0..%d", field, idx, weight, math.MaxUint16)
		}
		sum += weight
		if sum > math.MaxUint16 {
			return fmt.Errorf("%s weight sum %d must be in range 0..%d", field, sum, math.MaxUint16)
		}
	}
	return nil
}
