#include "cp_device.h"

#include "common/container_of.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/dataplane/config/zone.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/controlplane/config/zone.h"

#include <errno.h>
#include <stdlib.h>

int
cp_device_config_init(
	struct cp_device_config *cp_device_config,
	const char *type,
	const char *name,
	uint64_t input_pipeline_count,
	uint64_t output_pipeline_count,
	yanet_error **err
) {
	memset(cp_device_config, 0, sizeof(struct cp_device_config));
	strtcpy(cp_device_config->type, type, sizeof(cp_device_config->type));
	strtcpy(cp_device_config->name, name, CP_DEVICE_NAME_LEN);
	cp_device_config->input_pipelines = (struct cp_device_entry_config *)
		malloc(sizeof(struct cp_device_entry_config) +
		       sizeof(struct cp_pipeline_weight_config) *
			       input_pipeline_count);
	if (cp_device_config->input_pipelines == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for input pipelines of "
			"device '%s'",
			name
		);
		goto error;
	}
	memset(cp_device_config->input_pipelines,
	       0,
	       sizeof(struct cp_device_entry_config) +
		       sizeof(struct cp_pipeline_weight_config) *
			       input_pipeline_count);
	cp_device_config->input_pipelines->count = input_pipeline_count;

	cp_device_config->output_pipelines = (struct cp_device_entry_config *)
		malloc(sizeof(struct cp_device_entry_config) +
		       sizeof(struct cp_pipeline_weight_config) *
			       output_pipeline_count);
	if (cp_device_config->output_pipelines == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for output pipelines of "
			"device '%s'",
			name
		);
		goto error_output;
	}
	memset(cp_device_config->output_pipelines,
	       0,
	       sizeof(struct cp_device_entry_config) +
		       sizeof(struct cp_pipeline_weight_config) *
			       output_pipeline_count);
	cp_device_config->output_pipelines->count = output_pipeline_count;

	return 0;

error_output:
	free(cp_device_config->input_pipelines);

error:
	return -1;
}

void
cp_device_config_fini(struct cp_device_config *config) {
	free(config->output_pipelines);
	free(config->input_pipelines);
	config->output_pipelines = NULL;
	config->input_pipelines = NULL;
}

static inline uint64_t
cp_device_entry_alloc_size(uint64_t pipeline_count) {
	return sizeof(struct cp_device_entry) +
	       sizeof(struct cp_device_pipeline) * pipeline_count;
}

static struct cp_device_entry *
cp_device_entry_new(
	struct memory_context *memory_context,
	struct cp_device_entry_config *cp_device_entry_config,
	yanet_error **err
) {
	uint64_t alloc_size =
		cp_device_entry_alloc_size(cp_device_entry_config->count);
	struct cp_device_entry *cp_device_entry = (struct cp_device_entry *)
		memory_balloc(memory_context, alloc_size);
	if (cp_device_entry == NULL) {
		yanet_error_add(
			err, "failed to allocate memory for device entry"
		);
		return NULL;
	}
	memset(cp_device_entry, 0, alloc_size);
	cp_device_entry->pipeline_count = cp_device_entry_config->count;
	for (uint64_t idx = 0; idx < cp_device_entry_config->count; ++idx) {
		struct cp_device_pipeline *cp_device_pipeline =
			cp_device_entry->pipelines + idx;
		struct cp_pipeline_weight_config *cp_device_pipeline_config =
			cp_device_entry_config->pipelines + idx;
		strtcpy(cp_device_pipeline->name,
			cp_device_pipeline_config->name,
			CP_PIPELINE_NAME_LEN);
		cp_device_pipeline->weight = cp_device_pipeline_config->weight;
	}

	return cp_device_entry;
}

struct cp_device *
cp_device_new(struct memory_context *mctx) {
	struct cp_device *self = (struct cp_device *)memory_balloc(
		mctx, sizeof(struct cp_device)
	);
	if (self == NULL) {
		return NULL;
	}

	memset(self, 0, sizeof(struct cp_device));

	return self;
}

int
cp_device_init(
	struct cp_device *self,
	struct agent *agent,
	const struct cp_device_config *cfg,
	yanet_error **err
) {
	struct dp_config *dp_config = ADDR_OF(&agent->dp_config);

	if (dp_config_lookup_device(
		    dp_config, cfg->type, &self->dp_device_idx
	    )) {
		yanet_error_add(
			err,
			"device type '%s' not found in dataplane config",
			cfg->type
		);
		goto err_out;
	}
	strtcpy(self->type, cfg->type, sizeof(self->type));
	strtcpy(self->name, cfg->name, sizeof(self->name));

	cp_entity_init(&self->entity, agent, cfg->name);

	struct memory_context *memory_context = &self->entity.memory_context;

	struct cp_device_entry *input =
		cp_device_entry_new(memory_context, cfg->input_pipelines, err);
	if (input == NULL) {
		yanet_error_add(
			err,
			"failed to create input pipelines for device '%s'",
			cfg->name
		);
		goto err_out;
	}
	SET_OFFSET_OF(&self->input_pipelines, input);

	struct cp_device_entry *output =
		cp_device_entry_new(memory_context, cfg->output_pipelines, err);
	if (output == NULL) {
		yanet_error_add(
			err,
			"failed to create output pipelines for device '%s'",
			cfg->name
		);
		goto err_out;
	}
	SET_OFFSET_OF(&self->output_pipelines, output);

	if (counter_registry_init(&self->counter_registry, memory_context)) {
		yanet_error_add(
			err,
			"failed to initialize counter registry for device '%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_rx = counter_registry_register(
		&self->counter_registry, "input_rx", 2, err
	);
	if (input->counter_packet_rx == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_rx' counter for device '%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_entry = counter_registry_register(
		&self->counter_registry, "input_entry", 2, err
	);
	if (input->counter_packet_entry == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_entry' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_tx = counter_registry_register(
		&self->counter_registry, "input_tx", 2, err
	);
	if (input->counter_packet_tx == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_tx' counter for device '%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_drop = counter_registry_register(
		&self->counter_registry, "input_drop", 2, err
	);
	if (input->counter_packet_drop == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_drop' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_recirc_drop = counter_registry_register(
		&self->counter_registry, "input_recirc_drop", 2, err
	);
	if (input->counter_packet_recirc_drop == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_recirc_drop' counter for "
			"device '%s'",
			cfg->name
		);
		goto err_out;
	}

	input->counter_packet_reschedule = counter_registry_register(
		&self->counter_registry, "input_reschedule", 2, err
	);
	if (input->counter_packet_reschedule == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_reschedule' counter for "
			"device '%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_rx = counter_registry_register(
		&self->counter_registry, "output_rx", 2, err
	);
	if (output->counter_packet_rx == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_rx' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_entry = counter_registry_register(
		&self->counter_registry, "output_entry", 2, err
	);
	if (output->counter_packet_entry == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_entry' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_tx = counter_registry_register(
		&self->counter_registry, "output_tx", 2, err
	);
	if (output->counter_packet_tx == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_tx' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_drop = counter_registry_register(
		&self->counter_registry, "output_drop", 2, err
	);
	if (output->counter_packet_drop == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_drop' counter for device "
			"'%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_recirc_drop = counter_registry_register(
		&self->counter_registry, "output_recirc_drop", 2, err
	);
	if (output->counter_packet_recirc_drop == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_recirc_drop' counter for "
			"device '%s'",
			cfg->name
		);
		goto err_out;
	}

	output->counter_packet_reschedule = counter_registry_register(
		&self->counter_registry, "output_reschedule", 2, err
	);
	if (output->counter_packet_reschedule == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_reschedule' counter for "
			"device '%s'",
			cfg->name
		);
		goto err_out;
	}
	if (counter_registry_register(
		    &self->counter_registry, "input_cycles", 2, err
	    ) == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'input_cycles' counter for device"
		);
		goto err_out;
	}
	if (counter_registry_register(
		    &self->counter_registry, "output_cycles", 2, err
	    ) == COUNTER_INVALID) {
		yanet_error_add(
			err,
			"failed to register 'output_cycles' counter for device"
		);
		goto err_out;
	}

	return 0;

err_out:
	cp_device_fini(self);
	return -1;
}

static void
cp_device_entry_free(
	struct memory_context *memory_context,
	struct cp_device_entry *cp_device_entry
) {
	if (cp_device_entry == NULL) {
		return;
	}
	memory_bfree(
		memory_context,
		cp_device_entry,
		cp_device_entry_alloc_size(cp_device_entry->pipeline_count)
	);
}

void
cp_device_fini(struct cp_device *self) {
	struct memory_context *memory_context = &self->entity.memory_context;

	// Release the device's counter table.
	counter_registry_fini(&self->counter_registry);

	cp_device_entry_free(memory_context, ADDR_OF(&self->output_pipelines));
	SET_OFFSET_OF(&self->output_pipelines, NULL);

	cp_device_entry_free(memory_context, ADDR_OF(&self->input_pipelines));
	SET_OFFSET_OF(&self->input_pipelines, NULL);

	cp_entity_fini(&self->entity);
}

// The key a device is looked up by: its type and name cut to their
// fields, the form a stored device keeps them in.
struct cp_device_cmp_data {
	char type[CP_DEVICE_TYPE_LEN];
	char name[CP_DEVICE_NAME_LEN];
};

static struct cp_device_cmp_data
cp_device_cmp_data_init(const char *type, const char *name) {
	struct cp_device_cmp_data cmp_data;
	strtcpy(cmp_data.type, type, sizeof(cmp_data.type));
	strtcpy(cmp_data.name, name, sizeof(cmp_data.name));
	return cmp_data;
}

static int
cp_device_registry_item_cmp(
	const struct registry_item *item, const void *data
) {
	const struct cp_device *device =
		container_of(item, struct cp_device, entity);
	const struct cp_device_cmp_data *cmp_data =
		(const struct cp_device_cmp_data *)data;

	int cmp = strncmp(device->name, cmp_data->name, sizeof(device->name));
	if (cmp) {
		return cmp;
	}

	return strncmp(device->type, cmp_data->type, sizeof(device->type));
}

static uint64_t
cp_device_registry_key_hash(const void *data) {
	const struct cp_device_cmp_data *cmp_data =
		(const struct cp_device_cmp_data *)data;

	return registry_hash_name_pair(
		cmp_data->name,
		CP_DEVICE_NAME_LEN,
		cmp_data->type,
		CP_DEVICE_TYPE_LEN
	);
}

static uint64_t
cp_device_registry_item_hash(const struct registry_item *item) {
	const struct cp_device *device =
		container_of(item, struct cp_device, entity);

	return registry_hash_name_pair(
		device->name,
		sizeof(device->name),
		device->type,
		sizeof(device->type)
	);
}

// Name-only comparison backing delete, whose key is the name alone.
static int
cp_device_registry_name_cmp(
	const struct registry_item *item, const void *data
) {
	const struct cp_device *device =
		container_of(item, struct cp_device, entity);

	return strncmp(device->name, (const char *)data, CP_DEVICE_NAME_LEN);
}

// Verifies that the six counters of an entry of a device stand in a row
// in the registry.
//
// Each stands one counter behind the one before it in their pool, as the
// execution context of the entry reaches all of them from the first; the
// storage keeps the two rows of a device on one page. A
// name a link carried keeps the slot it had and a new one takes a slot
// of its own, so a counter registered under another name by the device
// this one replaces leaves them apart.
static int
cp_device_entry_counters_stand_in_a_row(
	const struct counter_registry *registry,
	const struct cp_device_entry *entry
) {
	const uint64_t counters[] = {
		entry->counter_packet_rx,
		entry->counter_packet_entry,
		entry->counter_packet_tx,
		entry->counter_packet_drop,
		entry->counter_packet_recirc_drop,
		entry->counter_packet_reschedule,
	};

	const struct counter *first =
		counter_registry_get(registry, counters[0]);
	for (uint64_t idx = 1; idx < sizeof(counters) / sizeof(counters[0]);
	     ++idx) {
		const struct counter *counter =
			counter_registry_get(registry, counters[idx]);
		if (counter->size != first->size ||
		    counter->offset !=
			    first->offset +
				    idx * first->size * sizeof(uint64_t)) {
			return -1;
		}
	}

	return 0;
}

// Counter continuity of a device upsert: the device's counters continue
// from the displaced device's, and those of each entry stand in a row.
static int
cp_device_link_counters(
	struct cp_device *new_device,
	struct cp_device *old_device,
	yanet_error **err
) {

	if (counter_registry_link(
		    &new_device->counter_registry,
		    (old_device != NULL) ? &old_device->counter_registry : NULL,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to link counter registry for device '%s'",
			new_device->name
		);
		return -1;
	}

	const struct cp_device_entry *entries[] = {
		ADDR_OF(&new_device->input_pipelines),
		ADDR_OF(&new_device->output_pipelines),
	};
	const char *const directions[] = {"input", "output"};
	for (uint64_t idx = 0; idx < sizeof(entries) / sizeof(entries[0]);
	     ++idx) {
		if (entries[idx] != NULL &&
		    cp_device_entry_counters_stand_in_a_row(
			    &new_device->counter_registry, entries[idx]
		    )) {
			yanet_error_add(
				err,
				"the counters of the %s entry of device "
				"'%s' stand apart",
				directions[idx],
				new_device->name
			);
			return -1;
		}
	}

	return 0;
}

static const struct registry_keys cp_device_registry_keys = {
	.cmp = cp_device_registry_item_cmp,
	.key_hash = cp_device_registry_key_hash,
	.item_hash = cp_device_registry_item_hash,
};
int
cp_device_registry_init(
	struct memory_context *memory_context,
	struct cp_config *owner,
	struct cp_device_registry *new_device_registry,
	yanet_error **err
) {
	if (cp_entity_registry_init(
		    memory_context, owner, &new_device_registry->entity_registry
	    )) {
		yanet_error_add(err, "failed to initialize device registry");
		return -1;
	}

	return 0;
}

int
cp_device_registry_copy(
	struct memory_context *memory_context,
	struct cp_device_registry *new_device_registry,
	struct cp_device_registry *old_device_registry,
	yanet_error **err
) {
	if (cp_entity_registry_copy(
		    memory_context,
		    &cp_device_registry_keys,
		    &new_device_registry->entity_registry,
		    &old_device_registry->entity_registry
	    )) {
		yanet_error_add(err, "failed to copy device registry");
		return -1;
	}

	return 0;
}

int
cp_device_try_destroy(struct cp_device *self, yanet_error **err) {
	// The refusal message reads entry snapshots of the identity, not
	// the item: after the gate a final generation release may free the
	// arena the item lives in.
	char type[CP_DEVICE_TYPE_LEN];
	char name[CP_DEVICE_NAME_LEN];
	strtcpy(type, self->type, sizeof(type));
	strtcpy(name, self->name, sizeof(name));

	if (cp_entity_try_destroy(&self->entity)) {
		// errno is set last, right before the return, so the error
		// formatting above cannot clobber what the caller reads.
		yanet_error_add_kind(
			err,
			YANET_ERROR_BUSY,
			"device '%s:%s' is still referenced by a live "
			"generation",
			type,
			name
		);
		errno = EAGAIN;
		return -1;
	}

	return 0;
}

void
cp_device_registry_fini(struct cp_device_registry *device_registry) {
	cp_entity_registry_fini(&device_registry->entity_registry);
}

struct cp_device *
cp_device_registry_get(
	struct cp_device_registry *device_registry, uint64_t index
) {
	struct registry_item *item =
		registry_get(&device_registry->entity_registry.registry, index);
	if (item == NULL) {
		return NULL;
	}
	return container_of(item, struct cp_device, entity);
}

struct cp_device *
cp_device_registry_lookup(
	struct cp_device_registry *device_registry,
	const char *type,
	const char *name
) {
	struct cp_device_cmp_data cmp_data =
		cp_device_cmp_data_init(type, name);
	uint64_t index;
	if (registry_lookup(
		    &device_registry->entity_registry.registry,
		    &cp_device_registry_keys,
		    cp_device_registry_item_cmp,
		    &cmp_data,
		    &index
	    )) {
		return NULL;
	}

	return container_of(
		registry_get(&device_registry->entity_registry.registry, index),
		struct cp_device,
		entity
	);
}

int
cp_device_registry_upsert(
	struct cp_device_registry *device_registry,
	const char *type,
	const char *name,
	struct cp_device *new_device,
	yanet_error **err
) {
	struct cp_device_cmp_data cmp_data =
		cp_device_cmp_data_init(type, name);

	struct cp_device *old_device =
		cp_device_registry_lookup(device_registry, type, name);

	if (cp_device_link_counters(new_device, old_device, err)) {
		return -1;
	}

	if (cp_entity_registry_replace(
		    &device_registry->entity_registry,
		    &cp_device_registry_keys,
		    cp_device_registry_item_cmp,
		    &cmp_data,
		    &new_device->entity.config_item
	    )) {
		yanet_error_add(err, "failed to replace device in registry");
		return -1;
	}

	return 0;
}

int
cp_device_registry_delete(
	struct cp_device_registry *device_registry, const char *name
) {
	// A device stores its name cut to its field, so the lookup matches
	// the name cut the same way.
	char key[CP_DEVICE_NAME_LEN];
	strtcpy(key, name, sizeof(key));

	return cp_entity_registry_replace(
		&device_registry->entity_registry,
		&cp_device_registry_keys,
		cp_device_registry_name_cmp,
		key,
		NULL
	);
}
