// Checks accepted ring selections across grow, shrink and empty updates.
//
// This bounded model uses C atomics, including the variant approximating Go's
// sequentially consistent stores. It does not execute Go or machine code.

#include <assert.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>

#ifndef ENTRY_STORE
#define ENTRY_STORE memory_order_release
#endif
#ifndef ENTRY_LOAD
#define ENTRY_LOAD memory_order_acquire
#endif
#ifndef COUNT_LOAD
#define COUNT_LOAD memory_order_acquire
#endif
#ifndef SEQUENCE_STORE
#define SEQUENCE_STORE memory_order_release
#endif
#ifndef COUNT_STORE
#define COUNT_STORE memory_order_release
#endif

static atomic_uint sequence = 0;
static atomic_uint count = 2;
static atomic_uint entries[3] = {10, 11, 0};

static void
replace(unsigned version, unsigned length, unsigned base) {
	atomic_store_explicit(&sequence, version + 1, SEQUENCE_STORE);
	for (unsigned idx = 0; idx < length; ++idx) {
		atomic_store_explicit(&entries[idx], base + idx, ENTRY_STORE);
	}
	atomic_store_explicit(&count, length, COUNT_STORE);
	atomic_store_explicit(&sequence, version + 2, SEQUENCE_STORE);
}

static void *
writer(void *unused) {
	(void)unused;
	replace(0, 3, 20);
	replace(2, 1, 30);
	replace(4, 0, 0);
	return 0;
}

static int
select_once(void) {
	unsigned first = atomic_load_explicit(&sequence, memory_order_acquire);
	if (first & 1) {
		return 1;
	}
	unsigned length = atomic_load_explicit(&count, COUNT_LOAD);
	assert(length <= 3);
	unsigned candidate =
		length ? atomic_load_explicit(&entries[5 % length], ENTRY_LOAD)
		       : 0;
	unsigned second = atomic_load_explicit(&sequence, memory_order_acquire);
	if (first != second) {
		return 1;
	}
	switch (first) {
	case 0:
		assert(length == 2 && candidate == 11);
		break;
	case 2:
		assert(length == 3 && candidate == 22);
		break;
	case 4:
		assert(length == 1 && candidate == 30);
		break;
	case 6:
		assert(length == 0);
		break;
	default:
		assert(0);
	}
	return 0;
}

static void *
reader(void *unused) {
	(void)unused;
	select_once();
	return 0;
}

int
main(void) {
	pthread_t writer_thread, reader_thread;
	pthread_create(&writer_thread, 0, writer, 0);
	pthread_create(&reader_thread, 0, reader, 0);
	pthread_join(writer_thread, 0);
	pthread_join(reader_thread, 0);
	assert(select_once() == 0);
	return 0;
}
