//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// fixtureWeights is the count of the weights of a fixture configuration,
// which hold 1, 2 and 3.
const fixtureWeights = 3

// Fixture is what a fixture configuration is built from.
type Fixture struct {
	// Mode is what the module does with a batch.
	Mode uint64
	// Arg is the argument some modes read.
	Arg uint64
	// Counter and Device name the counter and the device the configuration
	// registers.
	Counter string
	Device  string
	// Routes are the ranges of its prefix tree, inserted in order.
	Routes []Range4
}

// NewFixtureConfig builds a fixture configuration named name in the
// agent's memory: the weights 1, 2 and 3, the counter, the device and the
// prefix tree of the routes.
//
// A name its field cannot hold and a range that ends before it starts are
// refused before anything is allocated. A failure frees what the build
// took; an exhausted agent fails with the allocator's out-of-memory error.
func NewFixtureConfig(owner *agent.Agent, name string, fixture Fixture) (*FixtureHandle, error) {
	if err := checkRanges(fixture.Routes); err != nil {
		return nil, fmt.Errorf("routes of fixture module %q: %w", name, err)
	}
	return sdk.BuildModule(owner, name, func(config *FixtureModule) error {
		return buildFixture(config, fixture)
	})
}

// buildFixture builds the body in its order: the weights, the counter,
// the device, then the prefix tree.
func buildFixture(config *FixtureModule, fixture Fixture) error {
	context := &config.Header.Entity.MemoryContext
	body := &config.Body
	body.Mode = fixture.Mode
	body.Arg = fixture.Arg
	weights, err := newSlice(context, &body.Weights, fixtureWeights)
	if err != nil {
		return fmt.Errorf("weights: %w", err)
	}
	for idx := range weights {
		weights[idx] = uint64(idx) + 1
	}
	body.Counter.Id, err = cpconfig.RegisterCounter(&config.Header.CounterRegistry, fixture.Counter, 1)
	if err != nil {
		return fmt.Errorf("counter: %w", err)
	}
	body.Device.Index, err = cpconfig.LinkDevice(&config.Header, fixture.Device)
	if err != nil {
		return fmt.Errorf("device: %w", err)
	}
	if err := buildLpm(&body.Routes, context, &config.Header.Entity, fixture.Routes); err != nil {
		return fmt.Errorf("routes: %w", err)
	}
	return nil
}

// ReleaseResources frees the route table and weights.
func (m *FixtureModule) ReleaseResources() {
	lpm.Free(&m.Body.Routes, &m.Header.Entity)
	sdk.FreeSlice(&m.Header.Entity.MemoryContext, &m.Body.Weights)
}
