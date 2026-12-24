package acl

import (
	"google.golang.org/protobuf/proto"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/internal/aclconv"
)

// Compare the union of validated alternatives independently of their order.
func equalRule(left, right *aclpb.Rule) bool {
	if proto.Equal(left, right) {
		return true
	}
	if left == nil || right == nil || left.Counter != right.Counter || len(left.Transports) == 0 || len(right.Transports) == 0 {
		return false
	}
	leftTransports, leftErr := aclconv.Transports(
		left.Transports,
		make([]aclshm.Transport, len(left.Transports)),
	)
	rightTransports, rightErr := aclconv.Transports(
		right.Transports,
		make([]aclshm.Transport, len(right.Transports)),
	)
	if leftErr != nil || rightErr != nil || !aclshm.EqualTransports(leftTransports, rightTransports) {
		return false
	}
	left, right = proto.CloneOf(left), proto.CloneOf(right)
	left.Transports, right.Transports = nil, nil
	return proto.Equal(left, right)
}
