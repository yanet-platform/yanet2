#pragma once

#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "lib/dataplane/config/plugin_loader.h"

struct dataplane_config;
struct dataplane_device;
struct dataplane_worker;

struct dataplane_instance {
	struct dp_config *dp_config;
	struct cp_config *cp_config;
	uint32_t **device_xstat_map;

	// Assigner of published generations to this instance's workers.
	pthread_t config_assigner_thread;
	// Gates the join: false unless a thread was created and not yet
	// reaped.
	bool config_assigner_started;
};

int
dataplane_instance_config_assigner_start(struct dataplane_instance *instance);

void
dataplane_instance_config_assigner_stop(struct dataplane_instance *instance);

#define DATAPLANE_MAX_INSTANCES 8

// The v2 launch roster of block 7, bound by the v2 path only. A v1 launch
// leaves both fields zero: its workers never see a roster and never end on a
// stop request, which is its original behaviour.
struct l3b_publisher_v2_roster;

struct dataplane {
	struct dataplane_instance instances[DATAPLANE_MAX_INSTANCES];
	uint32_t instance_count;

	struct dataplane_device *devices;
	uint32_t device_count;

	// The flat worker list, in configuration order; each worker owns one
	// or more device-queue assignments.
	struct dataplane_worker *workers;
	uint32_t worker_count;

	struct plugin_registry plugins;

	// Set only by the v2 launch: the worker loops leave on a stop request,
	// and each worker marks its own row in this roster.
	bool stop_on_request;
	struct l3b_publisher_v2_roster *publisher_v2_roster;
	uint32_t publisher_v2_workers;
};

int
dataplane_init(
	struct dataplane *dataplane,
	const char *binary,
	struct dataplane_config *config
);

int
dataplane_start(struct dataplane *dataplane);

int
dataplane_stop(struct dataplane *dataplane);

// Mark this dataplane as a v2 launch whose workers stop on request.
void
dataplane_set_stop_on_request(
	struct dataplane *dataplane, bool stop_on_request
);

// Bind the v2 block-7 roster the workers mark themselves in.
void
dataplane_bind_publisher_v2_roster(
	struct dataplane *dataplane,
	struct l3b_publisher_v2_roster *roster,
	uint32_t workers
);

struct packet_list;

void
dataplane_drop_packets(
	struct dataplane *dataplane, struct packet_list *packets
);
