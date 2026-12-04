//go:build linux && (amd64 || arm64)

package cpobject

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// Installed returns the object of a type that the module config of a type
// and name links in the generation the agent's dataplane publishes now, and
// whether the agent owns it.
//
// It lets a restarted control plane, which holds no handle of its own yet,
// keep running on the state its predecessor published. The first link of
// the type counts, and no config, or one linking no object of the type,
// finds nothing. Invalid module types or names also find nothing.
// An object another agent owns is reclaimed once no generation holds it.
// The generation is pinned only during lookup. The returned pointer is
// borrowed: the caller keeps the object published and serializes replacement
// or removal for the entire borrow, including changes by other publishers.
func Installed(
	owner *agent.Agent, moduleType, moduleName, objectType string,
) (_ *layout.CpObject, owned bool, ok bool, err error) {
	if cpconfig.CheckModuleNames(moduleType, moduleName) != nil {
		return nil, false, false, nil
	}
	generation, err := owner.Instance.Pin()
	if err != nil {
		return nil, false, false, err
	}
	defer generation.Release()

	module := generation.LookupModule(moduleType, moduleName)
	if module == nil || module.Objects.IsNil() {
		return nil, false, false, nil
	}
	var object *layout.CpObject
	links := unsafe.Slice(module.Objects.Get(), module.ObjectCount)
	for idx := range links {
		if shm.Equal(links[idx].Type[:], objectType) {
			object = generation.LookupObject(objectType, shm.String(links[idx].Name[:]))
			break
		}
	}
	if object == nil {
		return nil, false, false, nil
	}
	return object, object.Entity.Agent.Get() == owner.Agent, true, nil
}
