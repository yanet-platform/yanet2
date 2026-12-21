#include "dataplane.h"

#include "config.h"
#include "lib/logging/log.h"
#include "numa.h"

#include <stdbool.h>
#include <stdint.h>
#include <string.h>

#include <dlfcn.h>
#include <pthread.h>

#include <rte_ethdev.h>
#include <rte_ether.h>

#include "dpdk.h"

#include "common/data_pipe.h"
#include "common/strutils.h"

#include "common/hugepages.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"

#include "dataplane/device.h"
#include "dataplane/worker.h"

#include "lib/dataplane/config/agent.h"
#include "lib/dataplane/config/bootstrap.h"
#include "lib/dataplane/config/counter_storage.h"
#include "lib/dataplane/config/module_loader.h"
#include "lib/dataplane/config/object_loader.h"
#include "lib/dataplane/config/plugin_loader.h"
#include "lib/dataplane/config/topology.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/logging/log.h"

#include <unistd.h>

#include <fcntl.h>
#include <sys/mman.h>

#define DEFAULT_NET_RING_LEN 1024

// Number of dropped mbufs staged before a bulk release; matches the batch
// size the DPDK bulk free keeps per mempool internally, so a full stage
// drains as a single mempool put.
#define DROPPED_MBUF_CHUNK 64

static int
dataplane_worker_connect(
	struct dataplane *dataplane,
	struct dataplane_worker *wrk_tx,
	struct worker_tx_connection *tx_conn,
	struct dataplane_worker *wrk_rx,
	uint16_t rx_port_id,
	uint16_t rx_queue_id
) {
	(void)dataplane;
	(void)wrk_tx;

	if (!(tx_conn->count & (tx_conn->count + 1))) {
		struct worker_tx_pipe *pipes = (struct worker_tx_pipe *)realloc(
			tx_conn->pipes,
			sizeof(struct worker_tx_pipe) * 2 * (tx_conn->count + 1)
		);
		if (pipes == NULL) {
			return -1;
		}
		tx_conn->pipes = pipes;
	}

	if (!(wrk_rx->write_ctx.rx_pipe_count &
	      (wrk_rx->write_ctx.rx_pipe_count + 1))) {
		struct worker_rx_pipe *pipes = (struct worker_rx_pipe *)realloc(
			wrk_rx->write_ctx.rx_pipes,
			sizeof(struct worker_rx_pipe) * 2 *
				(wrk_rx->write_ctx.rx_pipe_count + 1)
		);
		if (pipes == NULL) {
			return -1;
		}
		wrk_rx->write_ctx.rx_pipes = pipes;
	}

	struct worker_tx_pipe *tx_pipe = tx_conn->pipes + tx_conn->count;
	if (worker_tx_pipe_init(tx_pipe)) {
		return -1;
	}

	++tx_conn->count;

	struct worker_rx_pipe *rx_pipe =
		wrk_rx->write_ctx.rx_pipes + wrk_rx->write_ctx.rx_pipe_count;
	// Copied by value: the producer may realloc its pipes array on a
	// later connection, and the consumer's copy stays valid regardless.
	rx_pipe->pipe = tx_pipe->pipe;
	rx_pipe->port_id = rx_port_id;
	rx_pipe->queue_id = rx_queue_id;
	++wrk_rx->write_ctx.rx_pipe_count;

	return 0;
}

// One (worker, assignment) pair referencing a device, used to wire the
// connection mesh over the flat worker list.
struct device_assignment_ref {
	struct dataplane_worker *worker;
	struct worker_assignment *assignment;
};

// Collect the assignments polling one device, in worker and assignment
// order.
//
// The caller owns the returned array and frees it once the connections
// are wired. An empty result means the device has no queue assigned to
// any worker, which the caller rejects.
static int
collect_device_assignments(
	struct dataplane *dataplane,
	uint32_t device_id,
	struct device_assignment_ref **refs_out,
	uint32_t *count_out
) {
	uint32_t count = 0;
	for (uint32_t wrk_idx = 0; wrk_idx < dataplane->worker_count;
	     ++wrk_idx) {
		struct dataplane_worker *worker = dataplane->workers + wrk_idx;
		for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
		     ++asgn_idx) {
			if (worker->assignments[asgn_idx].device_id ==
			    device_id) {
				++count;
			}
		}
	}

	struct device_assignment_ref *refs = (struct device_assignment_ref *)
		malloc(sizeof(struct device_assignment_ref) * count);
	if (refs == NULL) {
		return -1;
	}

	uint32_t idx = 0;
	for (uint32_t wrk_idx = 0; wrk_idx < dataplane->worker_count;
	     ++wrk_idx) {
		struct dataplane_worker *worker = dataplane->workers + wrk_idx;
		for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
		     ++asgn_idx) {
			if (worker->assignments[asgn_idx].device_id ==
			    device_id) {
				refs[idx].worker = worker;
				refs[idx].assignment =
					worker->assignments + asgn_idx;
				++idx;
			}
		}
	}

	*refs_out = refs;
	*count_out = count;
	return 0;
}

// Wire pipes from the source assignments to the destination ones.
//
// Each source assignment gets at least one pipe into the destination
// device, and each destination assignment at least one incoming pipe.
static int
dataplane_connect_refs(
	struct dataplane *dataplane,
	struct dataplane_device *to_device,
	struct device_assignment_ref *from_refs,
	uint32_t from_count,
	struct device_assignment_ref *to_refs,
	uint32_t to_count
) {
	size_t pipe_count = from_count;
	if (to_count > pipe_count) {
		pipe_count = to_count;
	}

	for (size_t pipe_idx = 0; pipe_idx < pipe_count; ++pipe_idx) {
		// Select source and destination assignments
		struct device_assignment_ref *from_ref =
			from_refs + pipe_idx % from_count;

		struct device_assignment_ref *to_ref =
			to_refs + pipe_idx % to_count;

		// A pipe whose consumer is also its producer would never
		// carry a packet: the producer transmits on the queue it
		// owns directly. Skip it instead of paying a dead ring.
		if (from_ref->worker == to_ref->worker) {
			continue;
		}

		struct worker_tx_connection *tx_conn =
			from_ref->worker->write_ctx.tx_table.connections +
			to_device->device_id;

		if (dataplane_worker_connect(
			    dataplane,
			    from_ref->worker,
			    tx_conn,
			    to_ref->worker,
			    to_ref->assignment->port_id,
			    to_ref->assignment->queue_id
		    )) {
			return -1;
		}
	}

	return 0;
}

// Whether a worker polls any steering queue, which makes it a steering
// worker.
static int
dataplane_worker_is_steering(
	const struct dataplane *dataplane, const struct dataplane_worker *worker
) {
	for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
	     ++asgn_idx) {
		const struct worker_assignment *assignment =
			worker->assignments + asgn_idx;
		if (dataplane_device_queue_is_steering(
			    dataplane->devices + assignment->device_id,
			    assignment->queue_id
		    )) {
			return 1;
		}
	}
	return 0;
}

static void
swap_refs(struct device_assignment_ref *refs, uint32_t lhs, uint32_t rhs) {
	struct device_assignment_ref tmp = refs[lhs];
	refs[lhs] = refs[rhs];
	refs[rhs] = tmp;
}

// Wire pipes into a device with steering queues, by the source worker's
// role.
//
// A steering worker pipes into the destination's steering queues, or its
// RSS queues when it has none; a data worker pipes into RSS queues only,
// so data never lands on a steering queue. Validation keeps queue 0 an RSS
// queue, so the RSS part is never empty. Reorders both ref arrays.
static int
dataplane_connect_by_role(
	struct dataplane *dataplane,
	struct dataplane_device *to_device,
	struct device_assignment_ref *from_refs,
	uint32_t from_count,
	struct device_assignment_ref *to_refs,
	uint32_t to_count
) {
	// Steering sources and steering queues first.
	uint32_t from_steering = 0;
	for (uint32_t idx = 0; idx < from_count; ++idx) {
		if (dataplane_worker_is_steering(
			    dataplane, from_refs[idx].worker
		    )) {
			swap_refs(from_refs, from_steering++, idx);
		}
	}
	uint32_t to_steering = 0;
	for (uint32_t idx = 0; idx < to_count; ++idx) {
		if (dataplane_device_queue_is_steering(
			    to_device, to_refs[idx].assignment->queue_id
		    )) {
			swap_refs(to_refs, to_steering++, idx);
		}
	}

	struct device_assignment_ref *to_rss = to_refs + to_steering;
	uint32_t to_rss_count = to_count - to_steering;
	if (to_rss_count == 0) {
		return -1;
	}

	if (from_steering < from_count && dataplane_connect_refs(
						  dataplane,
						  to_device,
						  from_refs + from_steering,
						  from_count - from_steering,
						  to_rss,
						  to_rss_count
					  )) {
		return -1;
	}
	if (from_steering == 0) {
		return 0;
	}
	// Without steering queues, steering sources fall back to RSS queues.
	struct device_assignment_ref *steering_refs =
		to_steering ? to_refs : to_rss;
	uint32_t steering_count = to_steering ? to_steering : to_rss_count;
	return dataplane_connect_refs(
		dataplane,
		to_device,
		from_refs,
		from_steering,
		steering_refs,
		steering_count
	);
}

static int
dataplane_connect_device(
	struct dataplane *dataplane,
	struct dataplane_device *from_device,
	struct dataplane_device *to_device
) {
	struct device_assignment_ref *from_refs;
	uint32_t from_count;
	if (collect_device_assignments(
		    dataplane, from_device->device_id, &from_refs, &from_count
	    )) {
		return -1;
	}
	struct device_assignment_ref *to_refs;
	uint32_t to_count;
	if (collect_device_assignments(
		    dataplane, to_device->device_id, &to_refs, &to_count
	    )) {
		free(from_refs);
		return -1;
	}

	if (from_count == 0 || to_count == 0) {
		LOG(ERROR,
		    "cannot connect device %s to device %s: a device with no "
		    "assigned queue cannot carry connections",
		    from_device->port_name,
		    to_device->port_name);
		free(from_refs);
		free(to_refs);
		return -1;
	}

	// A device without steering queues takes pipes from every source
	// assignment on any of its queues.
	int rc;
	if (to_device->queue_roles == NULL) {
		rc = dataplane_connect_refs(
			dataplane,
			to_device,
			from_refs,
			from_count,
			to_refs,
			to_count
		);
	} else {
		rc = dataplane_connect_by_role(
			dataplane,
			to_device,
			from_refs,
			from_count,
			to_refs,
			to_count
		);
	}
	if (rc != 0) {
		LOG(ERROR,
		    "failed to connect workers from device %s to device %s",
		    from_device->port_name,
		    to_device->port_name);
	}

	free(from_refs);
	free(to_refs);

	return rc;
}

/*
 * This function creates device interconnect topology which heavily depends
 * on default virtual devices creation policy.
 */
static int
dataplane_connect_devices(
	struct dataplane *dataplane,
	uint64_t connection_count,
	struct dataplane_connection_config *connections
) {
	for (uint64_t conn_idx = 0; conn_idx < connection_count; ++conn_idx) {
		struct dataplane_connection_config *connection =
			connections + conn_idx;
		if (connection->src_device_id >= dataplane->device_count) {
			LOG(ERROR,
			    "connection %lu: source device id %lu out of "
			    "range (device count %u)",
			    conn_idx,
			    connection->src_device_id,
			    dataplane->device_count);
			return -1;
		}
		if (connection->device_id >= dataplane->device_count) {
			LOG(ERROR,
			    "connection %lu: destination device_id %lu out of "
			    "range (device count %u)",
			    conn_idx,
			    connection->device_id,
			    dataplane->device_count);
			return -1;
		}
		if (dataplane_connect_device(
			    dataplane,
			    dataplane->devices + connection->src_device_id,
			    dataplane->devices + connection->device_id
		    )) {
			LOG(ERROR,
			    "failed to configure connection %lu",
			    conn_idx);
			return -1;
		}
	}

	return 0;
}

static int
dataplane_create_devices(
	struct dataplane *dataplane,
	uint64_t device_count,
	struct dataplane_device_config *device_configs
) {

	dataplane->device_count = 0;

	dataplane->devices = (struct dataplane_device *)malloc(
		sizeof(struct dataplane_device) * device_count
	);
	if (dataplane->devices == NULL) {
		LOG(ERROR, "failed to allocate 'devices'");
		return -1;
	}
	memset(dataplane->devices,
	       0,
	       sizeof(struct dataplane_device) * device_count);
	dataplane->device_count = device_count;

	/*
	 * Scan device list for yanet_ring devices. Such device consists of
	 * two ring - rx and tx where rx for one device is a tx for another and
	 * vice versa. The code scans out all rx ring names and instantiates
	 * them. The format of port name is:
	 *  net_ring_:<socket_id>:<rx_name>:<tx_name>
	 */
	for (uint64_t dev_idx = 0; dev_idx < device_count; ++dev_idx) {
		struct dataplane_device_config *device_config =
			device_configs + dev_idx;
		if (strncmp(device_config->port_name,
			    "net_ring_:",
			    strlen("net_ring_:"))) {
			continue;
		}

		char *parse = device_config->port_name + strlen("net_ring_:");
		// Lookup for socket_id and two ring descriptors split with :
		char *split;
		uint32_t socket_id = strtol(parse, &split, 10);
		if (split[0] != ':') {
			LOG(ERROR,
			    "failed to parse net_ring %s",
			    device_config->port_name);
			return -1;
		}

		parse = split + 1;
		split = strchr(parse, ':');
		if (split == NULL) {
			LOG(ERROR,
			    "failed to parse net_ring %s",
			    device_config->port_name);
			return -1;
		}
		// FIXME: do not use hardcoded constants here
		char ring_name[split - parse + 1];
		strncpy(ring_name, parse, split - parse);
		ring_name[split - parse] = 0;
		if (rte_ring_create(
			    ring_name,
			    DEFAULT_NET_RING_LEN,
			    socket_id,
			    RING_F_SP_ENQ | RING_F_SC_DEQ
		    ) == NULL) {
			LOG(ERROR, "failed to create ring %s", ring_name);
			return -1;
		}
	}

	for (uint64_t dev_idx = 0; dev_idx < device_count; ++dev_idx) {
		struct dataplane_device_config *device_config =
			device_configs + dev_idx;
		if (!strncmp(
			    device_config->port_name,
			    "virtio_user_",
			    strlen("virtio_user_")
		    )) {
			// The vdev exposes a single virtqueue depth for both
			// directions, so size it to the largest configured rx
			// or tx queue length across the device queues.
			uint16_t queue_size = 0;
			for (uint32_t queue_idx = 0;
			     queue_idx < device_config->queue_count;
			     ++queue_idx) {
				const struct dataplane_queue_config *queue =
					device_config->queues + queue_idx;
				if (queue->rx_queue_len > queue_size) {
					queue_size = queue->rx_queue_len;
				}
				if (queue->tx_queue_len > queue_size) {
					queue_size = queue->tx_queue_len;
				}
			}
			if (queue_size == 0) {
				queue_size = 4096;
			}

			if (dpdk_add_vdev_port(
				    device_config->port_name,
				    device_config->port_name +
					    strlen("virtio_user_"),
				    device_config->mac_addr,
				    device_config->queue_count,
				    queue_size
			    )) {
				LOG(ERROR,
				    "failed to add vdev port %s",
				    device_config->port_name);
				return -1;
			}
		}

		if (!strncmp(
			    device_config->port_name,
			    "net_ring_:",
			    strlen("net_ring_:")
		    )) {
			// The rings are single-producer/single-consumer and
			// the device exposes exactly one rx/tx queue pair,
			// so only one worker may poll it.
			if (device_config->queue_count != 1) {
				LOG(ERROR,
				    "ring device %s requires exactly one "
				    "queue, got %u",
				    device_config->port_name,
				    device_config->queue_count);
				return -1;
			}
			if (dpdk_add_ring_port(device_config->port_name)) {
				LOG(ERROR,
				    "failed to add yanet ring port %s",
				    device_config->port_name);
				return -1;
			}
		}

		if (dataplane_device_init(
			    dataplane,
			    dataplane->devices + dev_idx,
			    dev_idx,
			    device_config
		    )) {
			LOG(ERROR,
			    "failed to init device %s",
			    device_config->port_name);
			return -1;
		}
	}

	return 0;
}

// Create the flat worker list from the expanded configuration, after the
// devices exist: each assignment's queue setup needs the device's port.
static int
dataplane_create_workers(
	struct dataplane *dataplane, const struct dataplane_config *config
) {
	dataplane->worker_count = 0;

	dataplane->workers = (struct dataplane_worker *)malloc(
		sizeof(struct dataplane_worker) * config->worker_count
	);
	if (dataplane->workers == NULL) {
		LOG(ERROR, "failed to allocate 'workers'");
		return -1;
	}
	memset(dataplane->workers,
	       0,
	       sizeof(struct dataplane_worker) * config->worker_count);

	for (dataplane->worker_count = 0;
	     dataplane->worker_count < config->worker_count;
	     ++dataplane->worker_count) {
		if (dataplane_worker_init(
			    dataplane,
			    dataplane->workers + dataplane->worker_count,
			    config->workers + dataplane->worker_count
		    )) {
			return -1;
		}
	}

	return 0;
}

static int
init_instances(
	struct dataplane *dataplane,
	const char *binary,
	struct dataplane_config *config,
	void *storage,
	long page_size
);

int
dataplane_init(
	struct dataplane *dataplane,
	const char *binary,
	struct dataplane_config *config
) {
	if (config->instance_count > DATAPLANE_MAX_INSTANCES) {
		LOG(ERROR,
		    "instance count %u exceeds maximum %u",
		    config->instance_count,
		    DATAPLANE_MAX_INSTANCES);
		return -1;
	}

	dataplane->instance_count = config->instance_count;

	LOG(INFO,
	    "initialize dataplane with %u instances",
	    config->instance_count);

	// calc storage size
	off_t storage_size = 0;
	for (uint16_t instance_id = 0; instance_id < config->instance_count;
	     ++instance_id) {
		struct dataplane_instance_config *instance_config =
			&config->instances[instance_id];
		storage_size +=
			instance_config->cp_memory + instance_config->dp_memory;
	}

	// FIXME: handle errors
	int mem_fd = open(
		config->storage, O_CREAT | O_CLOEXEC | O_RDWR, S_IRUSR | S_IWUSR
	);
	if (mem_fd < 0) {
		LOG(ERROR,
		    "failed to open storage at %s: %s",
		    config->storage,
		    strerror(errno));
		return -1;
	}

	// Byte zero excludes live mappings during initialization. Byte one
	// belongs to this open file description for the life of the mapping.
	struct flock owner = {.l_type = F_WRLCK, .l_len = 2};
	// A readiness probe may briefly pin the inode between open and lock.
	for (int retry = 0; fcntl(mem_fd, F_OFD_SETLK, &owner) == -1; ++retry) {
		if (retry < 50 && (errno == EAGAIN || errno == EACCES)) {
			usleep(1000);
			continue;
		}
		LOG(ERROR,
		    "failed to lock storage %s: %s",
		    config->storage,
		    strerror(errno));
		close(mem_fd);
		return -1;
	}

	if (ftruncate(mem_fd, 0) || ftruncate(mem_fd, storage_size)) {
		close(mem_fd);
		LOG(ERROR,
		    "failed to truncate storage at %s to %ld bytes: %s",
		    config->storage,
		    (uint64_t)storage_size,
		    strerror(errno));
		return -1;
	}

	void *storage =
		mmap(NULL,
		     storage_size,
		     PROT_READ | PROT_WRITE,
		     MAP_SHARED,
		     mem_fd,
		     0);

	if (storage == MAP_FAILED) {
		int err = errno;
		LOG(ERROR,
		    "failed to create memory-mapped storage %s: "
		    "%s",
		    config->storage,
		    strerror(errno));

		if (err == ENOMEM && is_file_on_hugepages_fs(mem_fd) == 1) {
			LOG(ERROR,
			    "the storage %s is meant to be allocated on "
			    "HUGETLBFS, but there is no memory. Maybe because "
			    "either there are no preallocated pages or another "
			    "process have consumed the memory",
			    config->storage);
		}

		close(mem_fd);
		return -1;
	}

	long page_size = file_page_size(mem_fd);
	int rc = -1;
	if (page_size <= 0) {
		LOG(ERROR, "failed to get storage page size");
	} else if (madvise(storage, storage_size, MADV_DONTFORK) != 0) {
		// An inherited mapping would keep the owner lock after exit.
		LOG(ERROR,
		    "failed to exclude storage from fork: %s",
		    strerror(errno));
	} else {
		rc = init_instances(
			dataplane, binary, config, storage, page_size
		);
	}
	owner.l_type = F_UNLCK;
	owner.l_len = 1;
	if (rc == 0 && fcntl(mem_fd, F_OFD_SETLK, &owner) == -1) {
		LOG(ERROR,
		    "failed to publish storage owner: %s",
		    strerror(errno));
		rc = -1;
	}
	if (rc != 0) {
		munmap(storage, storage_size);
	}
	close(mem_fd);
	return rc;
}

static int
init_instances(
	struct dataplane *dataplane,
	const char *binary,
	struct dataplane_config *config,
	void *storage,
	long page_size
) {
	void *bin_hndl = dlopen(NULL, RTLD_NOW | RTLD_GLOBAL);
	assert((uintptr_t)storage % page_size == 0);

	// Load external module plugins (.so shared libraries).
	memset(&dataplane->plugins, 0, sizeof(dataplane->plugins));
	if (config->plugin_dir[0] != '\0') {
		if (dp_load_plugins(config->plugin_dir, &dataplane->plugins) !=
		    0) {
			LOG(ERROR,
			    "failed to load plugins from %s",
			    config->plugin_dir);
			return -1;
		}
	}

	off_t instance_offset = 0;
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		struct dataplane_instance *instance =
			dataplane->instances + instance_idx;
		struct dataplane_instance_config *instance_config =
			config->instances + instance_idx;

		size_t instance_size =
			instance_config->dp_memory + instance_config->cp_memory;
		if (instance_size == 0 || instance_size % page_size != 0) {
			LOG(ERROR,
			    "instance size must be positive and divisible by "
			    "page size");
			return -1;
		}
		if (!dp_storage_layout_valid(
			    storage + instance_offset,
			    instance_config->dp_memory,
			    instance_config->cp_memory
		    )) {
			LOG(ERROR,
			    "instance %u: dp_memory %zu and cp_memory %zu must "
			    "each hold their zone, and dp_memory must keep the "
			    "control-plane zone aligned",
			    instance_idx,
			    instance_config->dp_memory,
			    instance_config->cp_memory);
			return -1;
		}

		LOG(INFO, "initialize storage for instance %u", instance_idx);

		yanet_error *err = NULL;
		int rc = allocate_pages_on_numa(
			storage + instance_offset,
			instance_size,
			instance_config->numa_idx,
			page_size,
			&err
		);
		if (rc != 0) {
			LOG(ERROR,
			    "failed to allocate instance %u on numa %u: %s",
			    instance_idx,
			    instance_config->numa_idx,
			    yanet_error_message(err));
			yanet_error_free(err);
			return -1;
		}

		rc = dp_storage_init(
			instance_config->numa_idx,
			instance_idx,
			storage + instance_offset,
			instance_config->dp_memory,
			instance_config->cp_memory,
			&instance->dp_config,
			&instance->cp_config
		);
		if (rc == -1) {
			LOG(ERROR,
			    "failed to initialize storage for instance %u",
			    instance_idx);
			return -1;
		}
		instance->dp_config->packet_recirc_limit =
			config->packet_recirc_limit;

		struct dp_port *ports = dp_topology_alloc_devices(
			instance->dp_config, config->device_count
		);
		if (ports == NULL) {
			LOG(ERROR,
			    "failed to allocate dp_topology devices for "
			    "instance %u",
			    instance_idx);
			return -1;
		}
		for (uint64_t idx = 0; idx < config->device_count; ++idx) {
			strtcpy(ports[idx].device_name,
				config->devices[idx].device_name,
				sizeof(ports[idx].device_name));
		}

		instance->dp_config->instance_idx = instance_idx;
		instance->dp_config->instance_count = dataplane->instance_count;
		instance->config_assigner_started = false;

		static const char *default_modules[] = {
			"forward",
			"route",
			"decap",
			"dscp",
			"nat64",
			"pdump",
			"acl",
			"fwstate",
			"route_mpls",
			"blackhole",
			"l3b",
			"set_mss",
			"mirror",
			"unrdup",
		};

		for (size_t i = 0;
		     i < sizeof(default_modules) / sizeof(default_modules[0]);
		     ++i) {
			if (dp_load_module(
				    instance->dp_config,
				    bin_hndl,
				    &dataplane->plugins,
				    default_modules[i]
			    ) == -1) {
				return -1;
			}
		}

		for (uint64_t i = 0; i < config->module_count; ++i) {
			bool is_default = false;
			for (size_t j = 0; j < sizeof(default_modules
					       ) / sizeof(default_modules[0]);
			     ++j) {
				if (strcmp(config->module_names[i],
					   default_modules[j]) == 0) {
					is_default = true;
					break;
				}
			}
			if (is_default) {
				continue;
			}

			if (dp_load_module(
				    instance->dp_config,
				    bin_hndl,
				    &dataplane->plugins,
				    config->module_names[i]
			    ) == -1) {
				return -1;
			}
		}

		static const char *devices[] = {
			"plain", "vlan", "trafgen", "vxlan"
		};
		for (size_t i = 0; i < sizeof(devices) / sizeof(devices[0]);
		     ++i) {
			if (dp_load_device(
				    instance->dp_config, bin_hndl, devices[i]
			    ) == -1) {
				return -1;
			}
		}

		static const char *objects[] = {
			"fwstate_map_v4",
			"fwstate_map_v6",
			"nat64state_map",
			"route_fib",
			"l3b_virtual_service",
			"l3b_session_table",
			"ring",
		};
		// Object types the config names beside the built-in ones, such
		// as those a plugin ships; a name already loaded loads once.
		const char *configured[DATAPLANE_MAX_OBJECTS];
		for (uint64_t i = 0; i < config->object_count; ++i) {
			configured[i] = config->object_names[i];
		}
		if (dp_load_objects(
			    instance->dp_config,
			    bin_hndl,
			    objects,
			    sizeof(objects) / sizeof(objects[0])
		    ) == -1 ||
		    dp_load_objects(
			    instance->dp_config,
			    bin_hndl,
			    configured,
			    config->object_count
		    ) == -1) {
			return -1;
		}

		// System agent for this instance.
		//
		// Owns the phy devices created in cp_config_gen_new
		// and lives in shm so their parent_memory_context offsets
		// remain valid in every process that maps the same shm region.
		//
		// FIXME: not paired with a free: released only when shm is torn
		// down.
		cp_config_lock(instance->cp_config);

		struct agent *agent = dp_system_agent_new(
			instance->cp_config, instance->dp_config, "dataplane"
		);
		if (agent == NULL) {
			LOG(ERROR,
			    "failed to allocate system agent for instance %u",
			    instance_idx);
			cp_config_unlock(instance->cp_config);
			return -1;
		}

		struct cp_config_gen *cp_config_gen =
			cp_config_gen_new(agent, &err);
		if (cp_config_gen == NULL) {
			LOG(ERROR,
			    "failed to create cp_config_gen: %s",
			    yanet_error_message(err));
			yanet_error_free(err);
			cp_config_unlock(instance->cp_config);
			return -1;
		}
		cp_config_publish_gen(instance->cp_config, cp_config_gen);
		cp_config_unlock(instance->cp_config);

		instance_offset += instance_size;
	}

	size_t pci_port_count = 0;
	const char **pci_port_names =
		(const char **)malloc(sizeof(char *) * config->device_count);
	if (pci_port_names == NULL) {
		LOG(ERROR, "failed to allocate 'pci_port_names'");
		return -1;
	}
	for (uint64_t dev_idx = 0; dev_idx < config->device_count; ++dev_idx) {
		struct dataplane_device_config *device =
			config->devices + dev_idx;
		if (strncmp(device->port_name,
			    "virtio_user_",
			    strlen("virtio_user_")) &&
		    strncmp(device->port_name, "net_ring_", strlen("net_ring_")
		    )) {
			pci_port_names[pci_port_count++] = device->port_name;
		}
	}

	LOG(INFO, "initialize dpdk");
	int rc = dpdk_init(
		binary,
		config->dpdk_memory,
		config->iova_mode,
		pci_port_count,
		pci_port_names
	);
	free(pci_port_names);
	if (rc == -1) {
		LOG(ERROR, "failed to initialize dpdk");
		errno = rte_errno;
		return -1;
	}

	LOG(INFO, "create devices");
	if (dataplane_create_devices(
		    dataplane, config->device_count, config->devices
	    )) {
		LOG(ERROR, "failed to create devices");
		return -1;
	}

	LOG(INFO, "create workers");
	if (dataplane_create_workers(dataplane, config)) {
		LOG(ERROR, "failed to create workers");
		return -1;
	}

	LOG(INFO, "connect devices");
	if (dataplane_connect_devices(
		    dataplane, config->connection_count, config->connections
	    )) {
		LOG(ERROR, "failed to connect devices");
		return -1;
	}

	// init dataplane port counter
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		struct dataplane_instance *instance =
			dataplane->instances + instance_idx;
		struct dp_config *dp_config = instance->dp_config;

		instance->device_xstat_map = (uint32_t **)memory_balloc(
			&dp_config->memory_context,
			sizeof(uint32_t *) * dataplane->device_count
		);
		if (instance->device_xstat_map == NULL) {
			LOG(ERROR, "failed allocate device xstat map");
			return -1;
		}

		struct dp_port_counters *port_counters =
			(struct dp_port_counters *)memory_balloc(
				&dp_config->memory_context,
				sizeof(struct dp_port_counters) *
					dataplane->device_count
			);
		if (port_counters == NULL) {
			LOG(ERROR, "failed allocate port counters");
			return -1;
		}
		dp_config->port_count = dataplane->device_count;
		SET_OFFSET_OF(&dp_config->port_counters, port_counters);

		for (uint32_t device_idx = 0;
		     device_idx < dataplane->device_count;
		     ++device_idx) {
			struct dataplane_device *device =
				dataplane->devices + device_idx;
			struct dp_port_counters *pc =
				port_counters + device_idx;

			int count = rte_eth_xstats_get_names(
				device->port_id, NULL, 0
			);
			if (count < 0) {
				LOG(ERROR,
				    "failed to query xstat count for port %u",
				    device->port_id);
				return -1;
			}
			device->xstat_count = count;

			pc->port_id = device->port_id;
			strtcpy(pc->port_name,
				device->port_name,
				sizeof(pc->port_name));
			counter_registry_init(
				&pc->registry, &dp_config->memory_context
			);

			instance->device_xstat_map[device_idx] =
				(uint32_t *)memory_balloc(
					&dp_config->memory_context,
					sizeof(uint32_t) * device->xstat_count
				);
			if (instance->device_xstat_map[device_idx] == NULL) {
				LOG(ERROR, "failed allocate device xstat map");
				return -1;
			}

			struct rte_eth_xstat_name names[device->xstat_count];
			count = rte_eth_xstats_get_names(
				device->port_id, names, device->xstat_count
			);
			if (count < 0) {
				LOG(ERROR,
				    "failed to query xstat names for port %u",
				    device->port_id);
				return -1;
			}
			for (uint32_t xstat_idx = 0;
			     xstat_idx < device->xstat_count;
			     ++xstat_idx) {
				instance->device_xstat_map[device_idx]
							  [xstat_idx] =
					counter_registry_register(
						&pc->registry,
						names[xstat_idx].name,
						1,
						NULL
					);
			}
		}
	}

	// Reject a workerless instance before any instance is marked ready,
	// so a later instance failing this check cannot leave an earlier one
	// advertised in shared memory with no dataplane left to serve it.
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		struct dp_config *dp_config =
			dataplane->instances[instance_idx].dp_config;
		if (dp_config->worker_count == 0) {
			LOG(ERROR,
			    "instance %u has no workers configured",
			    instance_idx);
			return -1;
		}
	}

	// init dataplane instances
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		struct dataplane_instance *instance =
			dataplane->instances + instance_idx;
		struct dp_config *dp_config = instance->dp_config;

		dp_config->instance_idx = instance_idx;
		dp_config->instance_count = dataplane->instance_count;

		if (counter_registry_init(
			    &dp_config->worker_counters,
			    &dp_config->memory_context
		    )) {
			LOG(ERROR,
			    "failed to initialize worker counter registry for "
			    "instance %u",
			    instance_idx);
			return -1;
		}
		struct worker_counter_ids counter_ids;
		if (worker_counters_register(
			    &dp_config->worker_counters, &counter_ids
		    )) {
			LOG(ERROR,
			    "failed to register worker counters for instance "
			    "%u",
			    instance_idx);
			return -1;
		}

		struct cp_config *cp_config = instance->cp_config;
		if (dp_counter_storage_init(
			    dp_config, cp_config, dp_config->worker_count
		    ) != 0) {
			return -1;
		}

		worker_counters_bind(dp_config, &counter_ids);

		// Publish each worker's pool occupancy before the instance
		// becomes visible: until the worker threads run their first
		// rounds, a scrape would otherwise read the zero-filled
		// storage, fail pool validation, and drop the whole worker
		// family despite a healthy startup.
		for (uint32_t wrk_idx = 0; wrk_idx < dataplane->worker_count;
		     ++wrk_idx) {
			struct dataplane_worker *worker =
				dataplane->workers + wrk_idx;
			if (worker->instance != instance) {
				continue;
			}

			uint64_t worker_idx = worker->dp_worker->idx;
			if (worker_rx_pool_sampler_init(
				    &worker->rx_pool_sampler,
				    worker->assignment_count,
				    worker->rx_pools,
				    worker_counter_slot(
					    dp_config,
					    worker_idx,
					    counter_ids.rx_mempool_capacity
				    ),
				    worker_counter_slot(
					    dp_config,
					    worker_idx,
					    counter_ids.rx_mempool_available
				    )
			    )) {
				LOG(ERROR,
				    "failed to bind rx pool counters "
				    "for worker %lu of instance %u",
				    worker_idx,
				    instance_idx);
				return -1;
			}
		}

		for (uint64_t device_idx = 0;
		     device_idx < dataplane->device_count;
		     ++device_idx) {
			// The topology counts bound workers, not queues: a
			// worker owning several queues of the device is one
			// bound worker. The nested one-worker-per-queue form
			// counts the same either way.
			uint64_t bound_worker_count = 0;
			for (uint32_t wrk_idx = 0;
			     wrk_idx < dataplane->worker_count;
			     ++wrk_idx) {
				const struct dataplane_worker_config *worker =
					&dataplane->workers[wrk_idx].config;
				for (uint32_t asgn_idx = 0;
				     asgn_idx < worker->assignment_count;
				     ++asgn_idx) {
					if (worker->assignments[asgn_idx]
						    .device_id == device_idx) {
						++bound_worker_count;
						break;
					}
				}
			}

			if (dp_topology_set_device_queue_counts(
				    dp_config,
				    device_idx,
				    bound_worker_count,
				    dataplane->devices[device_idx]
					    .rss_queue_count
			    ) != 0) {
				LOG(ERROR,
				    "failed to set dp_topology queue counts "
				    "for device %lu",
				    device_idx);
				return -1;
			}
		}
	}

	// Mark instances ready only after all of them are set up, so a
	// failure cannot leave a ready instance that no dataplane serves.
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		struct dataplane_instance *instance =
			dataplane->instances + instance_idx;
		struct dp_config *dp_config = instance->dp_config;
		dp_config_mark_ready(dp_config);
	}

	return 0;
}

static void
stat_thread_collect_xstat(struct dataplane *dataplane) {
	for (uint16_t device_idx = 0; device_idx < dataplane->device_count;
	     ++device_idx) {
		struct dataplane_device *device =
			dataplane->devices + device_idx;

		struct rte_eth_xstat xstats[device->xstat_count];
		rte_eth_xstats_get(
			device->port_id, xstats, device->xstat_count
		);

		for (uint32_t instance_idx = 0;
		     instance_idx < dataplane->instance_count;
		     ++instance_idx) {
			struct dataplane_instance *instance =
				dataplane->instances + instance_idx;
			struct dp_config *dp_config = instance->dp_config;
			struct dp_port_counters *pc =
				ADDR_OF(&dp_config->port_counters) + device_idx;
			struct counter_storage *storage = ADDR_OF(&pc->storage);

			for (uint32_t xstat_idx = 0;
			     xstat_idx < device->xstat_count;
			     ++xstat_idx) {
				uint32_t counter_id =
					instance->device_xstat_map[device_idx]
								  [xstat_idx];
				*counter_get_address(counter_id, storage) =
					xstats[xstat_idx].value;
			}
		}
	}
}

static void *
stat_thread(void *arg) {
	struct dataplane *dataplane = (struct dataplane *)arg;

	while (1) {
		usleep(1e4);
		stat_thread_collect_xstat(dataplane);
	}

	return NULL;
}

int
dataplane_start(struct dataplane *dataplane) {
	for (size_t dev_idx = 0; dev_idx < dataplane->device_count; ++dev_idx) {
		if (dataplane_device_start(
			    dataplane, dataplane->devices + dev_idx
		    )) {
			return -1;
		}
	}

	// The worker threads start only after every port is up: a worker
	// polling several devices must not race another device's port
	// start.
	for (uint32_t wrk_idx = 0; wrk_idx < dataplane->worker_count;
	     ++wrk_idx) {
		if (dataplane_worker_start(dataplane->workers + wrk_idx)) {
			return -1;
		}
	}

	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		if (dataplane_instance_config_assigner_start(
			    dataplane->instances + instance_idx
		    )) {
			LOG(ERROR,
			    "failed to start config assigner for instance %u",
			    instance_idx);
			return -1;
		}
	}

	pthread_t thread_id;
	int rc = pthread_create(&thread_id, NULL, stat_thread, dataplane);
	if (rc != 0) {
		// The stat thread only feeds xstats counters, so a failure
		// here degrades observability rather than packet processing.
		LOG(WARN, "failed to create stat thread: %s", strerror(rc));
	}

	return 0;
}

int
dataplane_stop(struct dataplane *dataplane) {
	for (uint32_t wrk_idx = 0; wrk_idx < dataplane->worker_count;
	     ++wrk_idx) {
		dataplane_worker_stop(dataplane->workers + wrk_idx);
	}

	// The workers are joined above while the assigners still run:
	// this call parks the process (the worker loops never return on
	// their own), and a join only ends once the worker's loop has
	// ended, so the assigners must keep publishing generations for
	// as long as workers acknowledge them. The assigners are stopped
	// only after every worker loop has ended.
	for (uint32_t instance_idx = 0;
	     instance_idx < dataplane->instance_count;
	     ++instance_idx) {
		dataplane_instance_config_assigner_stop(
			dataplane->instances + instance_idx
		);
	}

	return 0;
}

void
dataplane_drop_packets(
	struct dataplane *dataplane, struct packet_list *packets
) {
	(void)dataplane;

	// Each packet descriptor lives inside its mbuf data buffer, so
	// freeing one destroys the link to the next dropped packet.
	struct rte_mbuf *mbufs[DROPPED_MBUF_CHUNK];
	unsigned int count = 0;

	struct packet *packet = packet_list_first(packets);
	while (packet != NULL) {
		struct packet *drop_packet = packet;
		packet = packet->next;

		mbufs[count] = packet_to_mbuf(drop_packet);
		count += 1;

		if (count == DROPPED_MBUF_CHUNK) {
			rte_pktmbuf_free_bulk(mbufs, count);
			count = 0;
		}
	}

	if (count > 0) {
		rte_pktmbuf_free_bulk(mbufs, count);
	}
}
