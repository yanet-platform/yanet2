//go:build linux && (amd64 || arm64)

package cpobject

import (
	"errors"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// NativeAgent takes module configs and objects out of the configuration of
// a dataplane instance, publishing natively, for the retirements of
// Objects.
type NativeAgent struct {
	instance *zone.Instance
	options  []cpconfig.UpdateOption
}

// NewNativeAgent returns the agent that publishes the deletions through the
// instance.
//
// The update options reach every deletion. A dataplane whose workers take
// their contexts themselves needs none.
func NewNativeAgent(instance *zone.Instance, options ...cpconfig.UpdateOption) *NativeAgent {
	return &NativeAgent{
		instance: instance,
		options:  options,
	}
}

// DeleteObject publishes a generation without the object.
func (m *NativeAgent) DeleteObject(objectType, objectName string) error {
	return withNotFound(cpconfig.DeleteObject(m.instance, objectType, objectName, m.options...))
}

// DeleteModuleConfig publishes a generation without the module config.
func (m *NativeAgent) DeleteModuleConfig(moduleType, configName string) error {
	return withNotFound(cpconfig.DeleteModule(m.instance, moduleType, configName, m.options...))
}

// withNotFound tags a deletion of what the published generation does not
// hold with the not-found kind, which a retirement counts as done.
func withNotFound(err error) error {
	if errors.Is(err, cpconfig.ErrNotFound) {
		return notFoundError{err}
	}
	return err
}

// notFoundError preserves the native diagnostic while adding the tracker kind.
type notFoundError struct{ error }

func (m notFoundError) Is(target error) bool { return target == cerrors.NotFound }
func (m notFoundError) Unwrap() error        { return m.error }
