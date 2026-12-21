#pragma once

#define DEVICE_TYPE_LEN 80

struct packet_front;
struct device_ectx;
struct dp_worker;
struct dp_config;
struct cp_device;

typedef void (*device_handler)(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
);

// The first context acquires the item. The last releases it after its
// context cleanup, including during refusal and shutdown.
//
// A commit returns zero or a negative errno and cleans up its own failure.
// Item state must be independent of the generation and worker. Hooks run
// on the dataplane side and must never acquire the configuration lock.
typedef int (*device_commit_handler)(struct dp_config *, struct cp_device *);
typedef void (*device_release_handler)(struct dp_config *, struct cp_device *);

// Each successful context commit is paired with cleanup before the item
// reference is dropped. A failing hook cleans up its own partial work.
typedef int (*device_commit_ectx_handler)(struct device_ectx *, struct cp_device *);
typedef void (*device_release_ectx_handler)(struct device_ectx *, struct cp_device *);

struct device {
	char name[DEVICE_TYPE_LEN];
	device_handler input_handler;
	device_handler output_handler;
	device_commit_handler commit_handler;
	device_release_handler release_handler;
	device_commit_ectx_handler commit_ectx_handler;
	device_release_ectx_handler release_ectx_handler;
};

typedef struct device *(*device_load_handler)();
