// Package acltest builds requests for direct calls to ACL handlers.
package acltest

import (
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// Update builds a fresh request with no state map links.
func Update(name string, rules []aclshm.ACLRule) *aclfb.UpdateConfigRequest {
	snapshot := xerror.Unwrap(aclsnapshot.Build(flatbuffers.NewBuilder(0), name, rules, "", ""))
	return fbtest.Receive(snapshot.UpdateConfig())
}

// Counters selects every configuration when the name is empty.
func Counters(name string) *aclfb.GetRulesCountersRequest {
	builder := flatbuffers.NewBuilder(0)
	offset := builder.CreateString(name)
	aclfb.GetRulesCountersRequestStart(builder)
	aclfb.GetRulesCountersRequestAddName(builder, offset)
	builder.Finish(aclfb.GetRulesCountersRequestEnd(builder))
	return aclfb.GetRootAsGetRulesCountersRequest(builder.FinishedBytes(), 0)
}

// RuleSelector builds a request for a direct GetMetricsRules call.
type RuleSelector struct {
	Config   string
	Device   string
	Pipeline string
	Function string
	Chain    string
}

// Request returns the selector as a FlatBuffers table.
func (m RuleSelector) Request() *aclfb.GetMetricsRulesRequest {
	builder := flatbuffers.NewBuilder(128)
	config := builder.CreateString(m.Config)
	device := builder.CreateString(m.Device)
	pipeline := builder.CreateString(m.Pipeline)
	function := builder.CreateString(m.Function)
	chain := builder.CreateString(m.Chain)
	aclfb.GetMetricsRulesRequestStart(builder)
	aclfb.GetMetricsRulesRequestAddConfig(builder, config)
	aclfb.GetMetricsRulesRequestAddDevice(builder, device)
	aclfb.GetMetricsRulesRequestAddPipeline(builder, pipeline)
	aclfb.GetMetricsRulesRequestAddFunction(builder, function)
	aclfb.GetMetricsRulesRequestAddChain(builder, chain)
	builder.Finish(aclfb.GetMetricsRulesRequestEnd(builder))
	return aclfb.GetRootAsGetMetricsRulesRequest(builder.FinishedBytes(), 0)
}
