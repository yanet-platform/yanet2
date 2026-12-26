package operator

import (
	"context"
	"errors"
	"fmt"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

type fakeFunctionClient struct {
	getResp    *ynfb.GetFunctionResponseT
	getErr     error
	updates    int
	lastUpdate *ynfb.UpdateFunctionRequest
}

func (m *fakeFunctionClient) Get(
	ctx context.Context,
	request *xgrpc.FlatBuffer[ynfb.GetFunctionRequest],
	options ...grpc.CallOption,
) (*ynfb.GetFunctionResponse, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(m.getResp.Pack(builder))
	return ynfb.GetRootAsGetFunctionResponse(builder.FinishedBytes(), 0), nil
}

func (m *fakeFunctionClient) Update(
	ctx context.Context,
	request *xgrpc.FlatBuffer[ynfb.UpdateFunctionRequest],
	options ...grpc.CallOption,
) (*ynfb.UpdateFunctionResponse, error) {
	m.updates++
	m.lastUpdate = fbtest.Receive(request)
	return fbtest.Receive(ynfb.NewUpdateFunctionResponse()), nil
}

// makeGetResp builds a single chain with the supplied modules in order.
func makeGetResp(modules ...*commonfb.ModuleIdT) *ynfb.GetFunctionResponseT {
	return &ynfb.GetFunctionResponseT{
		Function: &ynfb.FunctionT{
			Id: &commonfb.FunctionIdT{Name: "fn:test"},
			Chains: []*ynfb.FunctionChainT{{
				Chain:  &ynfb.ChainT{Name: "default", Modules: modules},
				Weight: 1,
			}},
		},
	}
}

var functionActuatorSpecModules = []*commonfb.ModuleIdT{
	{
		Type: "forward",
		Name: "fwd0",
	},
}

// functionActuatorSpec builds the single-chain function the legacy cases
// publish, one forward module under the default chain.
func functionActuatorSpec() *ynfb.FunctionT {
	return &ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: "fn:test"},
		Chains: []*ynfb.FunctionChainT{{
			Chain:  &ynfb.ChainT{Name: "default", Modules: functionActuatorSpecModules},
			Weight: 1,
		}},
	}
}

func Test_FunctionActuator_Basic(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
		),
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_GetErrorAbortsWithoutUpdateDefaultStrategy(t *testing.T) {
	c := &fakeFunctionClient{
		getErr: errors.New("not found"),
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.Error(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_PdumpPresentExactStrategyNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "pdump",
				Name: "pd0",
			},
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
		),
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_GetErrorAbortsWithoutUpdate(t *testing.T) {
	c := &fakeFunctionClient{
		getErr: errors.New("not found"),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.Error(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_ChainMissingNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: &ynfb.GetFunctionResponseT{
			Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: "fn:test"},
				Chains: []*ynfb.FunctionChainT{{
					Chain: &ynfb.ChainT{
						Name:    "other",
						Modules: functionActuatorSpecModules,
					},
					Weight: 1,
				}},
			},
		},
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_ChainMatchesExactlyNoPdumpSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_PdumpBeforeAndAfterMatchingSurvivorsSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "pdump",
				Name: "pd0",
			},
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
			&commonfb.ModuleIdT{
				Type: "pdump",
				Name: "pd1",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_PdumpBetweenModulesAndAtStartSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "pdump",
				Name: "pd0",
			},
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 0, c.updates)
}

func Test_FunctionActuator_WrongModuleTypeNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(&commonfb.ModuleIdT{
			Type: "route",
			Name: "fwd0",
		}),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_CorrectTypeWrongOrderNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: &ynfb.GetFunctionResponseT{
			Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: "fn:test"},
				Chains: []*ynfb.FunctionChainT{{
					Chain: &ynfb.ChainT{
						Name: "default",
						Modules: []*commonfb.ModuleIdT{
							{Type: "forward", Name: "fwd1"},
							{Type: "forward", Name: "fwd0"},
						},
					},
					Weight: 1,
				}},
			},
		},
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_ExtraNonPdumpModuleNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
			&commonfb.ModuleIdT{
				Type: "nat64",
				Name: "nat0",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_ForwardWithWrongNameNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd99",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

func Test_FunctionActuator_PdumpxPrefixNotFilteredNotSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: makeGetResp(
			&commonfb.ModuleIdT{
				Type: "pdumpx",
				Name: "pd0",
			},
			&commonfb.ModuleIdT{
				Type: "forward",
				Name: "fwd0",
			},
		),
	}

	err := NewFunctionActuator(c, WithIgnorePDump()).Apply(t.Context(), ynfb.NewFunctionUpdate(functionActuatorSpec()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

// functionDefinition builds a two-chain definition, one chain holding two
// modules, so weight, chain set and module order are all in play.
func functionDefinition() *ynfb.FunctionT {
	return &ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: "fn:acl"},
		Chains: []*ynfb.FunctionChainT{
			{
				Chain: &ynfb.ChainT{
					Name: "default",
					Modules: []*commonfb.ModuleIdT{
						{Type: "acl", Name: "acl-in"},
						{Type: "fwstate", Name: "fwstate0"},
					},
				},
				Weight: 3,
			},
			{
				Chain: &ynfb.ChainT{
					Name:    "bypass",
					Modules: []*commonfb.ModuleIdT{{Type: "forward", Name: "bypass"}},
				},
				Weight: 1,
			},
		},
	}
}

// Test_FunctionActuator_MatchingDefinitionSkipped verifies that a
// gateway holding the same chains, weights and modules is left alone.
func Test_FunctionActuator_MatchingDefinitionSkipped(t *testing.T) {
	c := &fakeFunctionClient{
		getResp: &ynfb.GetFunctionResponseT{Function: functionDefinition()},
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionDefinition()))
	require.NoError(t, err)
	require.Equal(t, 0, c.updates)
}

// Test_FunctionActuator_ChainOrderMatters verifies that chains in another
// order count as drift, as the order decides which packets each chain gets.
func Test_FunctionActuator_ChainOrderMatters(t *testing.T) {
	reordered := functionDefinition()
	reordered.Chains[0], reordered.Chains[1] = reordered.Chains[1], reordered.Chains[0]
	c := &fakeFunctionClient{
		getResp: &ynfb.GetFunctionResponseT{Function: reordered},
	}

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(functionDefinition()))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
}

// Test_FunctionActuator_MissingIdentity rejects empty updates before a
// gateway lookup.
func Test_FunctionActuator_MissingIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request *ynfb.UpdateFunctionRequest
	}{
		{name: "nil request"},
		{name: "absent function", request: ynfb.NewFunctionUpdate(nil)},
		{name: "absent id", request: ynfb.NewFunctionUpdate(&ynfb.FunctionT{})},
		{name: "empty name", request: ynfb.NewFunctionUpdate(&ynfb.FunctionT{Id: &commonfb.FunctionIdT{}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := NewFunctionActuator(nil).Apply(t.Context(), tc.request)
			require.ErrorContains(t, err, "function has no name")
		})
	}
}

// Test_FunctionActuator_RejectsChainlessDefinition verifies that a definition
// without chains is refused before it can reach the gateway.
func Test_FunctionActuator_RejectsChainlessDefinition(t *testing.T) {
	c := &fakeFunctionClient{}
	definition := functionDefinition()
	definition.Chains = nil

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(definition))

	require.ErrorContains(t, err, "has no chains")
	require.Equal(t, 0, c.updates)
}

// Test_FunctionActuator_Drift verifies that each way the gateway can drift
// from the definition triggers an update under either comparison strategy.
func Test_FunctionActuator_Drift(t *testing.T) {
	cases := []struct {
		name  string
		drift func(current *ynfb.FunctionT)
	}{
		{
			name:  "weight changed",
			drift: func(current *ynfb.FunctionT) { current.Chains[0].Weight = 1 },
		},
		{
			name: "extra chain",
			drift: func(current *ynfb.FunctionT) {
				current.Chains = append(current.Chains, &ynfb.FunctionChainT{
					Chain:  &ynfb.ChainT{Name: "extra"},
					Weight: 1,
				})
			},
		},
		{
			name:  "missing chain",
			drift: func(current *ynfb.FunctionT) { current.Chains = current.Chains[:1] },
		},
		{
			name: "chain renamed",
			drift: func(current *ynfb.FunctionT) {
				current.Chains[1].Chain.Name = "fallback"
			},
		},
		{
			name: "module order swapped",
			drift: func(current *ynfb.FunctionT) {
				modules := current.Chains[0].Chain.Modules
				modules[0], modules[1] = modules[1], modules[0]
			},
		},
		{
			name: "module dropped",
			drift: func(current *ynfb.FunctionT) {
				current.Chains[0].Chain.Modules = current.Chains[0].Chain.Modules[:1]
			},
		},
		{
			name: "chain duplicated in place of another",
			drift: func(current *ynfb.FunctionT) {
				current.Chains[1] = current.Chains[0]
			},
		},
	}

	for _, tc := range cases {
		for _, ignorePdump := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ignore pdump %t", tc.name, ignorePdump), func(t *testing.T) {
				current := functionDefinition()
				tc.drift(current)
				var options []FunctionActuatorOption
				if ignorePdump {
					options = append(options, WithIgnorePDump())
					chain := current.Chains[0].Chain
					chain.Modules = append([]*commonfb.ModuleIdT{{Type: "pdump", Name: "pd0"}}, chain.Modules...)
				}
				c := &fakeFunctionClient{
					getResp: &ynfb.GetFunctionResponseT{Function: current},
				}

				err := NewFunctionActuator(c, options...).Apply(t.Context(), ynfb.NewFunctionUpdate(functionDefinition()))
				require.NoError(t, err)
				require.Equal(t, 1, c.updates)
			})
		}
	}
}

// Test_FunctionActuator_PdumpInDefinition verifies that a definition carrying
// pdump itself is skipped when pdump is ignored and updated otherwise.
func Test_FunctionActuator_PdumpInDefinition(t *testing.T) {
	cases := []struct {
		name        string
		options     []FunctionActuatorOption
		gateway     []*commonfb.ModuleIdT
		wantUpdates int
	}{
		{
			name:        "ignored, gateway lacks pdump",
			options:     []FunctionActuatorOption{WithIgnorePDump()},
			gateway:     []*commonfb.ModuleIdT{{Type: "forward", Name: "fwd0"}},
			wantUpdates: 0,
		},
		{
			name:    "ignored, gateway holds another pdump",
			options: []FunctionActuatorOption{WithIgnorePDump()},
			gateway: []*commonfb.ModuleIdT{
				{Type: "forward", Name: "fwd0"},
				{Type: "pdump", Name: "pd1"},
			},
			wantUpdates: 0,
		},
		{
			name:        "exact, gateway lacks pdump",
			gateway:     []*commonfb.ModuleIdT{{Type: "forward", Name: "fwd0"}},
			wantUpdates: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			definition := functionActuatorSpec()
			definition.Chains[0].Chain.Modules = []*commonfb.ModuleIdT{
				{Type: "pdump", Name: "pd0"},
				{Type: "forward", Name: "fwd0"},
			}
			c := &fakeFunctionClient{getResp: makeGetResp(tc.gateway...)}

			err := NewFunctionActuator(c, tc.options...).Apply(t.Context(), ynfb.NewFunctionUpdate(definition))
			require.NoError(t, err)
			require.Equal(t, tc.wantUpdates, c.updates)
		})
	}
}

// Test_FunctionActuator_AbsentFunctionPublished verifies that a
// function the gateway does not know is published as is.
func Test_FunctionActuator_AbsentFunctionPublished(t *testing.T) {
	c := &fakeFunctionClient{
		getErr: status.Error(codes.NotFound, "no such function"),
	}
	definition := functionDefinition()

	err := NewFunctionActuator(c).Apply(t.Context(), ynfb.NewFunctionUpdate(definition))
	require.NoError(t, err)
	require.Equal(t, 1, c.updates)
	require.True(t, ynfb.NewFunctionUpdate(definition).Function(nil).Equal(c.lastUpdate.Function(nil)))
}
