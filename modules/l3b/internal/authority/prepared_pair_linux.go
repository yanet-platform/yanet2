package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_instance_profile.h"
#include "modules/l3b/dataplane/l3b_catalogue.h"

// One immutable descriptor of the pair's virtual service.
struct prepared_vs_descriptor {
	struct l3b_handle_descriptor base;
	struct l3b_allocation_ref front, back, counters;
	uint64_t candidate_token;
	uint32_t slots, ceiling;
};
_Static_assert(
	sizeof(struct prepared_vs_descriptor) == 120,
	"prepared VS descriptor layout"
);

// The authority outlives every entry. A dead holder cannot be displaced by a timeout.
struct tuple_domain {struct l3b_allocation_header allocation;uint64_t format,epoch,operation,owner;};
// Block 13 is a private catalogue candidate. The manifest lives with the
// independent domain claim, outside the set an abort can release.
struct pair_manifest {uint64_t sealed;struct l3b_allocation_ref predecessor,owned[11];};
#include "create_permits.h"

// One immutable config in this optional profile. A missing store is not an empty store.
struct config_store {uint64_t format,domain,accepted; struct l3b_name name; struct l3b_allocation_ref vs;};
#define CONFIG_EXTENT (sizeof(struct tuple_domain)+sizeof(struct pair_manifest)+sizeof(struct create_registry)+sizeof(struct config_store))
#define CONFIG_FORMAT UINT64_C(0x4346470001)
struct checker_snapshot {uint8_t identity[32],revision[32],checker[32],vs_name[32];uint64_t key,real;uint32_t timeout,retries;};
struct health_assignment {uint64_t phase,config;struct l3b_allocation_ref vs;uint8_t principal[32],assignment[32],activation[32],stream[32];uint64_t sequence,expires_ms;struct checker_snapshot settings;};
static uint64_t stream_now_ms(void){
	struct timespec t;
	if(clock_gettime(CLOCK_BOOTTIME,&t) || t.tv_sec<0 || (uint64_t)t.tv_sec>(UINT64_MAX-2999)/1000)return 0;
	return (uint64_t)t.tv_sec*1000+t.tv_nsec/1000000;
}
static void publish_assignment(struct health_assignment *dst,const struct health_assignment *src){
	// A fenced interrupted copy is unavailable, not a published activation.
	__atomic_store_n(&dst->phase,1,__ATOMIC_SEQ_CST);
	memcpy(&dst->config,&src->config,sizeof(*dst)-offsetof(struct health_assignment,config));
	__atomic_store_n(&dst->phase,2,__ATOMIC_RELEASE);
}
#define HEALTH_EXTENT (CONFIG_EXTENT+sizeof(struct health_assignment))
struct first_real {struct l3b_allocation_ref vs,descriptor,candidate;uint64_t key,incarnation;};
// Slot zero belongs to the initial catalogue CAS. Later slots never overwrite a predecessor.
struct probe_inventory {struct first_real entries[3];uint64_t current;};
#define REAL_EXTENT (HEALTH_EXTENT+sizeof(struct probe_inventory))
static struct config_store *config_storage(struct tuple_domain *d,uint64_t extent){
	return d && (extent==CONFIG_EXTENT || extent==HEALTH_EXTENT || extent==REAL_EXTENT)?(void*)(registry(d,extent)+1):NULL;
}
static struct config_store *config_authority(struct tuple_domain *d,uint64_t extent){
	struct config_store *c=config_storage(d,extent);
	return c && c->format==CONFIG_FORMAT && c->domain==d->allocation.identity?c:NULL;
}
static const uint8_t owned_blocks[]={1,2,3,4,5,6,11,13,9,10,8};
static bool manifest_matches(const struct l3b_instance_profile *p,struct l3b_pool_view pool,const struct pair_manifest *m,uint64_t owner,uint64_t op){
	if (pool.count!=14 || p->claims_per_participant!=14)return false;
	unsigned seen=0;
	for(size_t i=0;i<pool.count;i++){
		uint64_t token=__atomic_load_n(&pool.blocks[i].claim,__ATOMIC_ACQUIRE);
		if(!token)continue;
		const struct l3b_pool_claim *c=l3b_pool_claim_record(pool,token);
		if(!c || !c->operation || !c->participant || !c->allocation.identity || c->allocation.location!=pool.blocks[i].storage.offset)return false;
		if(c->operation!=op)continue;
		size_t j=0;while(j<sizeof(owned_blocks) && owned_blocks[j]!=i)j++;
		if(j==sizeof(owned_blocks) || c->participant!=owner || token!=l3b_instance_claim_location(p,0,i) || memcmp(&m->owned[j],&c->allocation,sizeof(c->allocation)))return false;
		const struct l3b_allocation_header *h=l3b_pool_claim_payload(pool,pool.blocks+i,token,c->allocation);
		if(!h || h->identity!=c->allocation.identity)return false;
		seen|=1u<<j;
	}
	return seen==2047;
}
static struct tuple_domain *domain(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b){
	if((p->blocks!=13 && p->blocks!=14) || p->claims_per_participant!=p->blocks || b[12].bytes<sizeof(struct tuple_domain)+(p->blocks==14?sizeof(struct pair_manifest):0))return NULL;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	uint64_t token=l3b_instance_claim_location(p,0,12);
	if(!pool.blocks || !token || __atomic_load_n(&pool.blocks[12].claim,__ATOMIC_ACQUIRE)!=token)return NULL;
	const struct l3b_pool_claim *c=l3b_pool_claim_record(pool,token);
	if(!c || !c->allocation.identity || c->operation!=c->allocation.identity || c->participant!=v->slots[0].incarnation)return NULL;
	struct tuple_domain *d=(void*)l3b_pool_claim_payload(pool,pool.blocks+12,token,c->allocation);
	return d && __atomic_load_n(&d->format,__ATOMIC_ACQUIRE)==UINT64_C(0x4152420001) && d->allocation.identity==c->operation?d:NULL;
}
static bool tuple_transition(struct tuple_domain *d,uint64_t owner,bool owes_settlement){
	uint64_t next=owes_settlement?d->allocation.identity:0;
	return __atomic_compare_exchange_n(&d->owner,&owner,next,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);
}

static bool published_descriptors_match(struct l3b_pool_view pool,struct l3b_root_guard *g,const struct pair_manifest *m,struct l3b_allocation_ref *current){
	const struct l3b_handle *service=l3b_handle_acquire_referenced(pool,g+2,2,m->owned[1],L3B_CATALOGUE_SERVICE);
	if(!service)return false;
	struct l3b_descriptor_read sd=l3b_handle_acquire_descriptor(pool,g+2,m->owned[1],g+3);
	bool ok=sd.result==L3B_ROOT_ACQUIRED && !memcmp(&sd.ref,m->owned+3,sizeof(sd.ref));
	if(sd.result==L3B_ROOT_ACQUIRED)l3b_root_guard_release(g+3);
	l3b_root_guard_release(g+2);if(!ok)return false;
	const struct l3b_handle *vs=l3b_handle_acquire_referenced(pool,g+2,3,m->owned[2],L3B_CATALOGUE_VIRTUAL_SERVICE);
	if(!vs || memcmp(&vs->parent,m->owned+1,sizeof(vs->parent))){if(vs)l3b_root_guard_release(g+2);return false;}
	struct l3b_descriptor_read vd=l3b_handle_acquire_descriptor(pool,g+2,m->owned[2],g+3);
	if(vd.result==L3B_ROOT_ACQUIRED){
		const struct prepared_vs_descriptor *d=(const void*)vd.header;
		bool initial=!memcmp(&vd.ref,m->owned+4,sizeof(vd.ref)) && !d->base.header.predecessor.location && !d->base.header.predecessor.identity;
		bool successor=!memcmp(&vd.ref,m->owned+8,sizeof(vd.ref)) && !memcmp(&d->base.header.predecessor,m->owned+4,sizeof(d->base.header.predecessor));
		ok=(initial || successor) && !memcmp(&d->base.handle,m->owned+2,sizeof(d->base.handle)) && !memcmp(&d->front,m->owned+5,sizeof(d->front)) && !d->back.location && !d->back.identity && !memcmp(&d->counters,m->owned+9,sizeof(d->counters)) && d->candidate_token==vd.ref.identity;
		l3b_root_guard_release(g+2);
		if(ok && current)*current=vd.ref;
		l3b_root_guard_release(g+3);
		return ok;
	}else ok=false;
	l3b_root_guard_release(g+2);return ok;
}
// Called with CP enrollment and the current catalogue guard held.
static bool read_published_pair(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,const struct l3b_allocation_ref *refs){
	struct tuple_domain *d=domain(v,p,b);if(!d || p->blocks!=14 || d->epoch!=epoch)return false;
	const struct pair_manifest *m=(const void*)(d+1);struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if(m->sealed!=d->operation || !manifest_matches(p,pool,m,owner,d->operation) || memcmp(refs,m->owned+1,4*sizeof(*refs)))return false;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	if(!g || __atomic_load_n(&g->location,__ATOMIC_SEQ_CST)!=m->owned[7].location)return false;
	const struct l3b_catalogue *c=(const void*)l3b_pool_claim_payload(pool,pool.blocks+13,l3b_instance_claim_location(p,0,13),m->owned[7]);
	return c && c->count==2 && c->entries[0].kind==L3B_CATALOGUE_SERVICE && c->entries[1].kind==L3B_CATALOGUE_VIRTUAL_SERVICE && !memcmp(&c->entries[0].handle,refs,sizeof(*refs)) && !memcmp(&c->entries[1].handle,refs+1,sizeof(*refs)) && c->entries[0].member_revision==d->operation && !c->entries[1].member_revision && published_descriptors_match(pool,g,m,NULL);
}
// The enrolled CP caller holds the catalogue guard. Only two roots are understood.
static int first_pair_target(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,uint32_t kind,const uint8_t *bytes,size_t n){
	struct tuple_domain *d=domain(v,p,b);
	struct l3b_name name;
	if(!d || p->blocks!=14 || d->epoch!=epoch || !l3b_name_set(&name,bytes,n))return -1;
	const struct pair_manifest *m=(const void*)(d+1);
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if(__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)!=d->operation || !manifest_matches(p,pool,m,owner,d->operation))return -1;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	if(!g)return -1;
	if(g->location==b[0].offset && m->predecessor.location==b[0].offset){
		const struct l3b_catalogue *c=l3b_catalogue_resolve_guarded(v->layout,g,m->predecessor,b[0]);
		return c && c->count==0 && !c->descriptor.predecessor.location && !c->descriptor.predecessor.identity && l3b_intent_claim_matches(pool,0,m->predecessor,0)?0:-1;
	}
	if(!read_published_pair(v,p,b,epoch,owner,m->owned+1))return -1;
	size_t index=kind==L3B_CATALOGUE_SERVICE?0:1;
	const struct l3b_handle *h=l3b_catalogue_acquire_handle(pool,g,m->owned[7],13,index,g+2,2+index);
	if(!h)return -1;
	struct l3b_name canon;
	bool valid=l3b_name_set(&canon,(const uint8_t*)h->name.bytes,strnlen(h->name.bytes,sizeof(h->name.bytes))) && !memcmp(&canon,&h->name,sizeof(canon));
	int result=valid?(memcmp(&name,&h->name,sizeof(name))==0):-1;
	l3b_root_guard_release(g+2);return result;
}
// Called only while the exact CP catalogue guard is held. An immutable
// descriptor token identifies a target, not the absence of incoming links.
static int removal_target(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,const uint8_t *bytes,size_t n,uint64_t *token){
	int found=first_pair_target(v,p,b,epoch,owner,L3B_CATALOGUE_VIRTUAL_SERVICE,bytes,n);
	if(found!=1)return found;
	const struct pair_manifest *m=(const void*)(domain(v,p,b)+1);
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	if(!g || !l3b_catalogue_acquire_handle(pool,g,m->owned[7],13,1,g+2,3))return -1;
	struct l3b_descriptor_read read=l3b_handle_acquire_descriptor(pool,g+2,m->owned[2],g+3);
	int result=-1;
	if(read.result==L3B_ROOT_ACQUIRED){
		const struct prepared_vs_descriptor *d=(const void*)read.header;
		bool initial=read.block==pool.blocks+5 && !memcmp(&read.ref,m->owned+4,sizeof(read.ref));
		bool successor=read.block==pool.blocks+9 && !memcmp(&read.ref,m->owned+8,sizeof(read.ref));
		if((initial || successor) && read.block->storage.bytes>=sizeof(*d) && d->candidate_token==read.ref.identity){*token=d->candidate_token;result=1;
			const struct config_store *cfg=config_authority(domain(v,p,b),b[12].bytes);
			if(cfg && __atomic_load_n(&cfg->accepted,__ATOMIC_ACQUIRE) && !memcmp(&cfg->vs,m->owned+2,sizeof(cfg->vs)))result=2;
		}
		l3b_root_guard_release(g+3);
	}
	l3b_root_guard_release(g+2);return result;
}
// Slot zero serializes acceptance with target resolution and O04. The CAS publishes
// the config itself, not an independently maintained incoming-reference count.
static int create_linked_config(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,const uint8_t *name,size_t n,const uint8_t *target,size_t tn,uint64_t incarnation,const uint8_t *permit,uint64_t *version){
	struct tuple_domain *d=domain(v,p,b);struct config_store *c=config_authority(d,b[12].bytes);struct l3b_name key;
	if(!c || d->epoch!=epoch || !l3b_name_set(&key,name,n))return -1;
	if(c->accepted)return !memcmp(&c->name,&key,sizeof(key))?2:-4;
	if(c->name.bytes[0] || c->vs.identity || c->vs.location)return -1;
	uint64_t now;struct create_registry *r=registry(d,b[12].bytes);
	if(!monotonic_ms(&now))return -1;if(!live_grant(r,permit,epoch,owner,L3B_CATALOGUE_MODULE_CONFIG,&key,now))return -2;
	int found=first_pair_target(v,p,b,epoch,owner,L3B_CATALOGUE_VIRTUAL_SERVICE,target,tn);if(found!=1)return found==0?-3:-1;
	const struct pair_manifest *m=(const void*)(d+1);if(m->owned[2].identity!=incarnation)return -2;
	uint64_t id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!id)return -1;
	if(!monotonic_ms(&now) || !live_grant(r,permit,epoch,owner,L3B_CATALOGUE_MODULE_CONFIG,&key,now))return -2;
	c->vs=m->owned[2];c->name=key;uint64_t empty=0;if(!__atomic_compare_exchange_n(&c->accepted,&empty,id,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST))return -1;
	for(size_t i=0;i<permit_limit;i++)if(r->grants[i].kind==L3B_CATALOGUE_MODULE_CONFIG && !memcmp(&r->grants[i].name,&key,sizeof(key)))r->grants[i].expires=0;
	*version=id;return 1;
}
// A write-once extension of the sealed first-pair candidate. The same root
// CAS accepts it; neither the checker nor its socket supplies the incarnation.
static int first_real_target(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,uint64_t key,bool prepare,struct first_real *out){
	if(p->blocks!=14 || b[12].bytes!=REAL_EXTENT)return -1;
	struct tuple_domain *d=domain(v,p,b);if(!d || d->epoch!=epoch)return -1;
	const struct pair_manifest *m=(const void*)(d+1);
	struct probe_inventory *inventory=(void*)((uint8_t*)d+HEALTH_EXTENT);
	uint64_t current=__atomic_load_n(&inventory->current,__ATOMIC_ACQUIRE);
	if(current>=3 || (prepare && current))return -1;
	struct first_real *r=inventory->entries+current;
	if(prepare){
		struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
		struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,sizeof(*g),_Alignof(struct l3b_root_guard));
		const struct l3b_catalogue *c=g?l3b_catalogue_resolve_guarded(v->layout,g,m->predecessor,b[0]):NULL;
		if(!c || c->count || m->sealed!=d->operation || !manifest_matches(p,pool,m,owner,d->operation) || v->authority->mutation.phase!=L3B_CATALOGUE_PREPARING || r->incarnation || !permit_take(d,owner))return -1;
		uint64_t id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);
		if(id)*r=(struct first_real){m->owned[2],m->owned[4],m->owned[7],key,id};
		return tuple_transition(d,owner,false) && id?1:-1;
	}
	if(!read_published_pair(v,p,b,epoch,owner,m->owned+1))return -1;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	if(!g || !l3b_catalogue_acquire_handle(pool,g,m->owned[7],13,1,g+2,3))return -1;
	struct l3b_descriptor_read descriptor=l3b_handle_acquire_descriptor(pool,g+2,m->owned[2],g+3);
	if(descriptor.result!=L3B_ROOT_ACQUIRED){l3b_root_guard_release(g+2);return -1;}
	uint64_t selected=3;
	for(uint64_t i=0;i<3;i++)if(inventory->entries[i].incarnation && !memcmp(&inventory->entries[i].descriptor,&descriptor.ref,sizeof(descriptor.ref))){selected=i;break;}
	l3b_root_guard_release(g+3);l3b_root_guard_release(g+2);
	if(selected>=3)return -1;
	r=inventory->entries+selected;
	if(selected>current)__atomic_compare_exchange_n(&inventory->current,&current,selected,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);
	if(!r->incarnation || r->incarnation>v->authority->identity_high_water || memcmp(&r->vs,m->owned+2,sizeof(r->vs)) || memcmp(&r->candidate,m->owned+7,sizeof(r->vs)))return -1;
	if(r->key!=key)return 0;
	*out=*r;return 1;
}
// Isolated probe profile only: slot zero serializes writers; publish the
// completed immutable successor with one CAS. No slot or identity is recycled.
static int replace_probe_real(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,uint64_t old_key,uint64_t old_vs,uint64_t old_id,uint64_t key){
	struct tuple_domain *d=domain(v,p,b);if(!d)return -1;
	const struct pair_manifest *m=(const void*)(d+1);
	struct probe_inventory *inventory=(void*)((uint8_t*)d+HEALTH_EXTENT);
	struct first_real old;
	int found=first_real_target(v,p,b,epoch,owner,old_key,false,&old);
	if(found<0)return -1;
	if(!found){
		struct first_real next;
		int active=first_real_target(v,p,b,epoch,owner,key,false,&next);
		if(active<0)return -1;
		if(active==1 && inventory->entries[0].key==old_key && inventory->entries[0].vs.identity==old_vs && inventory->entries[0].incarnation==old_id && inventory->entries[1].incarnation && inventory->entries[1].key==key && inventory->entries[1].incarnation==next.incarnation)return 1;
		return inventory->entries[1].incarnation?-2:0;
	}
	if(old.vs.identity!=old_vs || old.incarnation!=old_id)return 0;
	if(key==old_key)return 1;
	struct first_real *prepared=inventory->entries+1;
	if(prepared->incarnation && (prepared->key!=key || memcmp(&prepared->vs,&old.vs,sizeof(old.vs)) || memcmp(&prepared->candidate,&old.candidate,sizeof(old.candidate))))return -2;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	uint64_t token=l3b_instance_claim_location(p,0,9);
	const struct l3b_pool_claim *claim=l3b_pool_claim_record(pool,token);
	if(!claim || __atomic_load_n(&pool.blocks[9].claim,__ATOMIC_SEQ_CST)!=token || claim->participant!=owner || claim->operation!=d->operation || memcmp(&claim->allocation,m->owned+8,sizeof(claim->allocation)))return -1;
	struct prepared_vs_descriptor *next=(void*)l3b_pool_claim_payload(pool,pool.blocks+9,token,m->owned[8]);
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	const struct l3b_handle *handle=g?l3b_catalogue_acquire_handle(pool,g,m->owned[7],13,1,g+2,3):NULL;
	if(!next || !handle){if(handle)l3b_root_guard_release(g+2);return -1;}
	struct l3b_descriptor_read current=l3b_handle_acquire_descriptor(pool,g+2,m->owned[2],g+3);
	if(current.result!=L3B_ROOT_ACQUIRED || memcmp(&current.ref,&old.descriptor,sizeof(current.ref))){if(current.result==L3B_ROOT_ACQUIRED)l3b_root_guard_release(g+3);l3b_root_guard_release(g+2);return -1;}
	if(!prepared->incarnation){
		struct l3b_allocation_header allocation=next->base.header.allocation;
		*next=*(const struct prepared_vs_descriptor*)current.header;
		next->base.header.allocation=allocation;next->base.header.operation=d->operation;next->base.header.predecessor=current.ref;next->candidate_token=m->owned[8].identity;
		uint64_t id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!id){l3b_root_guard_release(g+3);l3b_root_guard_release(g+2);return -1;}
		struct first_real successor=old;successor.descriptor=m->owned[8];successor.key=key;successor.incarnation=0;*prepared=successor;
		__atomic_store_n(&prepared->incarnation,id,__ATOMIC_RELEASE);
	}else{
		const struct prepared_vs_descriptor *candidate=next,*source=(const void*)current.header;
		if(candidate->base.header.operation!=d->operation || memcmp(&candidate->base.header.predecessor,&current.ref,sizeof(current.ref)) || candidate->candidate_token!=m->owned[8].identity || memcmp(&candidate->base.handle,&source->base.handle,sizeof(candidate->base.handle)) || memcmp(&candidate->front,&source->front,sizeof(candidate->front)) || memcmp(&candidate->back,&source->back,sizeof(candidate->back)) || memcmp(&candidate->counters,&source->counters,sizeof(candidate->counters)) || candidate->slots!=source->slots || candidate->ceiling!=source->ceiling){l3b_root_guard_release(g+3);l3b_root_guard_release(g+2);return -1;}
	}
	l3b_root_guard_release(g+3);
	struct l3b_root_intent intent={current.ref,m->owned[8],d->operation};
	bool published=l3b_root_intent_try_publish(pool,(void*)&handle->descriptor,g+3,&intent,owner,token);
	l3b_root_guard_release(g+2);if(!published)return -1;
	uint64_t zero=0;return __atomic_compare_exchange_n(&inventory->current,&zero,1,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) || zero==1?1:-1;
}
*/
import "C"

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"net/netip"
	"unsafe"
)

// ObserveCreateTarget is an O01 preflight, not an absence interval or a create permit.
func (m *InstanceParticipant) ObserveCreateTarget(epoch, owner uint64, req *pb.PrepareCreateRequest) (bool, error) {
	if req == nil {
		return false, errors.New("missing create target")
	}
	if err := req.Validate(); err != nil {
		return false, err
	}
	var kind C.uint32_t
	switch req.GetKind() {
	case pb.Kind_KIND_SERVICE:
		kind = C.L3B_CATALOGUE_SERVICE
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		kind = C.L3B_CATALOGUE_VIRTUAL_SERVICE
	default:
		return false, errors.New("module config catalogue unavailable")
	}
	s := m.state
	name := req.GetName()
	var result C.int
	_, err := m.withCatalogue(0, epoch, owner, nil, func() {
		result = C.first_pair_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), kind, (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(name))), C.size_t(len(name)))
	})
	if err != nil {
		return false, err
	}
	if result < 0 {
		return false, errors.New("create target unavailable")
	}
	return result == 1, nil
}

// CheckRemovalTarget does not authorize a catalogue switch. Neither the
// accepted module-binding inventory nor observation settlement is present here.
func (m *InstanceParticipant) CheckRemovalTarget(epoch, owner uint64, req *pb.DeleteVirtualServiceRequest) error {
	if req == nil || req.Validate() != nil {
		return status.Error(codes.InvalidArgument, "invalid VS removal request")
	}
	s := m.state
	name := req.GetName()
	var token C.uint64_t
	var result C.int
	_, err := m.withCatalogue(0, epoch, owner, nil, func() {
		result = C.removal_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(name))), C.size_t(len(name)), &token)
	})
	if err != nil || result < 0 {
		return status.Error(codes.Unavailable, "VS removal target unavailable")
	}
	if result == 0 {
		return status.Error(codes.NotFound, "VS not present")
	}
	if binary.BigEndian.Uint64(req.ExpectedToken[:8]) != epoch ||
		binary.BigEndian.Uint64(req.ExpectedToken[8:]) != uint64(token) {
		return status.Error(codes.Aborted, "stale VS token")
	}
	if result == 2 {
		return status.Error(codes.FailedPrecondition, "accepted ModuleConfig references VS")
	}
	return status.Error(codes.Unavailable, "accepted links and disable-publication obligations not proven")
}

const healthExtent = C.HEALTH_EXTENT
const realExtent = C.REAL_EXTENT

type ProbeTarget struct {
	Key             netip.AddrPort
	VS, Incarnation uint64
}

func (m *InstanceParticipant) PrepareFirstReal(epoch, owner uint64, key netip.AddrPort) error {
	_, e := m.firstReal(epoch, owner, key, true)
	return e
}
func (m *InstanceParticipant) ReadProbeTarget(epoch, owner uint64, key netip.AddrPort) (ProbeTarget, error) {
	return m.firstReal(epoch, owner, key, false)
}
func (m *InstanceParticipant) firstReal(epoch, owner uint64, key netip.AddrPort, prepare bool) (ProbeTarget, error) {
	if !key.Addr().Is4() || key.Port() == 0 {
		return ProbeTarget{}, status.Error(codes.InvalidArgument, "expected IPv4 address and explicit probe port")
	}
	addr := key.Addr().As4()
	encoded := uint64(binary.BigEndian.Uint32(addr[:]))<<16 | uint64(key.Port())
	s := m.state
	var r C.struct_first_real
	var result C.int
	_, e := m.withCatalogue(0, epoch, owner, nil, func() {
		result = C.first_real_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), C.uint64_t(encoded), C.bool(prepare), &r)
	})
	if e != nil || result < 0 {
		return ProbeTarget{}, status.Error(codes.Unavailable, "real catalogue unavailable")
	}
	if result == 0 {
		return ProbeTarget{}, status.Error(codes.NotFound, "real key absent")
	}
	return ProbeTarget{key, uint64(r.vs.identity), uint64(r.incarnation)}, nil
}

// AdvanceHealthAssignment is a trusted CP operation, never a checker request.
func (m *InstanceParticipant) replaceProbeReal(epoch, owner uint64, expected ProbeTarget, next netip.AddrPort) error {
	encode := func(k netip.AddrPort) C.uint64_t {
		a := k.Addr().As4()
		return C.uint64_t(uint64(binary.BigEndian.Uint32(a[:]))<<16 | uint64(k.Port()))
	}
	if !expected.Key.Addr().Is4() || expected.Key.Port() == 0 || !next.Addr().Is4() || next.Port() == 0 {
		return status.Error(codes.InvalidArgument, "invalid real endpoint")
	}
	s := m.state
	var result C.int
	_, e := m.withCatalogue(0, epoch, owner, nil, func() {
		result = C.replace_probe_real(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), encode(expected.Key), C.uint64_t(expected.VS), C.uint64_t(expected.Incarnation), encode(next))
	})
	if e != nil {
		return e
	}
	switch result {
	case 1:
		return nil
	case 0:
		return status.Error(codes.Aborted, "obsolete real predecessor")
	case -2:
		return status.Error(codes.ResourceExhausted, "real history full")
	default:
		return status.Error(codes.Unavailable, "real replacement unavailable")
	}
}

// A renewal compares the previous activation; knowing a username cannot replace it.
func (m *InstanceParticipant) AdvanceHealthAssignment(epoch, owner, config uint64, principal string, previous *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamRequest, error) {
	return m.healthAssignment(epoch, owner, config, principal, previous, true, nil)
}

// CheckHealthAssignment checks scope only. It does not open a stream or accept a probe.
func (m *InstanceParticipant) CheckHealthAssignment(epoch, owner, config uint64, principal string, current *pb.OpenHealthStreamRequest) error {
	if current == nil {
		return status.Error(codes.InvalidArgument, "missing health activation")
	}
	_, err := m.healthAssignment(epoch, owner, config, principal, current, false, nil)
	return err
}

func (m *InstanceParticipant) healthAssignment(epoch, owner, config uint64, principal string, expected *pb.OpenHealthStreamRequest, advance bool, onCurrent func(*C.struct_health_assignment) codes.Code) (*pb.OpenHealthStreamRequest, error) {
	if principal == "" || config == 0 || (expected != nil && expected.Validate() != nil) {
		return nil, status.Error(codes.InvalidArgument, "invalid health assignment context")
	}
	digest := sha256.Sum256([]byte(principal))
	var next C.struct_health_assignment
	if advance {
		if _, err := rand.Read(unsafe.Slice((*byte)(unsafe.Pointer(&next.activation[0])), 32)); err != nil {
			return nil, err
		}
		if expected == nil {
			if _, err := rand.Read(unsafe.Slice((*byte)(unsafe.Pointer(&next.assignment[0])), 32)); err != nil {
				return nil, err
			}
		}
	}
	s := m.state
	decision := codes.Unavailable
	_, err := m.withCatalogue(0, epoch, owner, nil, func() {
		if len(s.profile.blocks) != 14 || (s.profile.blocks[12].bytes != healthExtent && s.profile.blocks[12].bytes != realExtent) {
			return
		}
		d := C.domain(&s.view, &s.profile.native, &s.profile.blocks[0])
		c := C.config_authority(d, s.profile.blocks[12].bytes)
		if c == nil || c.accepted == 0 || d.epoch != C.uint64_t(epoch) {
			return
		}
		manifest := (*C.struct_pair_manifest)(unsafe.Add(unsafe.Pointer(d), C.sizeof_struct_tuple_domain))
		if c.vs != manifest.owned[2] || !C.read_published_pair(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), &manifest.owned[1]) {
			return
		}
		if uint64(c.accepted) != config {
			decision = codes.Aborted
			return
		}
		a := (*C.struct_health_assignment)(unsafe.Add(unsafe.Pointer(c), C.sizeof_struct_config_store))
		if a.phase != 0 && a.phase != 2 {
			return
		}
		if expected == nil {
			if *a != (C.struct_health_assignment{}) {
				decision = codes.AlreadyExists
				return
			}
		} else {
			if a.phase != 2 || a.config != c.accepted || a.vs != c.vs {
				return
			}
			if !bytes.Equal(digest[:], C.GoBytes(unsafe.Pointer(&a.principal[0]), 32)) {
				decision = codes.PermissionDenied
				return
			}
			if !bytes.Equal(expected.AssignmentId, C.GoBytes(unsafe.Pointer(&a.assignment[0]), 32)) || !bytes.Equal(expected.ActivationId, C.GoBytes(unsafe.Pointer(&a.activation[0]), 32)) {
				decision = codes.Aborted
				return
			}
			next.assignment = a.assignment
			if onCurrent != nil {
				decision = onCurrent(a)
				return
			}
		}
		if advance {
			next.config = c.accepted
			next.vs = c.vs
			copy(unsafe.Slice((*byte)(unsafe.Pointer(&next.principal[0])), 32), digest[:])
			C.publish_assignment(a, &next)
		}
		decision = codes.OK
	})
	if err != nil || decision == codes.Unavailable {
		return nil, status.Error(codes.Unavailable, "health assignment authority unavailable")
	}
	if decision != codes.OK {
		return nil, status.Error(decision, "health assignment refused")
	}
	if !advance {
		return nil, nil
	}
	return &pb.OpenHealthStreamRequest{AssignmentId: C.GoBytes(unsafe.Pointer(&next.assignment[0]), 32), ActivationId: C.GoBytes(unsafe.Pointer(&next.activation[0]), 32)}, nil
}

const HealthRealExtent = realExtent
const streamLeaseMS = 2000

// AcceptCheckerConfig installs an immutable external snapshot for the isolated one-real,
// one-checker profile. The trusted loader resolves timeout and requires explicit retries.
func (m *InstanceParticipant) AcceptCheckerConfig(epoch, owner, config uint64, principal string, scope *pb.OpenHealthStreamRequest, identity, revision, checker, vsName string, target ProbeTarget, timeout uint32, retries *uint8) error {
	if scope == nil || identity == "" || revision == "" || checker == "" || vsName == "" || !target.Key.Addr().Is4() || target.Key.Port() == 0 || retries == nil || timeout == 0 {
		return status.Error(codes.InvalidArgument, "incomplete resolved checker configuration")
	}
	a4 := target.Key.Addr().As4()
	key := C.uint64_t(uint64(binary.BigEndian.Uint32(a4[:]))<<16 | uint64(target.Key.Port()))
	_, err := m.healthAssignment(epoch, owner, config, principal, scope, false, func(a *C.struct_health_assignment) codes.Code {
		if a.expires_ms != 0 || a.settings.timeout != 0 {
			return codes.FailedPrecondition
		}
		s := m.state
		if C.first_pair_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), C.L3B_CATALOGUE_VIRTUAL_SERVICE, (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(vsName))), C.size_t(len(vsName))) != 1 {
			return codes.Unavailable
		}
		next := *a
		cfg := &next.settings
		cfg.key = key
		cfg.real = C.uint64_t(target.Incarnation)
		cfg.timeout = C.uint32_t(timeout)
		cfg.retries = C.uint32_t(*retries)
		if target.VS != uint64(a.vs.identity) || !m.currentCheckerReal(epoch, owner, &next) {
			return codes.Aborted
		}
		for _, v := range []struct {
			dst   *C.uint8_t
			value string
		}{{&cfg.identity[0], identity}, {&cfg.revision[0], revision}, {&cfg.checker[0], checker}, {&cfg.vs_name[0], vsName}} {
			d := sha256.Sum256([]byte(v.value))
			copy(unsafe.Slice((*byte)(unsafe.Pointer(v.dst)), 32), d[:])
		}
		C.publish_assignment(a, &next)
		return codes.OK
	})
	return err
}

// Called only while the current catalogue is held.
func (m *InstanceParticipant) currentCheckerReal(epoch, owner uint64, a *C.struct_health_assignment) bool {
	s := m.state
	var real C.struct_first_real
	return a.settings.timeout != 0 && C.first_real_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), a.settings.key, false, &real) == 1 && real.vs == a.vs && real.incarnation == a.settings.real
}

// OpenHealthStream replaces the sole stream of a current activation. No view is accepted here.
func (m *InstanceParticipant) OpenHealthStream(epoch, owner, config uint64, principal string, scope *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamResponse, error) {
	if scope == nil {
		return nil, status.Error(codes.InvalidArgument, "missing activation")
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, status.Error(codes.Unavailable, "stream entropy unavailable")
	}
	_, err := m.healthAssignment(epoch, owner, config, principal, scope, false, func(a *C.struct_health_assignment) codes.Code {
		now := C.stream_now_ms()
		if !m.currentCheckerReal(epoch, owner, a) {
			return codes.Unavailable
		}
		if now == 0 || id == ([32]byte{}) || bytes.Equal(id[:], unsafe.Slice((*byte)(unsafe.Pointer(&a.stream[0])), 32)) {
			return codes.Unavailable
		}
		next := *a
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&next.stream[0])), 32), id[:])
		next.sequence = 0
		next.expires_ms = now + streamLeaseMS
		C.publish_assignment(a, &next)
		return codes.OK
	})
	if err != nil {
		return nil, err
	}
	return &pb.OpenHealthStreamResponse{StreamId: id[:], ValidForMs: streamLeaseMS}, nil
}

// ReadHealthStream compares the stream identity and reads its accepted sequence under the same guard.
func (m *InstanceParticipant) ReadHealthStream(epoch, owner, config uint64, principal string, scope *pb.OpenHealthStreamRequest, id []byte) (uint64, error) {
	if scope == nil || len(id) != 32 {
		return 0, status.Error(codes.InvalidArgument, "missing activation or invalid stream identity")
	}
	var seq uint64
	_, err := m.healthAssignment(epoch, owner, config, principal, scope, false, func(a *C.struct_health_assignment) codes.Code {
		if a.expires_ms == 0 || !bytes.Equal(id, unsafe.Slice((*byte)(unsafe.Pointer(&a.stream[0])), 32)) {
			return codes.Aborted
		}
		now := C.stream_now_ms()
		if now == 0 || a.expires_ms-now > streamLeaseMS && now < a.expires_ms {
			return codes.Unavailable
		}
		if now >= a.expires_ms {
			return codes.Aborted
		}
		seq = uint64(a.sequence)
		return codes.OK
	})
	return seq, err
}

// CheckInitialHealthView verifies membership, not probe provenance or publication.
func (m *InstanceParticipant) CheckInitialHealthView(epoch, owner, config uint64, principal string, req *pb.SubmitHealthViewRequest) error {
	if req == nil || req.Validate() != nil {
		return status.Error(codes.InvalidArgument, "invalid view")
	}
	h := req.Context
	scope := &pb.OpenHealthStreamRequest{AssignmentId: h.AssignmentId, ActivationId: h.ActivationId}
	_, err := m.healthAssignment(epoch, owner, config, principal, scope, false, func(a *C.struct_health_assignment) codes.Code {
		if !bytes.Equal(h.StreamId, unsafe.Slice((*byte)(unsafe.Pointer(&a.stream[0])), 32)) || a.expires_ms == 0 {
			return codes.Aborted
		}
		now := C.stream_now_ms()
		if now == 0 || a.expires_ms > now+streamLeaseMS {
			return codes.Unavailable
		}
		if now >= a.expires_ms {
			return codes.Aborted
		}
		if !m.currentCheckerReal(epoch, owner, a) {
			return codes.Unavailable
		}
		matches := func(v []byte, expected *C.uint8_t) bool {
			d := sha256.Sum256(v)
			return bytes.Equal(d[:], unsafe.Slice((*byte)(unsafe.Pointer(expected)), 32))
		}
		cfg := &a.settings
		if !matches(h.ConfigRevision, &cfg.revision[0]) {
			return codes.Aborted
		}
		if a.sequence != 0 || h.Seq != 1 || len(req.Checks) != 1 {
			return codes.FailedPrecondition
		}
		c := req.Checks[0]
		k := c.Real.Key
		if !matches(c.CheckerId, &cfg.checker[0]) || !matches([]byte(c.Vs.Name), &cfg.vs_name[0]) || !bytes.Equal(c.Vs.Incarnation, binary.BigEndian.AppendUint64(nil, uint64(a.vs.identity))) || !bytes.Equal(c.Real.Incarnation, binary.BigEndian.AppendUint64(nil, uint64(cfg.real))) || len(k.DestinationAddress) != 4 || k.Port == nil || (uint64(binary.BigEndian.Uint32(k.DestinationAddress))<<16|uint64(*k.Port)) != uint64(cfg.key) {
			return codes.Aborted
		}
		return codes.OK
	})
	return err
}

// CreatePermitLifetimeMS is the fixed lifetime of every production grant.
const CreatePermitLifetimeMS uint32 = 300000

// PrepareCreate issues one fixed-lifetime grant on the authority clock.
func (m *InstanceParticipant) PrepareCreate(epoch, owner uint64, req *pb.PrepareCreateRequest) (*pb.PrepareCreateResponse, error) {
	return m.prepareCreate(epoch, owner, req, CreatePermitLifetimeMS)
}

func (m *InstanceParticipant) prepareCreate(epoch, owner uint64, req *pb.PrepareCreateRequest, lifetime uint32) (*pb.PrepareCreateResponse, error) {
	if req == nil || req.Validate() != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid create target")
	}
	kind := C.uint32_t(C.L3B_CATALOGUE_SERVICE)
	switch req.GetKind() {
	case pb.Kind_KIND_SERVICE:
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		kind = C.L3B_CATALOGUE_VIRTUAL_SERVICE
	case pb.Kind_KIND_MODULE_CONFIG:
		kind = C.L3B_CATALOGUE_MODULE_CONFIG
	default:
		return nil, status.Error(codes.InvalidArgument, "unsupported create kind")
	}
	name := req.GetName()
	var key C.struct_l3b_name
	if !C.l3b_name_set(&key, (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(name))), C.size_t(len(name))) {
		return nil, status.Error(codes.InvalidArgument, "invalid create target name")
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return nil, status.Error(codes.Unavailable, "permit entropy unavailable")
	}
	s := m.state
	var issueErr error
	_, err := m.withCatalogue(0, epoch, owner, nil, func() {
		d := C.domain(&s.view, &s.profile.native, &s.profile.blocks[0])
		var result C.int
		if kind == C.L3B_CATALOGUE_MODULE_CONFIG {
			if d == nil || len(s.profile.blocks) != 14 || d.epoch != C.uint64_t(epoch) {
				issueErr = status.Error(codes.Unavailable, "missing config domain")
				return
			}
			c := C.config_authority(d, s.profile.blocks[12].bytes)
			if c != nil && c.accepted != 0 && c.accepted <= s.view.authority.identity_high_water && c.name == key && c.vs.identity != 0 && c.vs.location != 0 {
				issueErr = status.Error(codes.AlreadyExists, "target exists")
				return
			}
			if c == nil || c.accepted != 0 || c.name.bytes[0] != 0 || c.vs.identity != 0 || c.vs.location != 0 {
				issueErr = status.Error(codes.Unavailable, "config slot unavailable")
				return
			}
		} else {
			result = C.first_pair_target(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), kind, (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(name))), C.size_t(len(name)))
		}
		if result == 1 {
			issueErr = status.Error(codes.AlreadyExists, "target exists")
			return
		}
		if result < 0 || d == nil || !bool(C.permit_take(d, C.uint64_t(owner))) {
			issueErr = status.Error(codes.Unavailable, "permit authority unavailable")
			return
		}
		defer func() {
			if !C.tuple_transition(d, C.uint64_t(owner), false) {
				issueErr = status.Error(codes.Unavailable, "permit authority changed")
			}
		}()
		// Enrollment is exclusive for slot zero, including across attachments.
		switch C.issue_grant(C.registry(d, s.profile.blocks[12].bytes), C.uint64_t(epoch), C.uint64_t(owner), kind, &key, C.uint32_t(lifetime), (*C.uint8_t)(&token[0])) {
		case 1:
		case 0:
			issueErr = status.Error(codes.ResourceExhausted, "permit registry full")
		default:
			issueErr = status.Error(codes.Unavailable, "permit registry unavailable")
		}
	})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "catalogue unavailable")
	}
	if issueErr != nil {
		return nil, issueErr
	}
	return &pb.PrepareCreateResponse{Permit: token, ValidForMs: lifetime}, nil
}

// CreateLinkedConfig admits one immutable single-binding config in the opt-in profile.
func (m *InstanceParticipant) CreateLinkedConfig(epoch, owner uint64, req *pb.CreateModuleConfigRequest) (*pb.CreateModuleConfigResponse, error) {
	if req == nil || req.Validate() != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid module config")
	}
	cfg := req.Config
	if len(cfg.Bindings.Members) != 1 || cfg.Metadata != nil {
		return nil, status.Error(codes.Unavailable, "config exceeds single-binding profile")
	}
	link := cfg.Bindings.Members[0]
	if len(link.Incarnation) != 8 {
		return nil, status.Error(codes.InvalidArgument, "invalid target incarnation")
	}
	var permit [32]byte
	if len(req.Permit) == len(permit) {
		copy(permit[:], req.Permit)
	}
	s := m.state
	var result C.int
	var id C.uint64_t
	_, err := m.withCatalogue(0, epoch, owner, nil, func() {
		if len(s.profile.blocks) != 14 {
			result = -1
			return
		}
		result = C.create_linked_config(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(cfg.Name))), C.size_t(len(cfg.Name)), (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(link.Name))), C.size_t(len(link.Name)), C.uint64_t(binary.BigEndian.Uint64(link.Incarnation)), (*C.uint8_t)(&permit[0]), &id)
	})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "catalogue unavailable")
	}
	switch result {
	case 1:
		return &pb.CreateModuleConfigResponse{Accepted: &pb.AcceptedVersion{Incarnation: binary.BigEndian.AppendUint64(nil, uint64(id)), Token: binary.BigEndian.AppendUint64(nil, uint64(id))}}, nil
	case 2:
		return nil, status.Error(codes.AlreadyExists, "config exists")
	case -2:
		return nil, status.Error(codes.Aborted, "stale permit or incarnation")
	case -3:
		return nil, status.Error(codes.NotFound, "target absent")
	case -4:
		return nil, status.Error(codes.ResourceExhausted, "config slot occupied")
	default:
		return nil, status.Error(codes.Unavailable, "config authority unavailable")
	}
}
