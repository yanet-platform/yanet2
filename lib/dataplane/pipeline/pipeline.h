#pragma once

#include <stdint.h>

struct dp_config;
struct dp_worker;
struct packet_front;

struct device_entry_ectx;

// Run the handler of a device entry, then its pipelines, over the front.
void
device_entry_ectx_process(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
);
