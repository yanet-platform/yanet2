package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "session_front.h"
#include "modules/l3b/dataplane/l3b_catalogue.h"

struct discovered_move { uint64_t worker,journal,serial,phase; struct l3b_allocation_ref front,vs; uint64_t op,version; uint32_t old_slot,new_slot; struct l3b_flow_key key; };

// Diagnostic only: one private front, one sealed move and no other owners.
static bool discover_move(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,
    const struct l3b_layout_extent *blocks,uint64_t epoch,uint64_t cp,uint64_t dp,struct discovered_move *out) {
	struct l3b_roster_ref roster;
	if (p->blocks!=8) return false; // Only the single-front layout is recoverable here.
	if (!cp || !dp || v->slot_count!=2 || v->slots[0].incarnation!=cp || v->slots[1].incarnation!=dp || !l3b_read_launch_roster(v,p,blocks,&roster) || roster.incarnation!=dp ||
	    !l3b_gate_drained(&v->authority->gate,epoch,v->slots,v->slot_count)) return false;
	const struct l3b_catalogue_mutation *mutation=&v->authority->mutation;
	uint64_t op=mutation->intent.operation;
	if (!op || mutation->owner!=cp || mutation->epoch!=epoch || mutation->phase!=L3B_CATALOGUE_PREPARING) return false;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,blocks);
	struct l3b_allocation_ref refs[7];
	for (size_t i=0;i<7;i++) {
		uint64_t token=l3b_instance_claim_location(p,0,i);
		const struct l3b_pool_claim *claim=l3b_pool_claim_record(pool,token);
		if (!claim || pool.blocks[i].claim!=token || claim->participant!=cp || (i && claim->operation!=op) || !claim->operation) return false;
		refs[i]=claim->allocation;
		const struct l3b_allocation_header *h=l3b_pool_claim_payload(pool,&pool.blocks[i],token,refs[i]);
		if (!h || h->identity!=refs[i].identity) return false;
	}
	if (v->authority->catalogue.location!=refs[0].location || blocks[6].bytes<sizeof(struct l3b_front_storage)) return false;
	const struct l3b_front_storage *f=l3b_layout_resolve(v->layout,L3B_LAYOUT_POOLS,refs[6].location,blocks[6].bytes,_Alignof(struct l3b_front_storage));
	if (!f || memcmp(&f->vs,&refs[3],sizeof(f->vs)) || memcmp(&f->roster,&roster,sizeof(roster)) || f->slots<16 || f->slots>f->ceiling ||
	    f->slots>(blocks[6].bytes-sizeof(*f))/sizeof(f->records[0])) return false;
	size_t tail=sizeof(*f)+(size_t)f->slots*sizeof(f->records[0]);
	if (roster.count>(blocks[6].bytes-tail)/sizeof(struct l3b_private_stripe)) return false;
	const struct l3b_private_stripe *cells=(const void*)((const uint8_t*)f+tail);
	const struct l3b_launch_roster *r=l3b_layout_resolve(v->layout,L3B_LAYOUT_POOLS,blocks[7].offset,blocks[7].bytes,_Alignof(struct l3b_launch_roster));
	const uint64_t *active=(const void*)(r->entries+roster.count);
	size_t idx=0;uint64_t location=0;
	for(size_t i=0;i<roster.count;i++) if(active[i]) {if(location) return false;idx=i;location=active[i];}
	uint64_t start=refs[6].location+tail;
	bool done=!location;
	if (done) {
		// With no locator, only a unique, fully cleaned terminal intent is evidence.
		for(size_t i=0;i<roster.count;i++) if(cells[i].phase==4 || cells[i].phase==5) {
			if(location) return false; location=start+i*sizeof(*cells);
			uint64_t j=cells[i].sealed_journal;
			if(j<roster.identity+3 || (j-roster.identity-3)%2) return false;
			idx=(j-roster.identity-3)/2;if(idx>=roster.count) return false;
		}
	}
	// Every non-selected stripe must be pristine, not just missing its locator.
	for(size_t i=0;i<roster.count;i++) if(!location || location!=start+i*sizeof(*cells)) {
		const struct l3b_private_stripe idle={.admitted=r->entries[i]};
		if(memcmp(cells+i,&idle,sizeof(idle))) return false;
	}
	if (!location) {
		for(size_t i=0;i<f->slots;i++) if(f->records[i].physical_owner) return false;
		*out=(struct discovered_move){0};return true;
	}
	if (location<start || (location-start)%sizeof(*cells) || (location-start)/sizeof(*cells)>=roster.count) return false;
	size_t stripe=(location-start)/sizeof(*cells);
	const struct l3b_private_stripe *c=cells+stripe;
	for(size_t i=0;i<roster.count;i++) if(memcmp(&cells[i].admitted,&r->entries[i],sizeof(cells[i].admitted)) || (i!=stripe && (cells[i].phase || cells[i].owner_journal || cells[i].serial))) return false;
	uint64_t journal=r->entries[idx].journal;
	if ((done ? (c->phase!=4 && c->phase!=5) : (c->phase!=2 && c->phase!=3)) || !c->serial || c->sealed_serial!=c->serial || c->serial>v->authority->identity_high_water || c->owner_journal!=(done?0:journal) || c->sealed_journal!=journal || !c->sealed_version ||
	    c->old_slot>=f->slots || c->new_slot>=f->slots || c->old_slot==c->new_slot || c->back.location || c->back.identity || c->back_slot || c->prior_suppression ||
	    memcmp(&refs[6],&c->old_front,sizeof(c->old_front)) || memcmp(&refs[6],&c->new_front,sizeof(c->new_front))) return false;
	uint64_t hash=UINT64_C(14695981039346656037);
	for(unsigned i=0;i<8;i++) hash=(hash^(uint8_t)(f->vs.identity>>(8*i)))*UINT64_C(1099511628211);
	for(size_t i=0;i<sizeof(c->key);i++) hash=(hash^((const uint8_t*)&c->key)[i])*UINT64_C(1099511628211);
	if (hash%roster.count!=stripe) return false;
	for(size_t i=0;i<f->slots;i++) if(f->records[i].physical_owner!=(!done && (i==c->old_slot || i==c->new_slot)?journal:0)) return false;
	const struct l3b_front_record *old=f->records+c->old_slot,*next=f->records+c->new_slot;
	if(!old->real_incarnation || memcmp(&old->key,&c->key,sizeof(c->key))) return false;
	if((c->phase==2 || c->phase==5) ? (old->version!=c->sealed_version || next->version) : (old->version || next->version!=c->sealed_version || memcmp(old,next,offsetof(struct l3b_front_record,version)))) return false;
	*out=(struct discovered_move){r->entries[idx].worker,journal,c->serial,c->phase,refs[6],refs[3],op,c->sealed_version,c->old_slot,c->new_slot,c->key};return true;
}
*/
import "C"
import (
	"encoding/binary"
	"net/netip"
	"runtime"
	"unsafe"
)

// MoveObservation is not a release capability.
type MoveObservation struct{ Worker, Journal, Serial, Phase, FrontOffset, FrontIdentity, VSOffset, VSIdentity uint64 }

type MoveDiscovery uint8

const (
	MoveUnavailable MoveDiscovery = iota
	MoveIdle
	MoveFound
)

func (m *InstanceOwner) DiscoverMove(epoch uint64) (MoveObservation, MoveDiscovery) {
	d, state := m.scanMove(epoch)
	if state != MoveFound {
		return MoveObservation{}, state
	}
	return MoveObservation{uint64(d.worker), uint64(d.journal), uint64(d.serial), uint64(d.phase), uint64(d.front.location), uint64(d.front.identity), uint64(d.vs.location), uint64(d.vs.identity)}, MoveFound
}

func (m *InstanceOwner) scanMove(epoch uint64) (d C.struct_discovered_move, state MoveDiscovery) {
	s := m.state
	if s == nil || !s.closing || len(s.incarnations) != 2 || m.ProveExit() != nil {
		return d, MoveUnavailable
	}
	p := s.profile
	v := s.native.view
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	if !C.discover_move(&v, &p.native, &p.blocks[0], C.uint64_t(epoch), s.incarnations[0], s.incarnations[1], &d) {
		return d, MoveUnavailable
	}
	if d.serial == 0 {
		return d, MoveIdle
	}
	return d, MoveFound
}

// RecoverDiscoveredMove accepts no caller-supplied observation or receipt.
func (m *InstanceOwner) RecoverDiscoveredMove(epoch uint64) bool {
	d, state := m.scanMove(epoch)
	if state != MoveFound {
		return false
	}
	s := m.state
	info, err := s.file.Stat()
	if err != nil {
		return false
	}
	// Admission is closed; borrow the owner's retained mapping under its serialized lifetime.
	backingDev, backingIno := fileIdentity(info)
	p := InstanceParticipant{state: &instanceParticipantState{view: s.native.view, profile: s.profile, backingDev: backingDev, backingIno: backingIno}}
	var f SessionFront
	f.ref = d.front
	f.pair.refs[1] = d.vs
	f.pair.reservation.state = p.state
	f.pair.reservation.claim.operation = d.op
	f.pair.reservation.claim.participant = s.incarnations[0]
	n := 16
	if d.key.family == 4 {
		n = 4
	} else if d.key.family != 6 {
		return false
	}
	addr := func(a *C.uint8_t) netip.Addr {
		v, _ := netip.AddrFromSlice(unsafe.Slice((*byte)(unsafe.Pointer(a)), n))
		return v
	}
	var ports *[2]uint16
	if d.key.port_present == 1 {
		ports = &[2]uint16{binary.BigEndian.Uint16(C.GoBytes(unsafe.Pointer(&d.key.src_port_be[0]), 2)), binary.BigEndian.Uint16(C.GoBytes(unsafe.Pointer(&d.key.dst_port_be[0]), 2))}
	}
	return m.RecoverMove(f, epoch, uint64(d.worker), uint64(d.journal), addr(&d.key.client[0]), addr(&d.key.vip[0]), uint8(d.key.transport), ports, StripeMove{uint64(d.serial), uint64(d.version), uint32(d.old_slot), uint32(d.new_slot)})
}
