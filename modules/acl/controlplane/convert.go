package acl

import (
	"errors"
	flatbuffers "github.com/google/flatbuffers/go"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// ConvertRules subjects embedded rules to the standalone ACL decoder.
func ConvertRules(rules []*aclfb.RuleT) ([]aclshm.ACLRule, error) {
	for _, r := range rules {
		if r == nil {
			return nil, errors.New("missing rule")
		}
		for _, t := range r.Transports {
			if t == nil || t.Protocol == nil || t.Protocol.Value == nil {
				return nil, errors.New("missing transport condition")
			}
			switch v := t.Protocol.Value.(type) {
			case *aclfb.TcpT:
				if v != nil && t.Protocol.Type == aclfb.ProtocolTcp {
					continue
				}
			case *aclfb.UdpT:
				if v != nil && t.Protocol.Type == aclfb.ProtocolUdp {
					continue
				}
			case *aclfb.IcmpT:
				if v != nil && (t.Protocol.Type == aclfb.ProtocolIcmp || t.Protocol.Type == aclfb.ProtocolIcmpv6) {
					continue
				}
			}
			return nil, errors.New("invalid transport condition")
		}
	}
	b := flatbuffers.NewBuilder(0)
	req := aclfb.UpdateConfigRequestT{Name: "l3b", Rules: rules}
	b.Finish(req.Pack(b))
	var view aclfb.UpdateConfigRequest
	if !view.InitFlatBuffer(b.FinishedBytes()) {
		return nil, errors.New("invalid embedded ACL")
	}
	_, out, err := aclsnapshot.TakeRequest(&view)
	return out, err
}
