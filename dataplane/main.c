#include <getopt.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>

#include <rte_common.h>
#include <rte_cpuflags.h>
#include <rte_version.h>

#include "assignment_manifest.h"
#include "common/buildinfo.h"
#include "config.h"
#include "dataplane.h"
#include "l3b_guest.h"
#include "l3b_publisher_v2.h"
#include "lib/dataplane/module/module.h"
#include "lib/logging/log.h"
#include "yanet_build_stamp.h"

// Set by SIGTERM or SIGINT: the supervisor's normal stop request.
static volatile sig_atomic_t stop_requested;

static void
request_stop(int signo) {
	(void)signo;
	stop_requested = 1;
}

// Lists the ISA extensions the build assumes and names the ones this host
// lacks, since EAL refuses to start on a CPU missing any of them.
static void
print_isa(void) {
	static const enum rte_cpu_flag_t flags[] = {RTE_COMPILE_TIME_CPUFLAGS};

	printf("  ISA:       ");
	for (size_t i = 0; i < RTE_DIM(flags); ++i) {
		printf(" %s", rte_cpu_get_flag_name(flags[i]));
	}
	printf("\n");

	printf("  Host CPU:  ");
	size_t missing = 0;
	for (size_t i = 0; i < RTE_DIM(flags); ++i) {
		if (rte_cpu_get_flag_enabled(flags[i]) == 1) {
			continue;
		}
		if (missing++ == 0) {
			printf(" lacks");
		}
		printf(" %s", rte_cpu_get_flag_name(flags[i]));
	}
	if (missing == 0) {
		printf(" supports every listed extension");
	}
	printf("\n");
}

static void
print_version(void) {
	printf("yanet-dataplane %s\n", YANET_VERSION);
	printf("  Compiler:   %s %s\n",
	       YANET_COMPILER_ID,
	       YANET_COMPILER_VERSION);
	printf("  Build type: %s\n", YANET_BUILD_TYPE);
	printf("  Sanitizers: %s\n", YANET_SANITIZERS);
	printf("  Built:      %s\n", YANET_BUILD_DATE);
	printf("  Git commit: %s\n", YANET_GIT_COMMIT);
	printf("  DPDK:       %s\n", rte_version());
	printf("  Target:     %s (DPDK platform %s)\n",
	       YANET_TARGET,
	       YANET_DPDK_PLATFORM);
	print_isa();
	printf("  Cache line: %d\n", YANET_CACHE_LINE_SIZE);
	printf("  Module ABI: %d\n", YANET_MODULE_ABI_VERSION);
}

static void
print_usage(const char *prog) {
	printf("Usage: %s [OPTIONS] [CONFIG_PATH]\n", prog);
	printf("Options:\n");
	printf("  -c, --config PATH   Path to the configuration file\n");
	printf("  --config-fd FD      Read the configuration from an inherited "
	       "fd\n");
	printf("  --manifest          Write the assignment-manifest prefix and "
	       "exit\n");
	printf("  --assignment-manifest-fd FD  Sealed assignment manifest to "
	       "verify\n");
	printf("  --assignment-ack-fd FD       Descriptor for the "
	       "acknowledgement\n");
	printf("  -v, --version       Print version information and exit\n");
	printf("  -h, --help          Print this help message and exit\n");
	printf("\n");
	printf("The configuration file path may be passed either via the\n"
	       "-c/--config option or as a positional CONFIG_PATH argument\n"
	       "(kept for backward compatibility).\n");
}

int
main(int argc, char **argv) {
	static struct option long_options[] = {
		{"config", required_argument, 0, 'c'},
		{"config-fd", required_argument, 0, 'f'},
		{"manifest", no_argument, 0, 'M'},
		{"assignment-manifest-fd", required_argument, 0, 'm'},
		{"assignment-ack-fd", required_argument, 0, 'a'},
		{"version", no_argument, 0, 'v'},
		{"help", no_argument, 0, 'h'},
		{0, 0, 0, 0}
	};

	const char *config_path = NULL;
	int config_fd = -1;
	int assignment_manifest_fd = -1;
	int assignment_ack_fd = -1;
	bool manifest_mode = false;

	int opt;
	while ((opt = getopt_long(argc, argv, "c:vh", long_options, NULL)) != -1
	) {
		switch (opt) {
		case 'c':
			config_path = optarg;
			break;
		case 'f':
			config_fd = atoi(optarg);
			break;
		case 'm':
			assignment_manifest_fd = atoi(optarg);
			break;
		case 'a':
			assignment_ack_fd = atoi(optarg);
			break;
		case 'M':
			manifest_mode = true;
			break;
		case 'v':
			print_version();
			return 0;
		case 'h':
			print_usage(argv[0]);
			return 0;
		default:
			print_usage(argv[0]);
			return -1;
		}
	}

	// The v2 cohort and the descriptor-only encoder mode read the exact
	// bytes the supervisor sealed. A path is not one of those bytes, so
	// both refuse it before any file is opened: reopening a path is the
	// race the sealed snapshot exists to remove.
	const bool v2_requested = l3b_publisher_v2_requested();
	if ((v2_requested || manifest_mode) && config_fd < 0) {
		fprintf(stderr,
			"%s requires the sealed configuration descriptor "
			"(use --config-fd)\n",
			manifest_mode ? "--manifest" : "l3b publisher_v2");
		return -1;
	}

	// Fall back to the positional CONFIG_PATH argument for backward
	// compatibility when -c/--config is not provided.
	if (config_path == NULL && config_fd < 0) {
		if (optind < argc) {
			config_path = argv[optind];
		} else {
			fprintf(stderr,
				"Error: configuration file path is required "
				"(use -c/--config or pass it as a positional "
				"argument)\n");
			print_usage(argv[0]);
			return -1;
		}
	}

	// This function initializes and enables logging
	log_enable_name("debug");

	if (!build_is_optimized()) {
		LOG(WARN,
		    "running a non-production build (optimizations off or "
		    "sanitizers on): throughput will be far below production");
	}

	struct dataplane_config *config;
	FILE *config_file = NULL;
	if (config_fd >= 0) {
		// The sealed snapshot the supervisor handed over; the original
		// path is never reopened, and a descriptor that is not a
		// read-only sealed regular file of nonzero size is not that
		// snapshot.
		if (!l3b_sealed_input(config_fd, 0, NULL)) {
			LOG(ERROR,
			    "config descriptor %d is not a sealed read-only "
			    "input",
			    config_fd);
			return -1;
		}
		config_file = fdopen(config_fd, "r");
		if (config_file == NULL) {
			LOG(ERROR,
			    "failed to read config descriptor %d",
			    config_fd);
			return -1;
		}
	} else {
		config_file = fopen(config_path, "r");
		if (config_file == NULL) {
			LOG(ERROR, "failed to open config file: %s", config_path
			);
			return -1;
		}
	}
	LOG(INFO, "initialize the dataplane config");
	int rc = dataplane_config_init(config_file, &config);
	fclose(config_file);
	if (rc) {
		LOG(ERROR, "invalid config file: %s", config_path);
		return -1;
	}

	// Descriptor-only mode: the ordinary parser and the sole encoder answer
	// with the manifest prefix (tag, header and rows) and exit before EAL,
	// logging levels or any authority. The supervisor computes the trailer
	// and seals the manifest; this process never does.
	if (manifest_mode) {
		const int written =
			dataplane_config_write_manifest(stdout, config);
		dataplane_config_free(config);
		return written == 0 ? 0 : -1;
	}

	log_enable_name(config->loglevel);

	// The two launch paths are mutually exclusive: the exact envelope
	// selects the v2 participant before anything attaches, and a broken
	// envelope is a refusal rather than a fallback to the guest bootstrap.
	if (v2_requested) {
		// The protected composition comes from the sealed assignment
		// manifest, not from the envelope: this process re-encodes the
		// prefix with the same encoder the supervisor ran and verifies
		// the sealed trailer over it. A missing manifest, a different
		// config or a different binary is a refusal before the roster
		// is claimed.
		if (assignment_manifest_fd < 0 || assignment_ack_fd < 0) {
			LOG(ERROR,
			    "l3b publisher_v2 requires the sealed assignment "
			    "manifest and an acknowledgement descriptor");
			dataplane_config_free(config);
			return -1;
		}
		uint32_t manifest_bytes = 0;
		uint8_t *manifest = NULL;
		uint8_t digest[SHA256_BYTES];
		const bool proved =
			dataplane_config_manifest_bytes(
				config, &manifest_bytes
			) &&
			l3b_assignment_manifest_read(
				assignment_manifest_fd,
				manifest_bytes,
				&manifest
			) &&
			l3b_assignment_manifest_verify(
				config, manifest, manifest_bytes, digest
			);
		free(manifest);
		close(assignment_manifest_fd);
		if (!proved) {
			LOG(ERROR,
			    "l3b publisher_v2 assignment manifest does not "
			    "match this configuration");
			dataplane_config_free(config);
			return -1;
		}
		// The acknowledged digest is the identity the supervisor
		// sealed; the dataplane only transports it after proving its
		// own rows match.
		const bool acknowledged =
			l3b_assignment_manifest_ack(assignment_ack_fd, digest);
		close(assignment_ack_fd);
		if (!acknowledged) {
			LOG(ERROR,
			    "l3b publisher_v2 assignment acknowledgement was "
			    "not "
			    "written");
			dataplane_config_free(config);
			return -1;
		}
		l3b_publisher_v2_compose((uint32_t)config->worker_count);
		if (!l3b_publisher_v2_bootstrap()) {
			LOG(ERROR,
			    "failed to attach l3b publisher_v2 dataplane "
			    "authority");
			dataplane_config_free(config);
			return -1;
		}
	} else if (!l3b_guest_bootstrap()) {
		LOG(ERROR, "failed to attach l3b guest dataplane authority");
		dataplane_config_free(config);
		return -1;
	}

	// Zeroed up front: the v1 path leaves the v2 fields at zero, so a
	// worker reads them as "no roster, no stop on request" without any v2
	// code having run.
	struct dataplane dataplane = {0};

	LOG(INFO, "initialize dataplane");
	// FIXME: dataplane error handling
	rc = dataplane_init(&dataplane, argv[0], config);
	if (rc != 0) {
		LOG(ERROR, "failed to initialize dataplane");
		if (!l3b_publisher_v2_shutdown()) {
			LOG(ERROR,
			    "failed to release the l3b publisher_v2 dataplane "
			    "authority");
		}
		return -1;
	}

	if (v2_requested) {
		// The v2 workers leave on the stop request and mark themselves
		// in the roster; a v1 worker keeps running until the process is
		// signalled.
		dataplane_set_stop_on_request(&dataplane, true);
		dataplane_bind_publisher_v2_roster(
			&dataplane,
			l3b_publisher_v2_roster_record(),
			l3b_publisher_v2_roster_workers()
		);
	}

	// The stop handler belongs to the v2 participant only: v1 keeps its
	// original blocking stop, where the process is signalled from outside.
	if (v2_requested && (signal(SIGTERM, request_stop) == SIG_ERR ||
			     signal(SIGINT, request_stop) == SIG_ERR)) {
		LOG(ERROR, "failed to install the dataplane stop handler");
		if (!l3b_publisher_v2_shutdown()) {
			LOG(ERROR,
			    "failed to release the l3b publisher_v2 dataplane "
			    "authority");
		}
		dataplane_config_free(config);
		return -1;
	}

	LOG(INFO, "start dataplane");
	rc = dataplane_start(&dataplane);
	if (rc != 0) {
		LOG(ERROR, "failed to start dataplane");
		// Only the v2 launch has workers that stop on request. A v1
		// failed start keeps its original behaviour: no stop call, just
		// the exit.
		if (v2_requested) {
			dataplane_stop(&dataplane);
		}
		if (v2_requested && !l3b_publisher_v2_shutdown()) {
			LOG(ERROR,
			    "failed to release the l3b publisher_v2 dataplane "
			    "authority");
		}
		return -1;
	}

	if (v2_requested) {
		// The workers are started: this is the readiness the control
		// plane waits for before it opens its writer, and a failed
		// init/start never reaches it.
		// A returned pthread_create does not mean the thread was
		// scheduled yet, so the roster is given a bounded chance to
		// fill before a healthy launch is called incomplete.
		bool ready = false;
		for (unsigned attempt = 0; attempt < 200; ++attempt) {
			if (l3b_publisher_v2_ready()) {
				ready = true;
				break;
			}
			usleep(10000);
		}
		if (!ready) {
			// A composition that did not come up cannot serve the
			// cohort: the run is stopped here rather than admitted
			// as a partial one.
			LOG(ERROR,
			    "l3b publisher_v2 roster is incomplete; stopping");
			dataplane_stop(&dataplane);
			if (!l3b_publisher_v2_shutdown()) {
				LOG(ERROR,
				    "failed to release the l3b publisher_v2 "
				    "dataplane authority");
			}
			dataplane_config_free(config);
			return -1;
		}
		LOG(INFO, "wait dataplane");
		while (!stop_requested) {
			usleep(100000);
		}
	}
	dataplane_stop(&dataplane);
	LOG(INFO, "dataplane is stopped");

	if (v2_requested) {
		// The participant leaves its slot and releases the mapping only
		// after every worker that could use it has ended. A failed
		// release is not a normal exit.
		if (!l3b_publisher_v2_shutdown()) {
			LOG(ERROR,
			    "failed to release the l3b publisher_v2 dataplane "
			    "authority");
			dataplane_config_free(config);
			return -1;
		}
	}

	LOG(INFO, "deallocate dataplane");
	dataplane_config_free(config);
	return 0;
}
