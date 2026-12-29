#include "config.h"

#include "lib/dataplane/packet/vlan_rewrite.h"

#include "common/container_of.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"

#include "lib/dataplane/device/device.h"

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "lib/dataplane/pipeline/pipeline.h"

static void
vlan_input_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	(void)device_ectx;

	packet_front_pass(packet_front);
}

static void
vlan_output_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct cp_device *cp_device = device_ectx->abs_cp_device;
	struct cp_device_vlan *cp_device_vlan =
		container_of(cp_device, struct cp_device_vlan, cp_device);
	vlan_rewrite(packet_front, cp_device_vlan->vlan);
}

struct device_vlan {
	struct device device;
};

struct device *
new_device_vlan() {
	struct device_vlan *device_vlan =
		(struct device_vlan *)calloc(1, sizeof(struct device_vlan));

	if (device_vlan == NULL) {
		return NULL;
	}

	snprintf(
		device_vlan->device.name,
		sizeof(device_vlan->device.name),
		"%s",
		"vlan"
	);
	device_vlan->device.input_handler = vlan_input_handle;
	device_vlan->device.output_handler = vlan_output_handle;

	return &device_vlan->device;
}
