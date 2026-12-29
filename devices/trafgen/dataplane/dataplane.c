#include "dataplane.h"
#include "config.h"

#include <stdio.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/trafgen_process.h"
#include "lib/dataplane/pipeline/econtext.h"

struct device_trafgen {
	struct device device;
};

static void
trafgen_input_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	struct cp_device_trafgen *config = container_of(
		device_ectx->abs_cp_device, struct cp_device_trafgen, cp_device
	);

	trafgen_run(
		dp_worker,
		&config->replay,
		packet_front,
		device_ectx->abs_config_gen_ectx,
		device_ectx_current_entry(device_ectx)
	);
}
// Pass packets routed to this device for transmission straight through.
//
// A generator has no real TX queue, so the output path simply forwards anything
// a pipeline scheduled onto it without modification.
static void
trafgen_output_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	(void)device_ectx;

	packet_front_pass(packet_front);
}

struct device *
new_device_trafgen() {
	struct device_trafgen *device = (struct device_trafgen *)calloc(
		1, sizeof(struct device_trafgen)
	);

	if (device == NULL) {
		return NULL;
	}

	snprintf(
		device->device.name,
		sizeof(device->device.name),
		"%s",
		"trafgen"
	);
	device->device.input_handler = trafgen_input_handle;
	device->device.output_handler = trafgen_output_handle;

	return &device->device;
}
