package dstfixture

/*
#cgo CFLAGS: -I../../../../../../../
#include <stdlib.h>
#include "common/memory.h"
#include "modules/acl/api/unconditional.h"

// The matcher is header-local; the Go call enters only this fixture.
static int64_t match_destination_fixture(bool v6, const uint8_t *src, const uint8_t *dst) {
	struct net4 n4 = {.addr={192,0,2}, .mask={255,255,255}};
	struct net6 n6 = {.addr={0x20,1,0x0d,0xb8}, .mask={255,255,255,255}};
	struct acl_address_rule rules[] = {
		{.dst4={&n4,1}}, {.dst6={&n6,1}}, {.dst4={&n4,1},.dst6={&n6,1}}, {},
	};
	struct block_allocator alloc;
	struct memory_context ctx;
	struct acl_addresses policy = {0};
	size_t size = 8 << 20;
	void *arena = malloc(size);
	if (!arena) return -1;
	block_allocator_init(&alloc);
	block_allocator_put_arena(&alloc, arena, size);
	int64_t result = -1;
	if (!memory_context_init(&ctx,"test",&alloc) && !acl_compile_addresses(&ctx,rules,4,&policy))
		result = acl_match_addresses(&policy,v6,src,dst);
	free(arena);
	return result;
}
*/
import "C"

import (
	"net/netip"
	"runtime"
)

func Match(src, dst netip.Addr) int64 {
	s, d := src.AsSlice(), dst.AsSlice()
	var pins runtime.Pinner
	pins.Pin(&s[0])
	pins.Pin(&d[0])
	defer pins.Unpin()
	return int64(C.match_destination_fixture(C.bool(dst.Is6()), (*C.uint8_t)(&s[0]), (*C.uint8_t)(&d[0])))
}
