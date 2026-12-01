package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <string.h>
#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_launch_roster.h"

// Single-CP layout: block and claim 0 remain the initial catalogue; 1 is the
// sole policy reservation. No reuse or transfer before a settlement protocol.
#include "prepared_policy.h"
#include "common/memory.h"

// A native compiler reservation is one discard-only pool claim. Its allocator,
// context and allocations all move together on a different attachment.

static bool policy_reservation(const struct l3b_instance_view *view,
    const struct l3b_instance_profile *profile, const struct l3b_layout_extent *blocks,
    uint32_t slot, uint64_t epoch, uint64_t incarnation, const uint8_t *bytes, size_t n,
    const struct acl_target *actions,const struct l3b_policy_tag *tags,uint32_t count,const struct acl_address_rule *nets,uint8_t *queries,size_t query_count,uint8_t *observed, bool verify, struct l3b_pool_claim *receipt, bool *index_busy) {
	bool native=count!=0;
	if (slot != 0 || (profile->participants != 1 && profile->participants != 2) || profile->blocks < 2 ||
	    profile->claims_per_participant < 2 || blocks[1].bytes < sizeof(struct policy_record) + n)
		return false;
	if (native && (blocks[1].bytes < sizeof(struct native_policy_arena) ||
	    n > blocks[1].bytes-sizeof(struct native_policy_arena))) return false;
	struct l3b_enrollment_slot *held = l3b_instance_enter(view, slot, epoch, incarnation);
	if (!held) return false;
	bool ok = false;
	struct l3b_roster_ref roster;
	if (profile->participants==2 && !l3b_read_launch_roster(view,profile,blocks,&roster)) goto done;
	const uint32_t tag = native ? UINT32_C(0x50544c33) : UINT32_C(0x50544c31);
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout,profile,blocks);
	if (!verify && pool.blocks && profile->blocks>11 && __atomic_load_n(&pool.blocks[11].claim,__ATOMIC_ACQUIRE)) {
		*index_busy=true;goto done;
	}
	uint64_t token = l3b_instance_claim_location(profile,slot,1);
	struct l3b_pool_claim *claim = (void *)l3b_pool_claim_record(pool,token);
	if (!claim) goto done;
	uint64_t current = __atomic_load_n(&pool.blocks[1].claim,__ATOMIC_SEQ_CST);
	if (verify) {
		const struct l3b_catalogue_mutation *intent = &view->authority->mutation;
		if (__atomic_load_n(&intent->owner,__ATOMIC_SEQ_CST) != incarnation || intent->epoch != epoch ||
		    __atomic_load_n(&intent->intent.operation,__ATOMIC_SEQ_CST) != receipt->operation ||
		    __atomic_load_n(&intent->phase,__ATOMIC_SEQ_CST) != L3B_CATALOGUE_PREPARING) goto done;
		if (current != token || receipt->participant != incarnation || receipt->operation == 0 ||
		    claim->operation != receipt->operation || claim->participant != incarnation) goto done;
		const struct policy_record *p = (void *)l3b_pool_claim_payload(pool,&pool.blocks[1],token,receipt->allocation);
		if (!p || p->allocation.identity != receipt->allocation.identity || p->tag != tag || p->bytes != n) goto done;
		const uint8_t *input=p->data;
		if (native) {
			const struct native_policy_arena *arena=(const void*)p;
			if (arena->input_offset<sizeof(*arena) || arena->input_offset>blocks[1].bytes-n ||
			    arena->tags_offset<sizeof(*arena) || arena->tags_offset>blocks[1].bytes-count*sizeof(*tags) ||
			    memcmp((const uint8_t*)arena+arena->tags_offset,tags,count*sizeof(*tags))) goto done;
			input=(const uint8_t*)arena+arena->input_offset;
		}
		ok=memcmp(input,bytes,n)==0;
	} else {
		if (current || claim->allocation.location || claim->allocation.identity || claim->operation || claim->participant) goto done;
		uint64_t operation = l3b_catalogue_mutation_begin(view,slot,epoch,incarnation);
		if (!operation) goto done;
		uint64_t id = l3b_allocation_reserve_ids(&view->authority->identity_high_water,1);
		if (!id) goto done;
		struct l3b_instance_claim_attempt a = {.slot=slot,.cell=1,.block=1,.epoch=epoch,.incarnation=incarnation,
		    .operation=operation,.allocation={blocks[1].offset,id}};
		*claim = (struct l3b_pool_claim){a.allocation,incarnation,a.operation};
		struct policy_record *p = (void *)l3b_instance_claim_block(view,profile,pool,&a);
		if (!p) goto done;
		uint8_t *input=p->data;
		if (native) {
			struct native_policy_arena *arena=(void*)p;
			block_allocator_init(&arena->allocator);
			block_allocator_put_arena(&arena->allocator,arena+1,blocks[1].bytes-sizeof(*arena));
			if (memory_context_init(&arena->context,"l3b-policy",&arena->allocator)) goto done;
			input=memory_balloc(&arena->context,n);
			if (!input) goto done;
			arena->input_offset=input-(uint8_t*)arena;
			struct acl_target *targets=memory_balloc(&arena->context,count*sizeof(*targets));
			if (!targets) goto done;
			struct l3b_policy_tag *stored_tags=memory_balloc(&arena->context,count*sizeof(*stored_tags));
			if (!stored_tags) goto done;
			if(nets){if(acl_compile_addresses(&arena->context,nets,count,&arena->networks)) goto done;}
			else if(acl_compile_unconditional(&arena->context,count,&arena->compiled)) goto done;
			memcpy(targets,actions,count*sizeof(*targets));
			memcpy(stored_tags,tags,count*sizeof(*stored_tags));
			arena->actions_offset=(uint8_t*)targets-(uint8_t*)arena;
			arena->tags_offset=(uint8_t*)stored_tags-(uint8_t*)arena;arena->rule_count=count;
			if (!nets) {
				uint32_t hit=acl_match_l2_rule(&arena->compiled.device,0,&arena->compiled.rules);
				if(hit>=count) goto done;
				uint64_t idx=0,scratch[2]={0};*observed=acl_run_stateless(targets+hit,&idx,scratch,0)==ACTION_ALLOW?ACTION_ALLOW:ACTION_DENY;
			} else for(size_t i=0;i<query_count;i++) {
				uint8_t *q=queries+34*i;
				uint32_t hit=acl_match_addresses(&arena->networks,q[0]==6,q+1,q+17);
				uint64_t idx=0,scratch[2]={0};q[33]=hit<count && acl_run_stateless(targets+hit,&idx,scratch,0)==ACTION_ALLOW?ACTION_ALLOW:ACTION_DENY;
			}
		}
		memcpy(input,bytes,n); p->bytes = n; p->tag = tag;
		*receipt = *claim;
		ok = true;
	}
done:
	l3b_enrollment_leave(held);
	return ok;
}
*/
import "C"

import (
	"encoding/binary"
	"errors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/bindings/go/cacl"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"runtime"
	"unsafe"
)

type PolicyReservation struct {
	state         *instanceParticipantState
	claim         C.struct_l3b_pool_claim
	firstDecision uint8
}

// ReservePolicy pins the first operation's immutable bytes until instance discard.
// This is preparation, not a policy association or catalogue acceptance.
func (m *InstanceParticipant) ReservePolicy(slot uint32, epoch, incarnation uint64, policy *pb.PolicyBinding) (PolicyReservation, error) {
	return m.policyReservation(slot, epoch, incarnation, policy, nil)
}

func (m *InstanceParticipant) CheckPolicy(slot uint32, epoch, incarnation uint64, policy *pb.PolicyBinding, receipt PolicyReservation) error {
	_, err := m.policyReservation(slot, epoch, incarnation, policy, &receipt)
	return err
}

var ErrTupleIndexOccupied = errors.New("tuple index entry occupied")

func canonicalPolicyFrame(p *pb.PolicyBinding) ([]byte, error) {
	normalized, err := p.CanonicalContent()
	if err != nil {
		return nil, err
	}
	var frame []byte
	for _, v := range [][]byte{p.Source, p.Key, p.Revision} {
		if len(v) == 0 || len(v) > 256 {
			return nil, errors.New("invalid policy tuple component")
		}
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(v)))
		frame = append(frame, v...)
	}
	return append(frame, normalized...), nil
}
func (m *InstanceParticipant) policyReservation(slot uint32, epoch, incarnation uint64, p *pb.PolicyBinding, expected *PolicyReservation, queries ...[34]byte) (PolicyReservation, error) {
	frame, err := canonicalPolicyFrame(p)
	if err != nil {
		return PolicyReservation{}, err
	}
	s := m.state
	if s == nil || expected != nil && expected.state != s {
		return PolicyReservation{}, errors.New("invalid policy reservation")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.view.layout == nil || s.slot != nil || len(s.profile.blocks) < 2 || uint64(len(frame)) > 0xffffffff || uint64(len(frame))+16 > uint64(s.profile.blocks[1].bytes) {
		return PolicyReservation{}, errors.New("policy reservation unavailable")
	}
	var targets []C.struct_acl_target
	var tags []C.struct_l3b_policy_tag
	var pins runtime.Pinner
	defer pins.Unpin()
	nets := make([]C.struct_acl_address_rule, len(p.GetRules().GetRules()))
	var addresses *C.struct_acl_address_rule
	v4 := func(list []*commonpb.IPv4Network) C.struct_filter_net4s {
		ns := make([]C.struct_net4, len(list))
		for idx, n := range list {
			binary.BigEndian.PutUint32(unsafe.Slice((*byte)(unsafe.Pointer(&ns[idx].addr)), 4), n.Addr.Addr&n.Mask.Addr)
			binary.BigEndian.PutUint32(unsafe.Slice((*byte)(unsafe.Pointer(&ns[idx].mask)), 4), n.Mask.Addr)
		}
		ptr := unsafe.SliceData(ns)
		if len(ns) == 0 {
			return C.struct_filter_net4s{}
		}
		pins.Pin(ptr)
		return C.struct_filter_net4s{items: ptr, count: C.uint32_t(len(ns))}
	}
	v6 := func(list []*commonpb.IPv6Network) C.struct_filter_net6s {
		ns := make([]C.struct_net6, len(list))
		for idx, n := range list {
			a := unsafe.Slice((*byte)(unsafe.Pointer(&ns[idx].addr)), 16)
			mask := unsafe.Slice((*byte)(unsafe.Pointer(&ns[idx].mask)), 16)
			binary.BigEndian.PutUint64(a, n.Addr.Hi&n.Mask.Hi)
			binary.BigEndian.PutUint64(a[8:], n.Addr.Lo&n.Mask.Lo)
			binary.BigEndian.PutUint64(mask, n.Mask.Hi)
			binary.BigEndian.PutUint64(mask[8:], n.Mask.Lo)
		}
		if len(ns) == 0 {
			return C.struct_filter_net6s{}
		}
		ptr := &ns[0]
		pins.Pin(ptr)
		return C.struct_filter_net6s{items: ptr, count: C.uint32_t(len(ns))}
	}
	names := map[string]bool{}
	for idx, rule := range p.GetRules().GetRules() {
		if len(rule.ProtoRanges)+len(rule.SrcPortRanges)+len(rule.DstPortRanges) != 0 || rule.GetFragment().GetKind() != 0 || len(rule.Actions) > C.ACL_MAX_ACTIONS || names[rule.Counter] || len(rule.Counter) == 0 || len(rule.Counter) >= C.COUNTER_NAME_LEN {
			return PolicyReservation{}, errors.New("unsupported native policy layout")
		}
		names[rule.Counter] = true
		tags = append(tags, C.struct_l3b_policy_tag{})
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&tags[idx])), int(C.COUNTER_NAME_LEN)), rule.Counter)
		if len(rule.Sources4)+len(rule.Sources6) != 0 {
			addresses = &nets[0]
			nets[idx] = C.struct_acl_address_rule{src4: v4(rule.Sources4), dst4: v4(rule.Destinations4), src6: v6(rule.Sources6), dst6: v6(rule.Destinations6)}
		}
		target := C.struct_acl_target{counter_id: C.uint64_t(idx), action_count: C.uint64_t(len(rule.Actions))}
		for j, action := range rule.Actions {
			switch action.Kind {
			case aclpb.ActionKind_ACTION_KIND_DENY:
				target.actions[j] = C.uint64_t(cacl.ActionDeny)
			case aclpb.ActionKind_ACTION_KIND_PASS:
				target.actions[j] = C.uint64_t(cacl.ActionAllow)
			case aclpb.ActionKind_ACTION_KIND_COUNT:
				target.actions[j] = C.uint64_t(cacl.ActionCount)
			default:
				return PolicyReservation{}, errors.New("unsupported native policy action")
			}
		}
		targets = append(targets, target)
	}
	var observed C.uint8_t
	var claim C.struct_l3b_pool_claim
	if expected != nil {
		claim = expected.claim
	}
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	if len(tags) != 0 {
		pins.Pin(&tags[0])
	}
	var busy C.bool
	if !C.policy_reservation(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint32_t(slot), C.uint64_t(epoch), C.uint64_t(incarnation), (*C.uint8_t)(unsafe.Pointer(&frame[0])), C.size_t(len(frame)), unsafe.SliceData(targets), unsafe.SliceData(tags), C.uint32_t(len(targets)), addresses, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(queries))), C.size_t(len(queries)), &observed, C.bool(expected != nil), &claim, &busy) {
		if busy {
			return PolicyReservation{}, ErrTupleIndexOccupied
		}
		return PolicyReservation{}, errors.New("policy reservation refused")
	}
	return PolicyReservation{s, claim, uint8(observed)}, nil
}
