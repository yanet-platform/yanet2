package l3b

import (
	"bytes"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ModuleUpdateBase holds the version read by the publisher for one update.
type ModuleUpdateBase struct {
	Token  []byte
	Config *l3bpb.ModuleConfig
}

// Changed reports whether the validated replacement needs publication.
//
// The publisher holds the same accepted version through the binding checks
// and publication. An omitted metadata string clears the previous value.
func (m ModuleUpdateBase) Changed(
	request *l3bpb.UpdateModuleConfigRequest,
	incarnations map[string][]byte,
) (bool, error) {
	if err := request.Validate(); err != nil {
		return false, status.Error(codes.InvalidArgument, err.Error())
	}
	next := request.GetConfig()
	if m.Config == nil || m.Config.GetName() != next.GetName() || m.Config.Validate() != nil ||
		len(m.Token) == 0 || len(m.Token) > 256 {
		return false, status.Error(codes.Unavailable, "inconsistent accepted module configuration")
	}
	if !bytes.Equal(m.Token, request.GetExpectedToken()) {
		return false, status.Error(codes.Aborted, "stale module token")
	}
	if err := CheckModuleBindings(next.GetBindings(), incarnations); err != nil {
		return false, err
	}
	return next.GetMetadata() != m.Config.GetMetadata() ||
		!proto.Equal(next.GetBindings(), m.Config.GetBindings()), nil
}

// CheckModuleBindings resolves a structurally validated create or replacement
// against the current virtual service incarnations, in binding order.
func CheckModuleBindings(bindings *l3bpb.BindingList, incarnations map[string][]byte) error {
	if bindings == nil {
		return status.Error(codes.InvalidArgument, "bindings are required")
	}
	for idx, target := range bindings.GetMembers() {
		if incarnations == nil {
			return status.Error(codes.Unavailable, "virtual service inventory unavailable")
		}
		current, found := incarnations[target.GetName()]
		if !found {
			return status.Errorf(codes.NotFound, "bindings[%d]: virtual service not found", idx)
		}
		if len(current) == 0 || len(current) > 256 {
			return status.Error(codes.Unavailable, "invalid virtual service incarnation")
		}
		if !bytes.Equal(current, target.GetIncarnation()) {
			return status.Errorf(codes.Aborted, "bindings[%d]: stale virtual service incarnation", idx)
		}
	}
	return nil
}
