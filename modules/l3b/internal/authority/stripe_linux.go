package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "session_front.h"

// Caller retains the private, never-recycled front and DP enrollment. No
// packet path may use this receipt as an authoritative chain descriptor.
static bool stripe_begin(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,
    const struct l3b_layout_extent *blocks,uint64_t epoch,uint64_t dp,
    struct l3b_allocation_ref ref,struct l3b_allocation_ref vs,uint64_t cp,uint64_t op,
    uint64_t worker,uint64_t journal,const struct l3b_flow_key *key,
    unsigned step,uint64_t serial,uint32_t old_slot,uint64_t version,uint32_t new_slot,uint64_t *result) {
	struct l3b_roster_ref r;
	if(!epoch || !l3b_read_launch_roster(v,p,blocks,&r) || r.incarnation!=dp ||
	   (step==5 ? !l3b_gate_drained(&v->authority->gate,epoch,v->slots,v->slot_count) : !l3b_catalogue_mutation_enrolled(v,1,epoch,dp))) return false;
	uint64_t base=r.identity+2;
	if(worker<base || (worker-base)%2 || (worker-base)/2>=r.count || journal!=worker+1) return false;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,blocks);
	uint64_t token=l3b_instance_claim_location(p,0,6);
	if(!pool.blocks || !token || __atomic_load_n(&pool.blocks[6].claim,__ATOMIC_ACQUIRE)!=token || blocks[6].bytes<sizeof(struct l3b_front_storage)) return false;
	const struct l3b_pool_claim *claim=l3b_pool_claim_record(pool,token);
	struct l3b_front_storage *f=(void*)l3b_pool_claim_payload(pool,&pool.blocks[6],token,ref);
	if(!claim || claim->participant!=cp || claim->operation!=op || !f || f->allocation.identity!=ref.identity ||
	   f->vs.location!=vs.location || f->vs.identity!=vs.identity || !vs.identity || !vs.location ||
	   f->roster.incarnation!=dp || f->roster.identity!=r.identity || f->roster.count!=r.count ||
	   f->slots>(blocks[6].bytes-sizeof(*f))/sizeof(f->records[0])) return false;
	size_t tail=sizeof(*f)+(size_t)f->slots*sizeof(f->records[0]);
	if(r.count>(blocks[6].bytes-tail)/sizeof(struct l3b_private_stripe)) return false;
	struct l3b_private_stripe *cells=(void*)((uint8_t*)f+tail);
	const struct l3b_worker_launch admitted=cells[(worker-base)/2].admitted;
	if(admitted.worker!=worker || admitted.journal!=journal) return false;
	uint64_t hash=UINT64_C(14695981039346656037);
	for(unsigned i=0;i<8;i++) hash=(hash^(uint8_t)(vs.identity>>(8*i)))*UINT64_C(1099511628211);
	for(size_t i=0;i<sizeof(*key);i++) hash=(hash^((const uint8_t*)key)[i])*UINT64_C(1099511628211);
	struct l3b_private_stripe *cell=&cells[hash%r.count];
	struct l3b_launch_roster *roster=l3b_layout_resolve(v->layout,L3B_LAYOUT_POOLS,blocks[7].offset,blocks[7].bytes,_Alignof(struct l3b_launch_roster));
	if (!roster) return false;
	uint64_t *active=(uint64_t *)(roster->entries+r.count)+(worker-base)/2;
	uint64_t location=ref.location+tail+(hash%r.count)*sizeof(*cell);
	uint64_t free=0;
	if (step>=2) {
		uint64_t phase=__atomic_load_n(&cell->phase,__ATOMIC_ACQUIRE);
		if (!serial || !version || old_slot>=f->slots || new_slot>=f->slots || old_slot==new_slot ||
		    phase<2 || phase>(step==5?5:4) || cell->serial!=serial || cell->sealed_serial!=serial || cell->sealed_journal!=journal || cell->sealed_version!=version ||
		    cell->old_slot!=old_slot || cell->new_slot!=new_slot || cell->old_front.location!=ref.location ||
		    cell->old_front.identity!=ref.identity || cell->new_front.location!=ref.location || cell->new_front.identity!=ref.identity ||
		    cell->back.location || cell->back.identity || cell->back_slot || cell->prior_suppression || memcmp(key,&cell->key,sizeof(*key))) return false;
		if (step==5) {
			struct l3b_front_record *old=&f->records[old_slot], *next=&f->records[new_slot];
			uint64_t a=*active,c=cell->owner_journal,x=old->physical_owner,y=next->physical_owner;
			if (phase==2 || phase==3) {
				if (a!=location || c!=journal || x!=journal || y!=journal || !old->real_incarnation || memcmp(&old->key,key,sizeof(*key))) return false;
				if (phase==2) {
					if ((old->version!=version && old->version!=0) || (next->version!=version && next->version!=0) ||
					    (next->version && memcmp(old,next,offsetof(struct l3b_front_record,version)))) return false;
					// Source bytes never changed. Restore visibility before dropping destination.
					old->version=version;next->version=0;
					__atomic_store_n(&cell->phase,5,__ATOMIC_RELEASE); // aborted, cleanup only
				} else {
					if (old->version || next->version!=version || memcmp(old,next,offsetof(struct l3b_front_record,version))) return false;
					__atomic_store_n(&cell->phase,4,__ATOMIC_RELEASE);
				}
			} else {
				// Only prefixes of old -> next -> stripe -> journal cleanup are legal.
				if (!a && !c) return true; // slots may since have been reused
				if (a!=location || (c!=journal && c!=0) || (x && x!=journal) || (y && y!=journal) || (x && !y) || (!c && (x||y))) return false;
			}
			if(x) __atomic_store_n(&old->physical_owner,0,__ATOMIC_RELEASE);
			if(y) __atomic_store_n(&next->physical_owner,0,__ATOMIC_RELEASE);
			if(c) __atomic_store_n(&cell->owner_journal,0,__ATOMIC_RELEASE);
			__atomic_store_n(active,0,__ATOMIC_RELEASE);return true;
		}
		// SETTLED retries never touch physical slots: a later key may own them.
		if (phase==4) return step==3 && !__atomic_load_n(&cell->owner_journal,__ATOMIC_ACQUIRE) && !__atomic_load_n(active,__ATOMIC_ACQUIRE);
		struct l3b_front_record *old=&f->records[old_slot],*next=&f->records[new_slot];
		if (__atomic_load_n(active,__ATOMIC_ACQUIRE)!=location || cell->owner_journal!=journal ||
		    old->physical_owner!=journal || next->physical_owner!=journal ||
		    !old->real_incarnation || memcmp(&old->key,key,sizeof(*key))) return false;
		const size_t bytes=offsetof(struct l3b_front_record,version);
		if (phase==2) {
			if (old->version!=version || next->version!=0) return false;
			if (step==4) { *result=old_slot;return true; }
			if (step!=2) return false;
			memcpy(next,old,bytes);next->version=version;
			old->version=0;
			__atomic_store_n(&cell->phase,3,__ATOMIC_RELEASE);
			return true;
		}
		if (old->version || next->version!=version || memcmp(old,next,bytes)) return false;
		if (step==4) { *result=new_slot;return true; }
		if (step!=3) return false;
		__atomic_store_n(&cell->phase,4,__ATOMIC_RELEASE);
		__atomic_store_n(&old->physical_owner,0,__ATOMIC_RELEASE);
		__atomic_store_n(&next->physical_owner,0,__ATOMIC_RELEASE);
		__atomic_store_n(&cell->owner_journal,0,__ATOMIC_RELEASE);
		__atomic_store_n(active,0,__ATOMIC_RELEASE);
		return true;
	}
	if (step==1) {
		// Private single-layer relocation, no back or suppression cell exists.
		// The locked source is the immutable redo/undo image until settlement.
		if (!version || old_slot==new_slot || old_slot>=f->slots || new_slot>=f->slots ||
		    __atomic_load_n(active,__ATOMIC_ACQUIRE)!=location ||
		    __atomic_load_n(&cell->owner_journal,__ATOMIC_ACQUIRE)!=journal ||
		    __atomic_load_n(&cell->serial,__ATOMIC_ACQUIRE)!=serial || !serial ||
		    __atomic_load_n(&cell->phase,__ATOMIC_ACQUIRE)!=1 || memcmp(&cell->key,key,sizeof(*key))) return false;
		struct l3b_front_record *old=&f->records[old_slot], *next=&f->records[new_slot];
		struct l3b_front_record *first=old_slot<new_slot?old:next,*last=old_slot<new_slot?next:old;
		if (!__atomic_compare_exchange_n(&first->physical_owner,&free,journal,false,__ATOMIC_ACQ_REL,__ATOMIC_ACQUIRE)) return false;
		if (!__atomic_compare_exchange_n(&last->physical_owner,&free,journal,false,__ATOMIC_ACQ_REL,__ATOMIC_ACQUIRE)) {
			__atomic_store_n(&first->physical_owner,0,__ATOMIC_RELEASE);return false;
		}
		if (old->version!=version || !old->real_incarnation || memcmp(&old->key,key,sizeof(*key)) || next->version!=0 ||
		    !l3b_catalogue_mutation_enrolled(v,1,epoch,dp) || __atomic_load_n(&cell->phase,__ATOMIC_ACQUIRE)!=1) {
			__atomic_store_n(&last->physical_owner,0,__ATOMIC_RELEASE);
			__atomic_store_n(&first->physical_owner,0,__ATOMIC_RELEASE);return false;
		}
		cell->old_front=ref;cell->new_front=ref;cell->old_slot=old_slot;cell->new_slot=new_slot;
		cell->sealed_version=version;cell->sealed_journal=journal;cell->sealed_serial=serial;
		cell->back=(struct l3b_allocation_ref){0};cell->back_slot=0;cell->prior_suppression=0;
		__atomic_store_n(&cell->phase,2,__ATOMIC_RELEASE);
		return true;
	}
	if (!__atomic_compare_exchange_n(active,&free,location,false,__ATOMIC_ACQ_REL,__ATOMIC_ACQUIRE)) return false;
	uint64_t phase=__atomic_load_n(&cell->phase,__ATOMIC_ACQUIRE);
	if((phase!=0 && phase!=4) ||
	   !__atomic_compare_exchange_n(&cell->owner_journal,&free,journal,false,__ATOMIC_ACQ_REL,__ATOMIC_ACQUIRE)) {
		// No stripe right acquired. Only this attempt owns the journal reservation.
		__atomic_store_n(active,0,__ATOMIC_RELEASE);
		return false;
	}
	uint64_t issued=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);
	if(!issued){__atomic_store_n(&cell->owner_journal,0,__ATOMIC_RELEASE);__atomic_store_n(active,0,__ATOMIC_RELEASE);return false;}
	__atomic_store_n(&cell->phase,1,__ATOMIC_RELEASE); // PREPARING, payload not sealed
	cell->key=*key;
	__atomic_store_n(&cell->serial,issued,__ATOMIC_RELEASE);*result=issued;
	return true;
}
*/
import "C"

import (
	"encoding/binary"
	"net/netip"
	"os"
	"runtime"
	"unsafe"
)

// TryBeginStripe enters PREPARING only. The caller must retain the DP slot
// while workers run; each worker uses its own single-use journal incarnation.
func (m *InstanceParticipant) TryBeginStripe(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16) bool {
	_, ok := m.BeginStripe(f, epoch, worker, journal, client, vip, transport, ports)
	return ok
}

func (m *InstanceParticipant) BeginStripe(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16) (uint64, bool) {
	return m.stripeStep(f, epoch, worker, journal, client, vip, transport, ports, nil, 0)
}

// StripeMove seals a byte-preserving relocation, not a refresh or new pin.
type StripeMove struct {
	Serial, Version  uint64
	OldSlot, NewSlot uint32
}

func (m *InstanceParticipant) TryReadyStripeMove(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16, move StripeMove) bool {
	_, ok := m.stripeStep(f, epoch, worker, journal, client, vip, transport, ports, &move, 1)
	return ok
}

type MoveStep uint8

const (
	CommitMove  MoveStep = 2
	SettleMove  MoveStep = 3
	ObserveMove MoveStep = 4
)

func (m *InstanceParticipant) AdvanceStripeMove(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16, move StripeMove, step MoveStep) (uint64, bool) {
	if step < CommitMove || step > ObserveMove {
		return 0, false
	}
	return m.stripeStep(f, epoch, worker, journal, client, vip, transport, ports, &move, step)
}

// RecoverMove is serialized by the original supervisor, and never reopens admission.
func (m *InstanceOwner) RecoverMove(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16, move StripeMove) bool {
	s := f.pair.reservation.state
	if s == nil || m.state == nil || m.state.file == nil || len(m.state.incarnations) != 2 {
		return false
	}
	info, err := m.state.file.Stat()
	if err != nil || !os.SameFile(info, s.backing) || !m.FinishFencedClose(epoch) {
		return false
	}
	p := InstanceParticipant{state: s}
	_, ok := p.stripeStep(f, epoch, worker, journal, client, vip, transport, ports, &move, 5, uint64(m.state.incarnations[1]))
	return ok
}

func (m *InstanceParticipant) stripeStep(f SessionFront, epoch, worker, journal uint64, client, vip netip.Addr, transport uint8, ports *[2]uint16, move *StripeMove, step MoveStep, fencedDP ...uint64) (uint64, bool) {
	s := m.state
	if s == nil || f.pair.reservation.state == nil || !client.IsValid() || client.BitLen() != vip.BitLen() || client.Zone() != "" || vip.Zone() != "" {
		return 0, false
	}
	var addr, dst [16]byte
	family := 6
	if client.Is4() {
		family = 4
	}
	copy(addr[:], client.AsSlice())
	copy(dst[:], vip.AsSlice())
	var portBytes [4]byte
	var pp *C.uint8_t
	if ports != nil {
		binary.BigEndian.PutUint16(portBytes[:2], ports[0])
		binary.BigEndian.PutUint16(portBytes[2:], ports[1])
		pp = (*C.uint8_t)(unsafe.Pointer(&portBytes[0]))
	}
	var key C.struct_l3b_flow_key
	if !C.l3b_flow_key_set(&key, C.uint8_t(family), C.uint8_t(transport), (*C.uint8_t)(unsafe.Pointer(&addr[0])), (*C.uint8_t)(unsafe.Pointer(&dst[0])), pp) {
		return 0, false
	}
	if move == nil {
		s.mutex.RLock()
		defer s.mutex.RUnlock()
	} else {
		s.mutex.Lock()
		defer s.mutex.Unlock()
	}
	dp := s.incarnation
	if step == 5 && len(fencedDP) == 1 {
		dp = fencedDP[0]
	} else if s.slot == nil {
		return 0, false
	}
	if s.view.layout == nil || dp == 0 || !os.SameFile(s.backing, f.pair.reservation.state.backing) {
		return 0, false
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	defer pins.Unpin()
	var payload StripeMove
	if move != nil {
		payload = *move
	}
	var result C.uint64_t
	ok := C.stripe_begin(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(dp), f.ref, f.pair.refs[1], f.pair.reservation.claim.participant, f.pair.reservation.claim.operation, C.uint64_t(worker), C.uint64_t(journal), &key, C.uint(step), C.uint64_t(payload.Serial), C.uint32_t(payload.OldSlot), C.uint64_t(payload.Version), C.uint32_t(payload.NewSlot), &result)
	return uint64(result), bool(ok)
}
