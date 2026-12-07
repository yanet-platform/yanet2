package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_catalogue.h"
#include "session_front.h"
#include "policy_reader.h"

// Only the FD3 test binary links this stop point. No hook state lives in backing.
extern void l3b_test_unsealed(unsigned block) __attribute__((weak));

struct prepared_packet { uint64_t worker,bytes; uint8_t family,src[16],dst[16],verdict; };

struct reserved_tuple_entry {
	struct l3b_allocation_header allocation;
	uint64_t reserved_format,epoch;
	struct l3b_pool_claim binding;
	struct l3b_allocation_ref predecessor,service,descriptor;
	uint64_t adopted,cp_drop;
};
_Static_assert(sizeof(struct reserved_tuple_entry)==120,"tuple entry must fit block 11");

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
static bool reserve_domain(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,struct l3b_pool_view pool,struct l3b_instance_claim_attempt a){
	if((p->blocks!=13 && p->blocks!=14) || p->claims_per_participant!=p->blocks || pool.blocks[12].storage.bytes<sizeof(struct tuple_domain)+(p->blocks==14?sizeof(struct pair_manifest):0))return false;
	uint64_t token=l3b_instance_claim_location(p,0,12);struct l3b_pool_claim *c=(void*)l3b_pool_claim_record(pool,token);
	if(!c || c->allocation.location || c->allocation.identity || c->participant || c->operation || __atomic_load_n(&pool.blocks[12].claim,__ATOMIC_ACQUIRE))return false;
	uint64_t op=a.operation;a.operation=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!a.operation)return false;
	a.block=a.cell=12;a.allocation=(struct l3b_allocation_ref){pool.blocks[12].storage.offset,a.operation};*c=(struct l3b_pool_claim){a.allocation,a.incarnation,a.operation};
	struct tuple_domain *d=(void*)l3b_instance_claim_block(v,p,pool,&a);if(!d)return false;
	d->epoch=a.epoch;d->operation=op;
	struct config_store *config=config_storage(d,pool.blocks[12].storage.bytes);
	if(config){*config=(struct config_store){.format=CONFIG_FORMAT,.domain=d->allocation.identity};}
	__atomic_store_n(&d->format,UINT64_C(0x4152420001),__ATOMIC_RELEASE);return true;
}
static int tuple_enter(const struct l3b_instance_view *v,struct tuple_domain *d,uint32_t slot,uint64_t epoch,uint64_t owner){
	if(!d || d->epoch!=epoch)return -1;
	struct l3b_enrollment_slot *held=l3b_instance_enter(v,slot,epoch,owner);
	if (!held) return -1;
	uint64_t idle=0;
	if (__atomic_compare_exchange_n(&d->owner,&idle,owner,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST)) return 1;
	l3b_enrollment_leave(held);return 0;
}
static bool tuple_transition(struct tuple_domain *d,uint64_t owner,bool owes_settlement){
	uint64_t next=owes_settlement?d->allocation.identity:0;
	return __atomic_compare_exchange_n(&d->owner,&owner,next,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);
}
static bool seal_pair_manifest(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,struct l3b_pool_view pool,struct l3b_instance_claim_attempt a,struct l3b_allocation_ref pred,struct l3b_allocation_ref binding,const struct l3b_allocation_ref refs[4],struct l3b_allocation_ref front,struct l3b_allocation_ref entry,struct l3b_allocation_ref successor,struct l3b_allocation_ref counters,struct l3b_allocation_ref adoption){
	struct tuple_domain *d=domain(v,p,b);if(!d || d->operation!=a.operation || b[13].bytes<sizeof(struct l3b_catalogue)+2*sizeof(struct l3b_catalogue_entry))return false;
	struct pair_manifest *m=(void*)(d+1);
	uint64_t token=l3b_instance_claim_location(p,0,13);struct l3b_pool_claim *c=(void*)l3b_pool_claim_record(pool,token);
	if(!c || m->sealed || c->participant || c->operation || c->allocation.identity || c->allocation.location || __atomic_load_n(&pool.blocks[13].claim,__ATOMIC_ACQUIRE))return false;
	a.block=a.cell=13;a.allocation=(struct l3b_allocation_ref){b[13].offset,l3b_allocation_reserve_ids(&v->authority->identity_high_water,1)};if(!a.allocation.identity)return false;
	*c=(struct l3b_pool_claim){a.allocation,a.incarnation,a.operation};if(!l3b_instance_claim_block(v,p,pool,&a))return false;
	struct pair_manifest image={.predecessor=pred,.owned={binding,refs[0],refs[1],refs[2],refs[3],front,entry,a.allocation,successor,counters,adoption}};
	if(!manifest_matches(p,pool,&image,a.incarnation,a.operation))return false;
	if(l3b_test_unsealed)l3b_test_unsealed(13);
	*m=image;__atomic_store_n(&m->sealed,a.operation,__ATOMIC_RELEASE);return true;
}
static void tuple_drop_enrollment(const struct l3b_instance_view *v,uint32_t slot){
	l3b_enrollment_leave(v->slots+slot);
}
static bool record_tuple_adoption(const struct l3b_instance_view *,const struct l3b_instance_profile *,const struct l3b_layout_extent *,uint64_t,uint64_t,struct l3b_allocation_ref);

static bool stage_manifest_pair(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,bool publish,const uint8_t *permits,struct l3b_name names[2]){
	struct tuple_domain *d=domain(v,p,b);if(!d || p->blocks!=14 || d->epoch!=epoch || __atomic_load_n(&d->owner,__ATOMIC_SEQ_CST)!=owner)return false;
	const struct pair_manifest *m=(const void*)(d+1);struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if(__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)!=d->operation || !manifest_matches(p,pool,m,owner,d->operation))return false;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));if(!g)return false;
	// Descriptor guards have been released before the intent CAS. Slot 1 belongs to DP.
	struct l3b_root_guard *guards[]={g,g+2,g+3,g+2};
	struct l3b_catalogue_first_pair w={.owner=owner,.epoch=epoch,.intent={m->predecessor,m->owned[7],d->operation},.catalogue_token=l3b_instance_claim_location(p,0,13),.service=m->owned[1],.vs=m->owned[2],.member_revision=d->operation};
	struct create_registry *r=registry(d,b[12].bytes);
	if(!publish || !r)return !permits && l3b_catalogue_stage_first_pair(v,pool,&w,guards,publish);
	if(!permits)return false;
	for(size_t i=0;i<2;i++){
		const struct l3b_handle *h=l3b_handle_acquire_referenced(pool,g+2,i+2,m->owned[i+1],i?L3B_CATALOGUE_VIRTUAL_SERVICE:L3B_CATALOGUE_SERVICE);
		if(!h)return false;names[i]=h->name;l3b_root_guard_release(g+2);
	}
	uint64_t now;
	if(!monotonic_ms(&now) || !live_grant(r,permits,epoch,owner,L3B_CATALOGUE_SERVICE,names,now) || !live_grant(r,permits+32,epoch,owner,L3B_CATALOGUE_VIRTUAL_SERVICE,names+1,now))return false;
	if(!l3b_catalogue_stage_first_pair(v,pool,&w,guards,false) || !monotonic_ms(&now) || !live_grant(r,permits,epoch,owner,L3B_CATALOGUE_SERVICE,names,now) || !live_grant(r,permits+32,epoch,owner,L3B_CATALOGUE_VIRTUAL_SERVICE,names+1,now) || !l3b_catalogue_mutation_enrolled(v,0,epoch,owner))return false;
	// Record adoption only for an authorized attempt, before the sole root CAS.
	if (!record_tuple_adoption(v,p,b,epoch,owner,m->owned[6])) {
		return false;
	}
	return l3b_root_intent_try_publish(pool,&v->authority->catalogue,g+2,&w.intent,owner,w.catalogue_token);
}
static bool published_descriptors_match(struct l3b_pool_view pool,struct l3b_root_guard *g,const struct pair_manifest *m,struct l3b_allocation_ref *current){
	const struct l3b_handle *service=l3b_handle_acquire_referenced(pool,g+2,2,m->owned[1],L3B_CATALOGUE_SERVICE);
	if(!service)return false;
	struct l3b_descriptor_read sd=l3b_handle_acquire_descriptor(pool,g+2,m->owned[1],g+3);
	struct empty_policy_program service_program={0};
	bool ok=sd.result==L3B_ROOT_ACQUIRED && !memcmp(&sd.ref,m->owned+3,sizeof(sd.ref));
	if(ok)service_program=((const struct prepared_service_descriptor*)sd.header)->program;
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
		struct prepared_vs_descriptor descriptor=*d;
		l3b_root_guard_release(g+2);
		if(ok){
			struct l3b_policy_read policy=l3b_policy_acquire(pool,g+3,vd.ref,descriptor.policy,g+2);
			ok=(policy.state==L3B_POLICY_ABSENT && !service_program.binding.location && !service_program.binding.identity && !service_program.no_match_action && !service_program.counter_words_per_worker) || (policy.state==L3B_POLICY_PRESENT && !memcmp(&service_program.binding,&descriptor.policy,sizeof(descriptor.policy)));
			if(ok && policy.state==L3B_POLICY_PRESENT){struct empty_policy_program compiled;ok=compile_empty_policy(policy.record,policy.extent,descriptor.policy,&compiled) && !memcmp(&compiled,&service_program,sizeof(compiled));}
			l3b_policy_release(&policy);
			if(ok && service_program.counter_words_per_worker){struct l3b_counter_view view;struct prepared_counter_extent *counter=NULL;bool held=l3b_prepared_vs_counter_view(pool,&descriptor,g+2,descriptor.counter_roster.identity+2,&view,&counter);ok=held && view.value_count==service_program.counter_words_per_worker;if(held)l3b_root_guard_release(g+2);}
			if(ok && current)*current=vd.ref;
		}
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
static int publication_adoption(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner){
	struct tuple_domain *d=domain(v,p,b);if(!d || p->blocks!=14 || d->epoch!=epoch)return 3;
	const struct pair_manifest *m=(const void*)(d+1);struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if(!read_published_pair(v,p,b,epoch,owner,m->owned+1))return 3;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	struct l3b_allocation_ref current;
	if(!g || !published_descriptors_match(pool,g,m,&current))return 3;
	uint64_t token=l3b_instance_claim_location(p,0,8);
	const struct l3b_pool_claim *claim=l3b_pool_claim_record(pool,token);
	struct l3b_adoption_extent *adoption=claim?(void*)l3b_pool_claim_payload(pool,pool.blocks+8,token,m->owned[10]):NULL;
	struct l3b_roster_ref roster;
	if(!adoption || b[8].bytes<sizeof(*adoption) || __atomic_load_n(&pool.blocks[8].claim,__ATOMIC_ACQUIRE)!=token || claim->participant!=owner || claim->operation!=d->operation || memcmp(&claim->allocation,m->owned+10,sizeof(claim->allocation)) || adoption->format!=L3B_ADOPTION_FORMAT || memcmp(&adoption->vs,m->owned+2,sizeof(adoption->vs)) || !l3b_read_launch_roster(v,p,b,&roster) || memcmp(&adoption->roster,&roster,sizeof(roster)) || roster.count>(b[8].bytes-sizeof(*adoption))/sizeof(uint64_t))return 3;
	bool pending=false;
	for(uint64_t i=0;i<roster.count;i++){
		uint64_t *receipt=l3b_adoption_receipt(v,p,b,m->owned[2],roster.identity+2+2*i);if(!receipt)return 3;
		uint64_t seen=__atomic_load_n(receipt,__ATOMIC_ACQUIRE);
		if(seen==current.identity)continue;
		if(!seen || (current.identity==m->owned[8].identity && seen==m->owned[4].identity)){pending=true;continue;}
		return 3;
	}
	return pending?2:1;
}
static struct reserved_tuple_entry *tuple_receipt_entry(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,struct l3b_allocation_ref ref){
	struct tuple_domain *d=domain(v,p,b);if(!d || p->blocks!=14 || d->epoch!=epoch)return NULL;
	const struct pair_manifest *m=(const void*)(d+1);struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if(__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)!=d->operation || !manifest_matches(p,pool,m,owner,d->operation) || memcmp(&ref,m->owned+6,sizeof(ref)))return NULL;
	struct reserved_tuple_entry *e=(void*)l3b_pool_claim_payload(pool,pool.blocks+11,l3b_instance_claim_location(p,0,11),ref);
	const uint64_t reserved=UINT64_C(0x5253565455500001),accepted=UINT64_C(0x4143435455500001);
	return e && b[11].bytes>=sizeof(*e) && (e->reserved_format==reserved || e->reserved_format==accepted) && e->epoch==epoch && e->binding.participant==owner && e->binding.operation==d->operation && !memcmp(&e->binding.allocation,m->owned,sizeof(ref)) && !memcmp(&e->service,m->owned+1,sizeof(ref)) && !memcmp(&e->descriptor,m->owned+3,sizeof(ref)) && !memcmp(&e->predecessor,&m->predecessor,sizeof(ref))?e:NULL;
}
static bool record_tuple_adoption(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,struct l3b_allocation_ref ref){
	struct reserved_tuple_entry *e=tuple_receipt_entry(v,p,b,epoch,owner,ref);if(!e)return false;
	uint64_t token=e->allocation.identity,empty=0;
	return token && (__atomic_compare_exchange_n(&e->adopted,&empty,token,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) || empty==token);
}
static int record_tuple_cp_drop(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,uint64_t owner,struct l3b_allocation_ref ref){
	struct reserved_tuple_entry *e=tuple_receipt_entry(v,p,b,epoch,owner,ref);if(!e)return -1;
	uint64_t token=e->allocation.identity,empty=0;
	if(!token || (!__atomic_compare_exchange_n(&e->cp_drop,&empty,token,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) && empty!=token))return -1;
	return __atomic_load_n(&e->adopted,__ATOMIC_ACQUIRE)==token?1:0;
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
		if(candidate->base.header.operation!=d->operation || memcmp(&candidate->base.header.predecessor,&current.ref,sizeof(current.ref)) || candidate->candidate_token!=m->owned[8].identity || memcmp(&candidate->base.handle,&source->base.handle,sizeof(candidate->base.handle)) || memcmp(&candidate->front,&source->front,sizeof(candidate->front)) || memcmp(&candidate->back,&source->back,sizeof(candidate->back)) || memcmp(&candidate->policy,&source->policy,sizeof(candidate->policy)) || memcmp(&candidate->counters,&source->counters,sizeof(candidate->counters)) || candidate->slots!=source->slots || candidate->ceiling!=source->ceiling || memcmp(&candidate->counter_roster,&source->counter_roster,sizeof(candidate->counter_roster))){l3b_root_guard_release(g+3);l3b_root_guard_release(g+2);return -1;}
	}
	l3b_root_guard_release(g+3);
	struct l3b_root_intent intent={current.ref,m->owned[8],d->operation};
	bool published=l3b_root_intent_try_publish(pool,(void*)&handle->descriptor,g+3,&intent,owner,token);
	l3b_root_guard_release(g+2);if(!published)return -1;
	uint64_t zero=0;return __atomic_compare_exchange_n(&inventory->current,&zero,1,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) || zero==1?1:-1;
}
static enum l3b_intent_result manifest_decision(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch){
	struct tuple_domain *d=domain(v,p,b);if(!d || p->blocks!=14 || d->epoch!=epoch)return L3B_INTENT_UNAVAILABLE;
	const struct pair_manifest *m=(const void*)(d+1);const struct l3b_catalogue_mutation *mtn=&v->authority->mutation;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);uint64_t owner=v->slots[0].incarnation;
	if(__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)!=d->operation || mtn->owner!=owner || mtn->intent.operation!=d->operation || memcmp(&m->predecessor,&mtn->intent.predecessor,sizeof(m->predecessor)) || memcmp(&m->owned[7],&mtn->intent.candidate,sizeof(m->owned[7])) || !manifest_matches(p,pool,m,owner,d->operation))return L3B_INTENT_UNAVAILABLE;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));if(!g)return L3B_INTENT_UNAVAILABLE;
	enum l3b_intent_result r=l3b_catalogue_classify_closed(v,epoch,pool,g);if(r==L3B_INTENT_UNAVAILABLE)return r;
	if(b[13].bytes<sizeof(struct l3b_catalogue)+2*sizeof(struct l3b_catalogue_entry))return L3B_INTENT_UNAVAILABLE;
	const struct l3b_catalogue *c=(const void*)l3b_pool_claim_payload(pool,pool.blocks+13,l3b_instance_claim_location(p,0,13),m->owned[7]);
	if(!c || c->descriptor.operation!=d->operation || memcmp(&c->descriptor.predecessor,&m->predecessor,sizeof(m->predecessor)) || c->tag!=L3B_CATALOGUE_TAG || c->count!=2 || c->entries[0].kind!=L3B_CATALOGUE_SERVICE || c->entries[0].member_revision!=d->operation || c->entries[1].kind!=L3B_CATALOGUE_VIRTUAL_SERVICE || c->entries[1].member_revision || memcmp(&c->entries[0].handle,&m->owned[1],sizeof(m->owned[1])) || memcmp(&c->entries[1].handle,&m->owned[2],sizeof(m->owned[2])) || !published_descriptors_match(pool,g,m,NULL))return L3B_INTENT_UNAVAILABLE;
	return r;
}
static bool accept_closed_domain(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,bool fenced_writer){
	if (!l3b_gate_drained(&v->authority->gate,epoch,v->slots,v->slot_count))return false;
	struct tuple_domain *d=domain(v,p,b);const struct l3b_catalogue_mutation *m=&v->authority->mutation;
	if(!d || d->epoch!=epoch || m->epoch!=epoch || (m->phase!=L3B_CATALOGUE_PREPARING && (m->phase!=L3B_CATALOGUE_READY || manifest_decision(v,p,b,epoch)==L3B_INTENT_UNAVAILABLE)) || m->owner!=v->slots[0].incarnation || m->intent.operation!=d->operation || !d->operation || d->allocation.identity==d->operation)return false;
	if(fenced_writer && m->phase!=L3B_CATALOGUE_READY)return false;
	uint64_t offered=fenced_writer?m->owner:d->allocation.identity;
	return __atomic_compare_exchange_n(&d->owner,&offered,d->operation,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) || offered==d->operation;
}

// Only the first private pair is enumerable here. A second member, a detached
// owner or a moved root makes this abort refuse.
static bool settle_offered_abort(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch){
	struct tuple_domain *d=domain(v,p,b);
	if(!d || d->epoch!=epoch || __atomic_load_n(&d->owner,__ATOMIC_SEQ_CST)!=d->operation || v->authority->mutation.intent.operation!=d->operation || (v->authority->mutation.phase!=L3B_CATALOGUE_PREPARING && manifest_decision(v,p,b,epoch)!=L3B_INTENT_NOT_ACCEPTED))return false;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,sizeof(*g),_Alignof(struct l3b_root_guard));
	if(p->blocks==14){const struct pair_manifest *m=(const void*)(d+1);if(__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)!=d->operation || !manifest_matches(p,pool,m,v->slots[0].incarnation,d->operation))return false;
		struct l3b_catalogue_read root=l3b_catalogue_acquire_once(pool,&v->authority->catalogue,g);if(root.result!=L3B_ROOT_ACQUIRED)return false;
		bool unchanged=!memcmp(&root.ref,&m->predecessor,sizeof(root.ref)) && !root.catalogue->count;l3b_root_guard_release(g);if(!unchanged)return false;}
	if (!g || !l3b_catalogue_abort_first_pair_closed(v,epoch,pool,g)) return false;
	uint64_t owner=d->operation;return __atomic_compare_exchange_n(&d->owner,&owner,0,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);
}

static bool settle_accepted(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,bool retire_only){
	if (!l3b_gate_drained(&v->authority->gate,epoch,v->slots,v->slot_count) || p->blocks!=14) return false;
	struct tuple_domain *d=domain(v,p,b);if(!d || d->epoch!=epoch)return false;
	const struct pair_manifest *m=(const void*)(d+1);const struct l3b_catalogue_mutation *mut=&v->authority->mutation;
	uint64_t holder=__atomic_load_n(&d->owner,__ATOMIC_SEQ_CST);
	if ((holder!=d->operation && !(holder==0 && mut->phase==L3B_CATALOGUE_RETIRED)) || mut->epoch!=epoch || mut->owner!=v->slots[0].incarnation || mut->intent.operation!=d->operation || m->sealed!=d->operation || memcmp(&m->predecessor,&mut->intent.predecessor,sizeof(m->predecessor)) || memcmp(m->owned+7,&mut->intent.candidate,sizeof(m->predecessor)))return false;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,b);
	if (!manifest_matches(p,pool,m,mut->owner,d->operation))return false;
	struct l3b_root_guard *g=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,4*sizeof(*g),_Alignof(struct l3b_root_guard));
	size_t guard_count=0;
	const struct l3b_root_guard *roster=l3b_layout_guards(v->layout,&guard_count);
	if(!g || !roster || !l3b_root_guards_clear(roster,guard_count,m->predecessor.location))return false;
	struct l3b_catalogue_read read=l3b_catalogue_acquire_once(pool,&v->authority->catalogue,g);
	if(read.result!=L3B_ROOT_ACQUIRED)return false;
	bool matches=!memcmp(&read.ref,m->owned+7,sizeof(read.ref)) && read.catalogue->count==2 && read.catalogue->entries[0].member_revision==d->operation && !read.catalogue->entries[1].member_revision && !memcmp(&read.catalogue->entries[0].handle,m->owned+1,sizeof(read.ref)) && !memcmp(&read.catalogue->entries[1].handle,m->owned+2,sizeof(read.ref));
	l3b_root_guard_release(g);if(!matches)return false;
	struct l3b_root_guard *guards[]={g,g+2,g+3};struct l3b_allocation_ref current;
	if(!published_descriptors_match(pool,g,m,&current))return false;
	struct reserved_tuple_entry *e=(void*)l3b_pool_claim_payload(pool,pool.blocks+11,l3b_instance_claim_location(p,0,11),m->owned[6]);
	const uint64_t reserved=UINT64_C(0x5253565455500001),accepted=UINT64_C(0x4143435455500001);
	if(!e || b[11].bytes<sizeof(*e) || (e->reserved_format!=reserved && e->reserved_format!=accepted) || (!holder && e->reserved_format!=accepted) || e->epoch!=epoch || e->binding.participant!=mut->owner || e->binding.operation!=d->operation || memcmp(&e->binding.allocation,m->owned,sizeof(read.ref)) || memcmp(&e->service,m->owned+1,sizeof(read.ref)) || memcmp(&e->descriptor,m->owned+3,sizeof(read.ref)) || memcmp(&e->predecessor,&m->predecessor,sizeof(read.ref)))return false;
	struct l3b_allocation_ref descriptors[]={m->owned[3],current};
	const struct l3b_allocation_ref dependencies[]={m->owned[0],m->owned[5],m->owned[6],m->owned[9],m->owned[10],!memcmp(&current,m->owned+4,sizeof(current))?m->owned[8]:m->owned[4]};
	if(e->reserved_format==accepted && mut->phase!=L3B_CATALOGUE_RETIRED)return false;
	if(!l3b_catalogue_retire_empty_dependencies_closed(v,epoch,pool,guards,dependencies,6,descriptors))return false;
	struct create_registry *r=registry(d,b[12].bytes);
	if(r && holder){
		// Complete interrupted post-CAS invalidation before releasing the tuple.
		struct l3b_name names[2];
		for(size_t i=0;i<2;i++){
			const struct l3b_handle *h=l3b_handle_acquire_referenced(pool,g+2,2+i,m->owned[1+i],i?L3B_CATALOGUE_VIRTUAL_SERVICE:L3B_CATALOGUE_SERVICE);
			if(!h)return false;names[i]=h->name;l3b_root_guard_release(g+2);
		}
		invalidate_grants(r,names,names+1);
	}
	if(retire_only)return true;
	if (!holder)return true;
	__atomic_store_n(&e->reserved_format,accepted,__ATOMIC_RELEASE);
	return __atomic_compare_exchange_n(&d->owner,&holder,0,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);
}

static bool settle_publisher_pair(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,const struct l3b_layout_extent *b,uint64_t epoch,bool fenced){
	if(!l3b_gate_drained(&v->authority->gate,epoch,v->slots,v->slot_count))return false;
	struct tuple_domain *d=domain(v,p,b);
	if(!d){
		// No pair was ever published: nothing to settle unless this epoch left
		// an unfinished catalogue operation behind.
		const struct l3b_catalogue_mutation *none=&v->authority->mutation;
		return none->epoch!=epoch || none->phase==L3B_CATALOGUE_RETIRED || none->phase==L3B_CATALOGUE_ABORTED || none->phase==L3B_CATALOGUE_ABORTED_UNSEALED;
	}
	if(p->blocks!=14 || d->epoch!=epoch)return false;
	const struct l3b_catalogue_mutation *mutation=&v->authority->mutation;uint64_t holder=__atomic_load_n(&d->owner,__ATOMIC_SEQ_CST);
	if(!holder && mutation->epoch==epoch && mutation->intent.operation==d->operation && (mutation->phase==L3B_CATALOGUE_RETIRED || mutation->phase==L3B_CATALOGUE_ABORTED || mutation->phase==L3B_CATALOGUE_ABORTED_UNSEALED))return true;
	const struct pair_manifest *m=(const void*)(d+1);uint64_t owner=v->slots[0].incarnation;
	struct reserved_tuple_entry *e=tuple_receipt_entry(v,p,b,epoch,owner,m->owned[6]);if(!e)return false;
	uint64_t token=e->allocation.identity,drop=__atomic_load_n(&e->cp_drop,__ATOMIC_ACQUIRE);
	if(fenced && !drop){uint64_t empty=0;if(__atomic_compare_exchange_n(&e->cp_drop,&empty,token,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST))drop=token;else drop=empty;}
	if(!token || drop!=token || !l3b_launch_roster_drained(v,p,b))return false;
	if(fenced && mutation->intent.operation!=d->operation){
		if(mutation->phase!=L3B_CATALOGUE_PREPARING)return false;
		uint64_t idle=0;if(!__atomic_compare_exchange_n(&d->owner,&idle,owner,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST) && idle!=owner)return false;
		struct l3b_name names[2];
		if(!stage_manifest_pair(v,p,b,epoch,owner,false,NULL,names) || !tuple_transition(d,owner,true)){
			uint64_t held=owner;__atomic_compare_exchange_n(&d->owner,&held,0,false,__ATOMIC_SEQ_CST,__ATOMIC_SEQ_CST);return false;
		}
	}
	enum l3b_intent_result decision=manifest_decision(v,p,b,epoch);if(decision==L3B_INTENT_UNAVAILABLE)return false;
	if(!accept_closed_domain(v,p,b,epoch,fenced) && !(fenced && accept_closed_domain(v,p,b,epoch,false)))return false;
	if(decision==L3B_INTENT_ACCEPTED){if(__atomic_load_n(&e->adopted,__ATOMIC_ACQUIRE)!=token)return false;return settle_accepted(v,p,b,epoch,false);}
	return settle_offered_abort(v,p,b,epoch);
}

// Only the first private pair is enumerable here. A second member, a detached
// descriptor, or an orphan claim needs a different inventory, never an empty one.
static bool first_tuple_inventory(const struct l3b_instance_profile *p,struct l3b_pool_view pool,
    const struct l3b_instance_claim_attempt *a,struct l3b_allocation_ref predecessor,
    struct l3b_allocation_ref binding,const struct l3b_allocation_ref refs[4],
    struct l3b_allocation_ref front,struct l3b_allocation_ref entry,struct l3b_allocation_ref successor,struct l3b_allocation_ref counters,struct l3b_allocation_ref adoption,const struct l3b_root_guard *guards) {
	if (p->participants!=2 || (p->blocks!=13 && p->blocks!=14) || p->claims_per_participant!=p->blocks || p->layout.roster.bytes<4*sizeof(*guards)) return false;
	const struct l3b_allocation_ref expected[12]={predecessor,binding,refs[0],refs[1],refs[2],refs[3],front,[8]=adoption,[9]=successor,[10]=counters,[11]=entry};
	for(size_t i=0;i<12;i++) {
		uint64_t token=l3b_instance_claim_location(p,0,i);
		const struct l3b_pool_claim *c=l3b_pool_claim_record(pool,token);
		if(!c)return false;
		if (!expected[i].identity){
			if(c->participant || c->operation || c->allocation.identity || c->allocation.location)return false;
			// Block 7 has already been validated as the sealed DP roster.
			if(i!=7 && __atomic_load_n(&pool.blocks[i].claim,__ATOMIC_ACQUIRE))return false;
			continue;
		}
		if (__atomic_load_n(&pool.blocks[i].claim,__ATOMIC_ACQUIRE)!=token || c->participant!=a->incarnation ||
		    !c->operation || (i && c->operation!=a->operation) || memcmp(&expected[i],&c->allocation,sizeof(expected[i])))return false;
	}
	// A sampled hazard cannot authorize reclamation. Refuse even a known foreign
	// reader in this preflight; do not clear its guard or release an occurrence.
	for(size_t i=4;i<p->layout.roster.bytes/sizeof(*guards);i++) {
		if(__atomic_load_n(&guards[i].location,__ATOMIC_SEQ_CST)) {
			return false;
		}
	}
	return !__atomic_load_n(&guards[1].location,__ATOMIC_SEQ_CST);
}

static bool tuple_entry(const struct l3b_instance_view *v,const struct l3b_instance_profile *p,
    struct l3b_pool_view pool,struct l3b_instance_claim_attempt a,struct l3b_pool_claim policy,
    struct l3b_allocation_ref predecessor,const struct l3b_allocation_ref refs[4],struct l3b_allocation_ref *entry,bool reserve){
	const size_t i=11;
	if(pool.count<=i || p->claims_per_participant<=i || pool.blocks[i].storage.bytes<sizeof(struct reserved_tuple_entry)) return false;
	uint64_t token=l3b_instance_claim_location(p,a.slot,i);
	struct l3b_pool_claim *c=(void*)l3b_pool_claim_record(pool,token);
	if(!token || !c) return false;
	uint64_t current=__atomic_load_n(&pool.blocks[i].claim,__ATOMIC_ACQUIRE);
	struct reserved_tuple_entry expected={.reserved_format=UINT64_C(0x5253565455500001),.epoch=a.epoch,.binding=policy,.predecessor=predecessor,.service=refs[0],.descriptor=refs[2]};
	if(reserve){
		if(current || c->operation || c->participant || c->allocation.location || c->allocation.identity) return false;
		uint64_t id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!id)return false;
		a.block=a.cell=i;a.allocation=(struct l3b_allocation_ref){pool.blocks[i].storage.offset,id};
		*c=(struct l3b_pool_claim){a.allocation,a.incarnation,a.operation};
		struct reserved_tuple_entry *dst=(void*)l3b_instance_claim_block(v,p,pool,&a);if(!dst)return false;
		expected.allocation.identity=id;*dst=expected;*entry=a.allocation;return true;
	}
	if(current!=token || c->participant!=a.incarnation || c->operation!=a.operation)return false;
	const void *actual=l3b_pool_claim_payload(pool,pool.blocks+i,token,*entry);
	expected.allocation.identity=entry->identity;return actual && !memcmp(actual,&expected,sizeof(expected));
}

// A partial reservation is not evidence of a completed seal or permission to reuse.
static bool seal_slots_free(const struct l3b_instance_profile *p,struct l3b_pool_view pool){
	if(pool.count!=14 || p->claims_per_participant!=14)return false;
	for(size_t i=11;i<=13;i++){
		const struct l3b_pool_claim *cell=l3b_pool_claim_record(pool,l3b_instance_claim_location(p,0,i));
		if(!cell || cell->allocation.identity || cell->allocation.location || cell->participant || cell->operation || __atomic_load_n(&pool.blocks[i].claim,__ATOMIC_ACQUIRE))return false;
	}
	return true;
}

// Private preparation exercise only. The caller holds both the exact policy claim
// and the VS descriptor guard; there is no published worker traffic on this root.
static bool apply_prepared(const struct policy_record *p,const struct empty_policy_program *program,
    struct l3b_pool_view pool,struct prepared_vs_descriptor *d,struct l3b_root_guard *guard,struct prepared_packet *q) {
	struct l3b_counter_view view;
	struct prepared_counter_extent *counter=NULL;
	if ((q->family!=4 && q->family!=6) ||
	    !l3b_prepared_vs_counter_view(pool,d,guard,q->worker,&view,&counter) ||
	    view.value_count!=program->counter_words_per_worker) return false;
	uint64_t *row=view.values;
	q->verdict=ACTION_DENY;
	if(program->counter_words_per_worker==1){row[0]++;l3b_root_guard_release(guard);return true;}
	const struct native_policy_arena *a=(const void*)p;
	uint32_t hit=a->networks.has4 || a->networks.has6 ? acl_match_addresses(&a->networks,q->family==6,q->src,q->dst) : acl_match_l2_rule(&a->compiled.device,0,&a->compiled.rules);
	if(hit==UINT32_MAX){row[0]++;l3b_root_guard_release(guard);return true;}
	if(hit>=a->rule_count){l3b_root_guard_release(guard);return false;}
	const struct acl_target *targets=(const void*)((const uint8_t*)a+a->actions_offset), *t=targets+hit;
	if(t->counter_id!=hit || t->action_count>ACL_MAX_ACTIONS){l3b_root_guard_release(guard);return false;}
	uint64_t idx=0;q->verdict=l3b_policy_run_stateless(t,&idx,row+1+2*(size_t)hit,q->bytes)==ACTION_ALLOW?ACTION_ALLOW:ACTION_DENY;
	l3b_root_guard_release(guard);
	return true;
}

static bool prepared_vs_counter_layout_fits(size_t extent,const struct empty_policy_program *program,
    const struct policy_record *policy,const struct l3b_roster_ref *roster) {
	uint32_t bindings=0;
	if(policy->tag==UINT32_C(0x50544c33)) bindings=((const struct native_policy_arena*)policy)->rule_count;
	if(program->counter_words_per_worker!=1+2*bindings || extent<sizeof(struct prepared_counter_extent))return false;
	size_t available=extent-sizeof(struct prepared_counter_extent);
	if(bindings>available/sizeof(struct l3b_counter_binding))return false;
	available-=bindings*sizeof(struct l3b_counter_binding);
	return program->counter_words_per_worker<=available/sizeof(uint64_t) &&
	       roster->count<=available/sizeof(uint64_t)/program->counter_words_per_worker;
}

// Blocks/cells 0 and 1 are the initial catalogue and policy reservation.
// The remaining four private claims stay held even after a partial failure.
static bool prepare_handles(const struct l3b_instance_view *v,
    const struct l3b_instance_profile *p, const struct l3b_layout_extent *blocks,
    uint32_t slot,uint64_t epoch,uint64_t owner,struct l3b_pool_claim policy,
    struct l3b_allocation_ref predecessor,struct l3b_allocation_ref refs[4],
    const uint8_t *service,size_t ns,const uint8_t *vs,size_t nv,bool check,
    uint32_t slots,uint32_t ceiling,struct l3b_allocation_ref *front,bool verify_front,struct prepared_packet *packet,struct l3b_allocation_ref *successor,struct l3b_allocation_ref *counters,struct l3b_allocation_ref *adoption,const uint8_t *frame,size_t bytes,struct l3b_allocation_ref *entry,bool reserve,bool standalone) {
	const size_t vh=3, vd=5, vf=6;
	if ((p->participants != 1 && p->participants != 2) || slot != 0 || p->blocks < 6 || p->claims_per_participant < 6 ||
	    p->layout.roster.bytes < 3*sizeof(struct l3b_root_guard)) return false;
	struct l3b_name names[2];
	if (!check && (!l3b_name_set(names,service,ns) || !l3b_name_set(names+1,vs,nv))) return false;
	bool outer=entry && !reserve;
	struct tuple_domain *d=outer?domain(v,p,blocks):NULL;
	if (outer && (!d || d->operation!=policy.operation || __atomic_load_n(&d->owner,__ATOMIC_SEQ_CST)!=owner || !l3b_catalogue_mutation_enrolled(v,slot,epoch,owner)))return false;
	struct l3b_enrollment_slot *held=outer?v->slots+slot:l3b_instance_enter(v,slot,epoch,owner);
	if (!held) return false;
	bool ok=false;
	struct l3b_roster_ref roster;
	if (p->participants==2 && !l3b_read_launch_roster(v,p,blocks,&roster)) goto leave;
	struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v->layout,p,blocks);
	const struct l3b_catalogue_mutation *m=&v->authority->mutation;
	uint64_t token=l3b_instance_claim_location(p,slot,1);
	if (!pool.blocks || policy.participant != owner || !policy.operation ||
	    __atomic_load_n(&m->phase,__ATOMIC_SEQ_CST)!=L3B_CATALOGUE_PREPARING ||
	    __atomic_load_n(&m->owner,__ATOMIC_SEQ_CST)!=owner || m->epoch!=epoch ||
	    m->intent.operation!=policy.operation || __atomic_load_n(&pool.blocks[1].claim,__ATOMIC_SEQ_CST)!=token) goto leave;
	const struct l3b_pool_claim *record=l3b_pool_claim_record(pool,token);
	const struct l3b_allocation_header *payload=l3b_pool_claim_payload(pool,pool.blocks+1,token,policy.allocation);
	if (!record || record->participant!=owner || record->operation!=policy.operation || !payload || payload->identity!=policy.allocation.identity) goto leave;
	struct l3b_root_guard *guards=l3b_layout_resolve(v->layout,L3B_LAYOUT_ROSTER,p->layout.roster.offset,
	    (p->participants==2?4:3)*sizeof(*guards),_Alignof(struct l3b_root_guard));
	if (!guards) goto leave;
	struct l3b_catalogue_read root=l3b_catalogue_acquire_once(pool,&v->authority->catalogue,guards);
	if (root.result!=L3B_ROOT_ACQUIRED) goto leave;
	if (root.catalogue->count || root.ref.location!=predecessor.location || root.ref.identity!=predecessor.identity) goto release;
	struct l3b_instance_claim_attempt attempt={.slot=slot,.epoch=epoch,.incarnation=owner,.operation=policy.operation};
	struct empty_policy_program program;
	if (standalone && (!check || packet || entry || blocks[vd].bytes>=sizeof(struct prepared_vs_descriptor))) goto release;
	bool linked=front && !standalone;
	if(linked && p->blocks!=14)goto release;
	if(entry){
		if(!linked || !check || !verify_front || !frame || blocks[1].bytes<sizeof(struct policy_record))goto release;
		const struct policy_record *pr=(const void*)payload;
		if(pr->bytes!=bytes || bytes>blocks[1].bytes-sizeof(*pr))goto release;
		const uint8_t *input=pr->data;
		if(pr->tag==UINT32_C(0x50544c33)){
			const struct native_policy_arena *na=(const void*)payload;
			if(blocks[1].bytes<sizeof(*na) || na->input_offset<sizeof(*na) || na->input_offset>blocks[1].bytes-bytes)goto release;
			input=(const uint8_t*)na+na->input_offset;
		}
		if(memcmp(frame,input,bytes))goto release;
	}
	if (linked && (p->participants!=2 || p->blocks<=10 || blocks[4].bytes<sizeof(struct prepared_service_descriptor) ||
	    blocks[vd].bytes<sizeof(struct prepared_vs_descriptor) ||
	    blocks[8].bytes<sizeof(struct l3b_adoption_extent)+roster.count*sizeof(uint64_t) ||
	    blocks[9].bytes<sizeof(struct prepared_vs_descriptor) ||
	    !compile_empty_policy((const void*)payload,blocks[1].bytes,policy.allocation,&program) ||
	    !prepared_vs_counter_layout_fits(blocks[10].bytes,&program,(const void*)payload,&roster))) goto release;
	size_t aux=p->participants==2?2:1;
	struct l3b_root_guard *work[]={guards+aux,guards+aux+1};
	struct l3b_allocation_ref seen[2];
	if (!check) {
		struct l3b_pool_claim *cells[4];
		void *objects[4];
		for (size_t i=0;i<4;i++) {
			size_t index=i+2;
			cells[i]=(void*)l3b_pool_claim_record(pool,l3b_instance_claim_location(p,slot,index));
			if (blocks[index].bytes<(i<2?sizeof(struct l3b_handle):sizeof(struct l3b_handle_descriptor)) ||
			    __atomic_load_n(&pool.blocks[index].claim,__ATOMIC_SEQ_CST) || !cells[i] ||
			    cells[i]->allocation.location || cells[i]->allocation.identity || cells[i]->operation || cells[i]->participant) goto release;
		}
		uint64_t id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,4);
		if (!id) goto release;
		for (size_t i=0;i<4;i++) {
			size_t index=i+2;
			refs[i]=(struct l3b_allocation_ref){blocks[index].offset,id+i};
			*cells[i]=(struct l3b_pool_claim){refs[i],owner,policy.operation};
			struct l3b_instance_claim_attempt a={.block=index,.cell=index,.slot=slot,.epoch=epoch,.incarnation=owner,.operation=policy.operation,.allocation=refs[i]};
			objects[i]=l3b_instance_claim_block(v,p,pool,&a); if (!objects[i]) goto release;
		}
		struct prepared_counter_extent *counter=NULL;
		if(linked){
			const size_t adoption_index=8;uint64_t adoption_token=l3b_instance_claim_location(p,slot,adoption_index);
			struct l3b_pool_claim *adoption_cell=(void*)l3b_pool_claim_record(pool,adoption_token);
			if(!adoption_cell || __atomic_load_n(&pool.blocks[adoption_index].claim,__ATOMIC_SEQ_CST) || adoption_cell->allocation.location || adoption_cell->allocation.identity || adoption_cell->operation || adoption_cell->participant)goto release;
			uint64_t adoption_id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!adoption_id)goto release;
			*adoption=(struct l3b_allocation_ref){blocks[adoption_index].offset,adoption_id};
			*adoption_cell=(struct l3b_pool_claim){*adoption,owner,policy.operation};
			struct l3b_instance_claim_attempt adoption_attempt={.block=adoption_index,.cell=adoption_index,.slot=slot,.epoch=epoch,.incarnation=owner,.operation=policy.operation,.allocation=*adoption};
			struct l3b_adoption_extent *adoption_extent=(void*)l3b_instance_claim_block(v,p,pool,&adoption_attempt);if(!adoption_extent)goto release;
			adoption_extent->format=L3B_ADOPTION_FORMAT;adoption_extent->roster=roster;adoption_extent->vs=refs[1];
			memset(adoption_extent->receipts,0,roster.count*sizeof(uint64_t));
			const size_t successor_index=9;uint64_t successor_token=l3b_instance_claim_location(p,slot,successor_index);
			struct l3b_pool_claim *successor_cell=(void*)l3b_pool_claim_record(pool,successor_token);
			if(!successor_cell || __atomic_load_n(&pool.blocks[successor_index].claim,__ATOMIC_SEQ_CST) || successor_cell->allocation.location || successor_cell->allocation.identity || successor_cell->operation || successor_cell->participant)goto release;
			uint64_t successor_id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!successor_id)goto release;
			*successor=(struct l3b_allocation_ref){blocks[successor_index].offset,successor_id};
			*successor_cell=(struct l3b_pool_claim){*successor,owner,policy.operation};
			struct l3b_instance_claim_attempt successor_attempt={.block=successor_index,.cell=successor_index,.slot=slot,.epoch=epoch,.incarnation=owner,.operation=policy.operation,.allocation=*successor};
			if(!l3b_instance_claim_block(v,p,pool,&successor_attempt))goto release;
			const size_t index=10;uint64_t token=l3b_instance_claim_location(p,slot,index);
			struct l3b_pool_claim *cell=(void*)l3b_pool_claim_record(pool,token);
			if(!cell || __atomic_load_n(&pool.blocks[index].claim,__ATOMIC_SEQ_CST) || cell->allocation.location || cell->allocation.identity || cell->operation || cell->participant)goto release;
			uint64_t counter_id=l3b_allocation_reserve_ids(&v->authority->identity_high_water,1);if(!counter_id)goto release;
			*counters=(struct l3b_allocation_ref){blocks[index].offset,counter_id};
			*cell=(struct l3b_pool_claim){*counters,owner,policy.operation};
			struct l3b_instance_claim_attempt a={.block=index,.cell=index,.slot=slot,.epoch=epoch,.incarnation=owner,.operation=policy.operation,.allocation=*counters};
			counter=(void*)l3b_instance_claim_block(v,p,pool,&a);if(!counter)goto release;
			counter->format=L3B_COUNTER_EXTENT_FORMAT;counter->accumulation_id=counter_id;counter->vs=refs[1];counter->policy=policy.allocation;counter->roster=roster;
			counter->words_per_worker=program.counter_words_per_worker;
			counter->binding_count=((const struct policy_record*)payload)->tag==UINT32_C(0x50544c33)?((const struct native_policy_arena*)payload)->rule_count:0;
			if(counter->binding_count){
				const struct l3b_policy_tag *tags=l3b_native_policy_tags((const void*)payload);
				for(uint32_t j=0;j<counter->binding_count;j++){
					memcpy(counter->bindings[j].tag,tags[j].value,COUNTER_NAME_LEN);
					counter->bindings[j].counter_id=j;
					counter->bindings[j].generation=counter->accumulation_id;
					counter->bindings[j].offset=1+2*(uint64_t)j;
					counter->bindings[j].size=2;
				}
			}
			memset(l3b_prepared_counter_values(counter),0,roster.count*program.counter_words_per_worker*sizeof(uint64_t));
		}
		for(size_t i=0;i<2;i++) {
			struct l3b_handle *h=objects[i];struct l3b_handle_descriptor *d=objects[2+i];
			h->kind=i?L3B_CATALOGUE_VIRTUAL_SERVICE:L3B_CATALOGUE_SERVICE;h->tag=L3B_HANDLE_TAG;h->name=names[i];
			h->parent=i?refs[0]:(struct l3b_allocation_ref){0};
			d->header.operation=policy.operation;d->header.predecessor=(struct l3b_allocation_ref){0};
			d->tag=L3B_HANDLE_DESCRIPTOR_TAG;d->kind=h->kind;d->handle=refs[i];
			if (i==0 && front) ((struct prepared_service_descriptor*)d)->program=program;
			if (i==1 && front) {
				if (!front_storage(v,p,blocks,pool,attempt,refs[1],slots,ceiling,false,front,vf)) goto release;
				struct prepared_vs_descriptor *vsd=objects[3];
				vsd->front=*front;vsd->policy=policy.allocation;vsd->counters=*counters;vsd->slots=slots;vsd->ceiling=ceiling;
				// The immutable candidate allocation supplies a non-reused, instance-local version.
				vsd->candidate_token=refs[3].identity;
				vsd->counter_roster=roster;
			}
			if (!l3b_root_publish(&h->descriptor,0,refs[2+i].location)) goto release;
		}
	}
	ok=l3b_catalogue_initial_pair_matches(pool,work,refs[0],refs[1],owner,policy.operation,seen) &&
	    seen[0].location==refs[2].location && seen[0].identity==refs[2].identity &&
	    seen[1].location==refs[3].location && seen[1].identity==refs[3].identity;
	if (ok && linked) {
		ok=false;
		if (!l3b_handle_acquire_referenced(pool,work[0],2,refs[0],L3B_CATALOGUE_SERVICE)) goto release;
		struct l3b_descriptor_read svc=l3b_handle_acquire_descriptor(pool,work[0],refs[0],work[1]);
		bool compiled=false;
		if (svc.result==L3B_ROOT_ACQUIRED) {
			const struct prepared_service_descriptor *sd=(const void*)svc.header;
			compiled=svc.block==pool.blocks+4 && !memcmp(&svc.ref,&refs[2],sizeof(svc.ref)) && !memcmp(&sd->program,&program,sizeof(program));
			l3b_root_guard_release(work[1]);
		}
		l3b_root_guard_release(work[0]);
		if (!compiled) goto release;
		if (!l3b_handle_acquire_referenced(pool,work[0],vh,refs[1],L3B_CATALOGUE_VIRTUAL_SERVICE)) goto release;
		struct l3b_descriptor_read read=l3b_handle_acquire_descriptor(pool,work[0],refs[1],work[1]);
		if (read.result==L3B_ROOT_ACQUIRED) {
			const struct prepared_vs_descriptor *d=(const void*)read.header;
			if (read.block==pool.blocks+vd && !memcmp(&read.ref,&refs[3],sizeof(read.ref)) &&
			    !memcmp(&d->counter_roster,&roster,sizeof(roster)) &&
			    d->candidate_token==read.ref.identity && !memcmp(&d->policy,&policy.allocation,sizeof(d->policy)) &&
			    !memcmp(&d->counters,counters,sizeof(*counters)) &&
			    !memcmp(&d->front,front,sizeof(*front)) && d->slots==slots && d->ceiling==ceiling &&
			    prepared_vs_counter_layout_fits(blocks[10].bytes,&program,(const void*)payload,&roster)) {
				struct l3b_allocation_ref retained=d->front;
				ok=front_storage(v,p,blocks,pool,attempt,refs[1],d->slots,d->ceiling,true,&retained,vf);
				// Preparation requires pristine no-match rows; packet accounting accumulates them.
				for (size_t i=0; ok && !packet && i<roster.count; ++i){
					struct l3b_counter_view view;struct prepared_counter_extent *resolved=NULL;
					bool held=l3b_prepared_vs_counter_view(pool,(void*)d,guards+1,roster.identity+2+2*i,&view,&resolved);
					ok=held && view.values[0]==0;
					if (held) {
						l3b_root_guard_release(guards+1);
					}
				}
				if(ok && packet){
					// Transfer the handle scratch cell; the descriptor still has its own guard.
					l3b_root_guard_release(work[0]);
					struct l3b_policy_read pin=l3b_policy_acquire(pool,work[1],read.ref,policy.allocation,work[0]);
					ok=pin.state==L3B_POLICY_PRESENT && apply_prepared(pin.record,&program,pool,(void*)d,guards+1,packet);
					l3b_policy_release(&pin);
				}
				if(ok && entry && reserve && p->blocks==14)
					ok=seal_slots_free(p,pool) && blocks[12].bytes>=sizeof(struct tuple_domain)+sizeof(struct pair_manifest) && blocks[13].bytes>=sizeof(struct l3b_catalogue)+2*sizeof(struct l3b_catalogue_entry) && first_tuple_inventory(p,pool,&attempt,predecessor,policy.allocation,refs,*front,(struct l3b_allocation_ref){0},*successor,*counters,*adoption,guards);
				if(ok && entry)ok=tuple_entry(v,p,pool,attempt,policy,predecessor,refs,entry,reserve);
				if(ok && entry && reserve && p->blocks==14 && l3b_test_unsealed)l3b_test_unsealed(11);
				if(ok && entry && reserve && (p->blocks==13 || p->blocks==14))ok=reserve_domain(v,p,pool,attempt);
				if(ok && entry && reserve && p->blocks==14)ok=seal_pair_manifest(v,p,blocks,pool,attempt,predecessor,policy.allocation,refs,*front,*entry,*successor,*counters,*adoption);
				if(ok && entry && !reserve && p->blocks==14){const struct pair_manifest *m=(const void*)(domain(v,p,blocks)+1);ok=__atomic_load_n(&m->sealed,__ATOMIC_ACQUIRE)==policy.operation && !memcmp(&m->predecessor,&predecessor,sizeof(predecessor)) && manifest_matches(p,pool,m,owner,policy.operation);}
				if(ok && entry && !reserve)ok=first_tuple_inventory(p,pool,&attempt,predecessor,policy.allocation,refs,*front,*entry,*successor,*counters,*adoption,guards);
			}
			l3b_root_guard_release(work[1]);
		}
		l3b_root_guard_release(work[0]);
	} else if (ok && front) ok=!packet && front_storage(v,p,blocks,pool,attempt,refs[1],slots,ceiling,verify_front,front,vf);
release:
	l3b_root_guard_release(guards);
leave:
	if(!outer)l3b_enrollment_leave(held);return ok;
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
	"runtime"
	"sync/atomic"
	"unsafe"
)

type PreparedPair struct {
	reservation PolicyReservation
	predecessor CatalogueHeader
	refs        [4]C.struct_l3b_allocation_ref
}

// PreparePair reserves private typed handles and initial descriptor headers.
// It does not seal the intent or publish a catalogue. Discard on partial failure.
func (m *InstanceParticipant) PreparePair(slot uint32, epoch, owner uint64, r PolicyReservation, root CatalogueHeader, service, vs string) (PreparedPair, error) {
	if len(service) == 0 || len(vs) == 0 || len(service) > 255 || len(vs) > 255 {
		return PreparedPair{}, errors.New("invalid pair name")
	}
	p := PreparedPair{reservation: r, predecessor: root}
	err := m.pair(slot, epoch, owner, &p, service, vs, false)
	if err != nil {
		return PreparedPair{}, err
	}
	return p, nil
}

func (m *InstanceParticipant) CheckPair(slot uint32, epoch, owner uint64, p PreparedPair) error {
	return m.pair(slot, epoch, owner, &p, "", "", true)
}

func (m *InstanceParticipant) pair(slot uint32, epoch, owner uint64, p *PreparedPair, service, vs string, check bool) error {
	return m.pairFront(slot, epoch, owner, p, service, vs, check, nil, false)
}

type SessionFront struct {
	standalone     bool
	successor      C.struct_l3b_allocation_ref
	counters       C.struct_l3b_allocation_ref
	adoption       C.struct_l3b_allocation_ref
	pair           PreparedPair
	ref            C.struct_l3b_allocation_ref
	slots, ceiling uint32
}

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

// PrepareCreate serializes the guarded absence decision with first-pair publication.
const CreateRegistryExtent = C.sizeof_struct_tuple_domain + C.sizeof_struct_pair_manifest + C.sizeof_struct_create_registry
const adoptionReceiptOffset = C.sizeof_struct_l3b_adoption_extent
const linkedConfigExtent = C.CONFIG_EXTENT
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

const createGrantSize = C.sizeof_struct_create_grant
const createGrantEpochOffset = C.create_grant_epoch_offset
const createGrantOwnerOffset = C.create_grant_owner_offset
const createGrantTokenOffset = C.create_grant_token_offset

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

const createGrantOffset = CreateRegistryExtent - C.permit_limit*createGrantSize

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

// PrepareInitialFront installs the private VS descriptor only after its front exists.
func (m *InstanceParticipant) PrepareInitialFront(slot uint32, epoch, owner uint64, r PolicyReservation, root CatalogueHeader, service, vs string, slots, ceiling uint32) (SessionFront, error) {
	f := SessionFront{pair: PreparedPair{reservation: r, predecessor: root}, slots: slots, ceiling: ceiling}
	if err := m.pairFront(slot, epoch, owner, &f.pair, service, vs, false, &f, false); err != nil {
		return SessionFront{}, err
	}
	return f, nil
}

func (m *InstanceParticipant) ReserveSessionFront(slot uint32, epoch, owner uint64, p PreparedPair, slots, ceiling uint32) (SessionFront, error) {
	f := SessionFront{pair: p, slots: slots, ceiling: ceiling, standalone: true}
	if err := m.pairFront(slot, epoch, owner, &p, "", "", true, &f, false); err != nil {
		return SessionFront{}, err
	}
	return f, nil
}

func (m *InstanceParticipant) CheckSessionFront(slot uint32, epoch, owner uint64, f SessionFront) error {
	return m.pairFront(slot, epoch, owner, &f.pair, "", "", true, &f, true)
}

func (m *InstanceParticipant) pairFront(slot uint32, epoch, owner uint64, p *PreparedPair, service, vs string, check bool, front *SessionFront, verify bool, query ...*C.struct_prepared_packet) error {
	return m.checkPreparation(slot, epoch, owner, p, service, vs, check, front, verify, nil, nil, false, query...)
}

type TupleReservation struct {
	state *instanceParticipantState
	ref   C.struct_l3b_allocation_ref
}

var ErrTupleInventoryUnavailable = errors.New("retained tuple inventory unavailable")

var ErrTupleSectionBusy = errors.New("tuple final section held")

// TakeClosedTuple receives the right, not a verdict or permission to reclaim.
func (m *InstanceOwner) TakeClosedTuple(epoch uint64) bool {
	if m.state == nil || !m.state.closing || m.state.file == nil {
		return false
	}
	s := m.state
	v := s.native.view
	p := s.profile
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	return bool(C.accept_closed_domain(&v, &p.native, &p.blocks[0], C.uint64_t(epoch), false))
}

// RecoverFencedPair derives the decision from the sealed backing, never from child output.
func (m *InstanceOwner) RecoverFencedPair(epoch uint64) bool {
	if m.state != nil && len(m.state.profile.blocks) == 14 {
		return false
	}
	return m.recoverFencedPair(epoch, false)
}

func (m *InstanceOwner) recoverFencedPair(epoch uint64, retireOnly bool) bool {
	if !m.FinishFencedClose(epoch) {
		return false
	}
	s := m.state
	v := s.native.view
	p := s.profile
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	if v.authority.mutation.phase == C.L3B_CATALOGUE_RETIRED {
		return m.settleAcceptedTuple(epoch, false)
	}
	decision := C.manifest_decision(&v, &p.native, &p.blocks[0], C.uint64_t(epoch))
	if decision == C.L3B_INTENT_UNAVAILABLE {
		return false
	}
	if !bool(C.accept_closed_domain(&v, &p.native, &p.blocks[0], C.uint64_t(epoch), true)) && !m.TakeClosedTuple(epoch) {
		return false
	}
	if decision == C.L3B_INTENT_ACCEPTED {
		return m.settleAcceptedTuple(epoch, retireOnly)
	}
	return m.settleOfferedAbort(epoch)
}

// SettleAcceptedTuple requires exclusive supervisor ownership of the drained epoch.
func (m *InstanceOwner) SettleAcceptedTuple(epoch uint64) bool {
	if m.state != nil && len(m.state.profile.blocks) == 14 {
		return false
	}
	return m.settleAcceptedTuple(epoch, false)
}

func (m *InstanceOwner) settleAcceptedTuple(epoch uint64, retireOnly bool) bool {
	if m.state == nil || !m.state.closing || m.state.file == nil {
		return false
	}
	s := m.state
	v := s.native.view
	p := s.profile
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	return bool(C.settle_accepted(&v, &p.native, &p.blocks[0], C.uint64_t(epoch), C.bool(retireOnly)))
}

// SettlePublisherPair settles one exact published or never-published tuple.
func (m *InstanceOwner) SettlePublisherPair(epoch uint64, fenced bool) bool {
	if m.state == nil || !m.state.closing || m.state.file == nil {
		return false
	}
	if fenced {
		if !m.FinishFencedClose(epoch) {
			return false
		}
	} else if !m.FinishClose(epoch) {
		return false
	}
	s := m.state
	v := s.native.view
	p := s.profile
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	return bool(C.settle_publisher_pair(
		&v,
		&p.native,
		&p.blocks[0],
		C.uint64_t(epoch),
		C.bool(fenced),
	))
}

func tupleEnter(s *instanceParticipantState, d *C.struct_tuple_domain, slot uint32, epoch, owner uint64) error {
	switch C.tuple_enter(&s.view, d, C.uint32_t(slot), C.uint64_t(epoch), C.uint64_t(owner)) {
	case 1:
		return nil
	case 0:
		return ErrTupleSectionBusy
	default:
		return ErrTupleInventoryUnavailable
	}
}

// Caller owns the closed instance and has ended external rights to the private preparation.
func (m *InstanceOwner) settleOfferedAbort(epoch uint64) bool {
	if m.state == nil || !m.state.closing || m.state.file == nil {
		return false
	}
	s := m.state
	v := s.native.view
	p := s.profile
	var pins runtime.Pinner
	pins.Pin(&v)
	pins.Pin(&p.native)
	pins.Pin(&p.blocks[0])
	defer pins.Unpin()
	return bool(C.settle_offered_abort(&v, &p.native, &p.blocks[0], C.uint64_t(epoch)))
}

// Reserved first-pair entries still retain their preparation right. There is no
// removable state until retirement and fenced settlement are represented.
func (m *InstanceParticipant) TryFinalTupleRelease(slot uint32, epoch, owner uint64, entry TupleReservation) error {
	s := m.state
	if s == nil || entry.ref.identity == 0 {
		return ErrTupleInventoryUnavailable
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.view.layout == nil || s.slot != nil {
		return ErrTupleInventoryUnavailable
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	defer pins.Unpin()
	d := C.domain(&s.view, &s.profile.native, &s.profile.blocks[0])
	if err := tupleEnter(s, d, slot, epoch, owner); err != nil {
		return err
	}
	if !C.tuple_transition(d, C.uint64_t(owner), false) {
		return ErrTupleInventoryUnavailable
	}
	C.tuple_drop_enrollment(&s.view, C.uint32_t(slot))
	return ErrTupleInventoryUnavailable
}

func (m *InstanceParticipant) ReserveTuple(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding) (TupleReservation, error) {
	entry := TupleReservation{state: m.state}
	frame, err := canonicalPolicyFrame(policy)
	if err == nil {
		err = m.checkPreparation(slot, epoch, owner, &f.pair, "", "", true, &f, true, frame, &entry.ref, true)
	}
	return entry, err
}

// RecordTupleCPDrop durably releases the publisher's retained tuple right.
func (m *InstanceParticipant) RecordTupleCPDrop(epoch, owner uint64, entry TupleReservation) (bool, error) {
	s := m.state
	if s == nil || entry.state != s {
		return false, ErrTupleInventoryUnavailable
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.view.layout == nil {
		return false, ErrTupleInventoryUnavailable
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	defer pins.Unpin()
	result := C.record_tuple_cp_drop(
		&s.view,
		&s.profile.native,
		&s.profile.blocks[0],
		C.uint64_t(epoch),
		C.uint64_t(owner),
		entry.ref,
	)
	if result < 0 {
		return false, ErrTupleInventoryUnavailable
	}
	return result == 1, nil
}
func (m *InstanceParticipant) CheckTuple(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation) error {
	return m.withCheckedTuple(slot, epoch, owner, f, policy, entry, nil)
}
func (m *InstanceParticipant) withCheckedTuple(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation, after func()) error {
	return m.finishTuple(slot, epoch, owner, f, policy, entry, false, after, nil)
}

// OfferTupleForAbort leaves a validated private operation exclusively for closed settlement.
func (m *InstanceParticipant) OfferTupleForAbort(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation) error {
	return m.finishTuple(slot, epoch, owner, f, policy, entry, true, nil, nil)
}

// StageFirstPair seals the real candidate and hands the decision to the closed
// owner. Publishing uses the same checked path with the root CAS enabled.
func (m *InstanceParticipant) StageFirstPair(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation, publish bool) error {
	return m.finishTuple(slot, epoch, owner, f, policy, entry, true, nil, nil, publish)
}

func (m *InstanceParticipant) ReadPublishedPair(slot uint32, epoch, owner uint64, f SessionFront) (CatalogueHeader, error) {
	s := m.state
	if s == nil || slot != 0 || f.pair.reservation.state != s {
		return CatalogueHeader{}, ErrTupleInventoryUnavailable
	}
	refs := f.pair.refs
	matches := false
	h, err := m.withCatalogue(slot, epoch, owner, nil, func() {
		matches = bool(C.read_published_pair(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), &refs[0]))
	})
	if err != nil {
		return CatalogueHeader{}, err
	}
	if !matches {
		return CatalogueHeader{}, ErrTupleInventoryUnavailable
	}
	return h, nil
}

// ReadPublicationAdoption reports the exact current worker cohort state.
func (m *InstanceParticipant) ReadPublicationAdoption(slot uint32, epoch, owner uint64, f SessionFront) (pb.Adoption, error) {
	s := m.state
	if s == nil || slot != 0 || f.pair.reservation.state != s {
		return pb.Adoption_ADOPTION_UNAVAILABLE, ErrTupleInventoryUnavailable
	}
	adoption := pb.Adoption_ADOPTION_UNAVAILABLE
	_, err := m.withCatalogue(slot, epoch, owner, nil, func() {
		adoption = pb.Adoption(C.publication_adoption(
			&s.view,
			&s.profile.native,
			&s.profile.blocks[0],
			C.uint64_t(epoch),
			C.uint64_t(owner),
		))
	})
	if err != nil {
		return pb.Adoption_ADOPTION_UNAVAILABLE, err
	}
	return adoption, nil
}

func (m *InstanceParticipant) finishTuple(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation, offer bool, after, transitioned func(), stage ...bool) (result error) {
	return m.finishTuplePermits(slot, epoch, owner, f, policy, entry, offer, after, transitioned, nil, stage...)
}
func (m *InstanceParticipant) PublishPermittedPair(epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation, svc, vs []byte) error {
	var tokens [64]byte
	if len(svc) == 32 {
		copy(tokens[:32], svc)
	}
	if len(vs) == 32 {
		copy(tokens[32:], vs)
	}
	return m.finishTuplePermits(0, epoch, owner, f, policy, entry, true, nil, nil, &tokens, true)
}

// CheckedTuple owns a validated section until one completion consumes it.
//
// Copies share the completion right. The attachment stays locked until completion.
type CheckedTuple struct {
	finish func(bool, func(), func(), *[64]byte, ...bool) error
}

func (m CheckedTuple) Release() error { return m.complete(false, nil, nil, nil) }
func (m CheckedTuple) StageFirstPair(publish bool) error {
	return m.complete(true, nil, nil, nil, publish)
}
func (m CheckedTuple) complete(offer bool, after, transitioned func(), permits *[64]byte, stage ...bool) error {
	if m.finish == nil {
		return ErrTupleInventoryUnavailable
	}
	return m.finish(offer, after, transitioned, permits, stage...)
}

func (m *InstanceParticipant) AcquireCheckedTuple(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation) (CheckedTuple, error) {
	frame, err := canonicalPolicyFrame(policy)
	if err != nil {
		return CheckedTuple{}, err
	}
	s := m.state
	if s == nil || entry.state != s {
		return CheckedTuple{}, ErrTupleInventoryUnavailable
	}
	s.mutex.Lock()
	if s.view.layout == nil || s.slot != nil {
		s.mutex.Unlock()
		return CheckedTuple{}, ErrTupleInventoryUnavailable
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	d := C.domain(&s.view, &s.profile.native, &s.profile.blocks[0])
	if err := tupleEnter(s, d, slot, epoch, owner); err != nil {
		pins.Unpin()
		s.mutex.Unlock()
		return CheckedTuple{}, err
	}
	var consumed atomic.Bool
	checked := CheckedTuple{finish: func(offer bool, after, transitioned func(), permits *[64]byte, stage ...bool) (result error) {
		if !consumed.CompareAndSwap(false, true) {
			return ErrTupleInventoryUnavailable
		}
		defer s.mutex.Unlock()
		defer pins.Unpin()
		obligated := offer
		defer func() {
			if !C.tuple_transition(d, C.uint64_t(owner), C.bool(obligated)) {
				result = ErrTupleInventoryUnavailable
				return
			}
			defer C.tuple_drop_enrollment(&s.view, C.uint32_t(slot))
			if transitioned != nil {
				transitioned()
			}
		}()
		var ptr *C.uint8_t
		if permits != nil {
			pins.Pin(&permits[0])
			ptr = (*C.uint8_t)(&permits[0])
		}
		var names [2]C.struct_l3b_name
		pins.Pin(&names[0])
		if len(stage) > 0 {
			if !offer {
				return ErrTupleInventoryUnavailable
			}
			// Adoption precedes the root CAS, so an accepted pair always has
			// durable CP provenance even if the publisher dies immediately.
			if stage[0] && permits == nil && !bool(C.record_tuple_adoption(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), entry.ref)) {
				return ErrTupleInventoryUnavailable
			}
			if !bool(C.stage_manifest_pair(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint64_t(epoch), C.uint64_t(owner), C.bool(stage[0]), ptr, &names[0])) {
				if permits != nil && s.view.authority.mutation.phase == C.L3B_CATALOGUE_PREPARING {
					obligated = false
					return status.Error(codes.Aborted, "permit did not authorize first pair")
				}
				return ErrTupleInventoryUnavailable
			}
		}
		if after != nil {
			after()
		}
		if permits != nil {
			C.invalidate_grants(C.registry(d, s.profile.blocks[12].bytes), &names[0], &names[1])
		}
		return nil
	}}
	if err := m.checkPreparation(slot, epoch, owner, &f.pair, "", "", true, &f, true, frame, &entry.ref, false); err != nil {
		return CheckedTuple{}, errors.Join(ErrTupleInventoryUnavailable, err, checked.Release())
	}
	return checked, nil
}
func (m *InstanceParticipant) finishTuplePermits(slot uint32, epoch, owner uint64, f SessionFront, policy *pb.PolicyBinding, entry TupleReservation, offer bool, after, transitioned func(), permits *[64]byte, stage ...bool) error {
	checked, err := m.AcquireCheckedTuple(slot, epoch, owner, f, policy, entry)
	if err != nil {
		return err
	}
	defer checked.Release()
	return checked.complete(offer, after, transitioned, permits, stage...)
}
func (m *InstanceParticipant) checkPreparation(slot uint32, epoch, owner uint64, p *PreparedPair, service, vs string, check bool, front *SessionFront, verify bool, frame []byte, entry *C.struct_l3b_allocation_ref, reserve bool, query ...*C.struct_prepared_packet) error {
	s := m.state
	if s == nil || p.reservation.state != s || p.predecessor.attachment != s {
		return errors.New("foreign or missing pair reservation")
	}
	if entry == nil || reserve {
		s.mutex.Lock()
		defer s.mutex.Unlock()
	}
	if s.slot != nil || s.view.layout == nil {
		return errors.New("participant unavailable")
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	defer pins.Unpin()
	refs := p.refs
	var ref C.struct_l3b_allocation_ref
	var ptr *C.struct_l3b_allocation_ref
	var slots, ceiling uint32
	if front != nil {
		ref = front.ref
		ptr = &ref
		slots, ceiling = front.slots, front.ceiling
	}
	var packet *C.struct_prepared_packet
	if len(query) == 1 {
		packet = query[0]
	}
	var counters C.struct_l3b_allocation_ref
	var successor C.struct_l3b_allocation_ref
	var adoption C.struct_l3b_allocation_ref
	if front != nil {
		counters = front.counters
		successor = front.successor
		adoption = front.adoption
	}
	ok := C.prepare_handles(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint32_t(slot), C.uint64_t(epoch), C.uint64_t(owner), p.reservation.claim, C.struct_l3b_allocation_ref{location: C.uint64_t(p.predecessor.Location), identity: C.uint64_t(p.predecessor.Identity)}, &refs[0], (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(service))), C.size_t(len(service)), (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(vs))), C.size_t(len(vs)), C.bool(check), C.uint32_t(slots), C.uint32_t(ceiling), ptr, C.bool(verify), packet, &successor, &counters, &adoption, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(frame))), C.size_t(len(frame)), entry, C.bool(reserve), C.bool(front != nil && front.standalone))
	if !ok {
		return errors.New("prepared pair refused")
	}
	p.refs = refs
	if front != nil {
		front.ref = ref
		if !verify {
			front.successor = successor
			front.counters = counters
			front.adoption = adoption
		}
	}
	return nil
}

func (m *InstanceParticipant) ApplyPreparedPolicy(slot uint32, epoch, owner uint64, f SessionFront, worker, length uint64, family uint8, src, dst [16]byte) (bool, error) {
	q := C.struct_prepared_packet{worker: C.uint64_t(worker), bytes: C.uint64_t(length), family: C.uint8_t(family)}
	for idx := range src {
		q.src[idx] = C.uint8_t(src[idx])
		q.dst[idx] = C.uint8_t(dst[idx])
	}
	err := m.pairFront(slot, epoch, owner, &f.pair, "", "", true, &f, true, &q)
	return err == nil && q.verdict == C.ACTION_ALLOW, err
}
