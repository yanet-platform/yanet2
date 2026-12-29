#include "dataplane.h"
#include "config.h"

#include <stdio.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/vxlan_process.h"
#include "lib/dataplane/pipeline/econtext.h"

static void
vxlan_input_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct cp_device_vxlan *config = container_of(
		ADDR_OF(&device_ectx->cp_device),
		struct cp_device_vxlan,
		cp_device
	);

	vxlan_decap(&config->tunnel, packet_front);
}
static void
vxlan_output_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct cp_device_vxlan *config = container_of(
		ADDR_OF(&device_ectx->cp_device),
		struct cp_device_vxlan,
		cp_device
	);

	vxlan_encap(&config->tunnel, packet_front);
}
struct device_vxlan {
	struct device device;
};

struct device *
new_device_vxlan() {
	struct device_vxlan *device_vxlan =
		(struct device_vxlan *)calloc(1, sizeof(struct device_vxlan));

	if (device_vxlan == NULL) {
		return NULL;
	}

	snprintf(
		device_vxlan->device.name,
		sizeof(device_vxlan->device.name),
		"%s",
		"vxlan"
	);
	device_vxlan->device.input_handler = vxlan_input_handle;
	device_vxlan->device.output_handler = vxlan_output_handle;

	return &device_vxlan->device;
}
