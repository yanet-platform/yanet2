package acl

import (
	"google.golang.org/protobuf/proto"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Compare the union of validated alternatives independently of their order.
func equalRule(left, right *aclpb.Rule) bool {
	if proto.Equal(left, right) {
		return true
	}
	if left == nil || right == nil || left.Counter != right.Counter || len(left.Transports) == 0 || len(right.Transports) == 0 {
		return false
	}
	if !aclshm.EqualTransports(left.Transports, right.Transports) {
		return false
	}
	left, right = proto.CloneOf(left), proto.CloneOf(right)
	left.Transports, right.Transports = nil, nil
	return proto.Equal(left, right)
}
