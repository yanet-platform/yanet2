#include <errno.h>
#include <fcntl.h>
#include <getopt.h>
#include <limits.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <unistd.h>

#include <rte_common.h>
#include <rte_cpuflags.h>
#include <rte_version.h>

#include "assignment_manifest.h"
#include "common/buildinfo.h"
#include "config.h"
#include "dataplane.h"
#include "l3b_guest.h"
#include "l3b_runtime.h"
#include "lib/dataplane/module/module.h"
#include "lib/logging/log.h"
#include "yanet_build_stamp.h"

static struct l3b_dp_runtime *l3b_active_runtime;

enum {
	option_config_fd = 256,
	option_assignment_prefix,
	option_assignment_manifest_fd,
	option_assignment_ack_fd,
};

static int
parse_descriptor(const char *value, int *descriptor) {
	char *end = NULL;
	errno = 0;
	const long parsed = strtol(value, &end, 10);
	if (errno != 0 || end == value || *end != '\0' || parsed < 0 ||
	    parsed > INT_MAX) {
		return -1;
	}
	*descriptor = (int)parsed;
	return 0;
}

static FILE *
open_sealed_config(int descriptor) {
	struct stat info;
	const int required_seals =
		F_SEAL_GROW | F_SEAL_SHRINK | F_SEAL_WRITE | F_SEAL_SEAL;
	const int seals = fcntl(descriptor, F_GET_SEALS);
	if (seals < 0 || (seals & required_seals) != required_seals ||
	    fstat(descriptor, &info) != 0 || !S_ISREG(info.st_mode) ||
	    lseek(descriptor, 0, SEEK_SET) != 0) {
		return NULL;
	}
	return fdopen(descriptor, "r");
}

static int
write_all(int descriptor, const uint8_t *data, size_t bytes) {
	size_t written = 0;
	while (written < bytes) {
		const ssize_t count =
			write(descriptor, data + written, bytes - written);
		if (count < 0 && errno == EINTR) {
			continue;
		}
		if (count <= 0) {
			return -1;
		}
		written += (size_t)count;
	}
	return 0;
}

bool
l3b_dataplane_prepare_policy_slot(
	uint64_t worker_index,
	const char *name,
	struct l3b_policy_read_slot *slot
) {
	// The launch mode is fixed before config delivery starts; only the
	// runtime mode can provision an authority-backed binding here.
	if (l3b_active_runtime == NULL) {
		*slot = (struct l3b_policy_read_slot){
			.state = L3B_POLICY_SLOT_ABSENT,
		};
		return true;
	}
	return l3b_runtime_prepare_policy_slot(
		l3b_active_runtime, worker_index, name, slot
	);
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
	printf("      --config-fd FD  Sealed configuration descriptor\n");
	printf("      --assignment-prefix  Emit the assignment manifest "
	       "prefix\n");
	printf("      --assignment-manifest-fd FD  Sealed assignment "
	       "manifest\n");
	printf("      --assignment-ack-fd FD  Assignment proof channel\n");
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
		{"config-fd", required_argument, 0, option_config_fd},
		{"assignment-prefix", no_argument, 0, option_assignment_prefix},
		{"assignment-manifest-fd",
		 required_argument,
		 0,
		 option_assignment_manifest_fd},
		{"assignment-ack-fd",
		 required_argument,
		 0,
		 option_assignment_ack_fd},
		{"l3b-runtime", required_argument, 0, 'R'},
		{"version", no_argument, 0, 'v'},
		{"help", no_argument, 0, 'h'},
		{0, 0, 0, 0}
	};

	const char *config_path = NULL;
	int config_descriptor = -1;
	int assignment_manifest_descriptor = -1;
	int assignment_ack_descriptor = -1;
	bool assignment_prefix = false;
	char *runtime_profile = NULL;
	struct l3b_dp_runtime runtime = {0};

	int opt;
	while ((opt = getopt_long(argc, argv, "c:vh", long_options, NULL)) !=
	       -1) {
		switch (opt) {
		case option_config_fd:
			if (parse_descriptor(optarg, &config_descriptor) != 0) {
				fprintf(stderr,
					"invalid configuration descriptor\n");
				return -1;
			}
			break;
		case option_assignment_prefix:
			assignment_prefix = true;
			break;
		case option_assignment_manifest_fd:
			if (parse_descriptor(
				    optarg, &assignment_manifest_descriptor
			    ) != 0) {
				fprintf(stderr,
					"invalid assignment manifest "
					"descriptor\n");
				return -1;
			}
			break;
		case option_assignment_ack_fd:
			if (parse_descriptor(
				    optarg, &assignment_ack_descriptor
			    ) != 0) {
				fprintf(
					stderr,
					"invalid assignment proof descriptor\n"
				);
				return -1;
			}
			break;
		case 'R':
			runtime_profile = optarg;
			break;
		case 'c':
			config_path = optarg;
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

	// Fall back to the positional CONFIG_PATH argument for backward
	// compatibility when -c/--config is not provided.
	if (config_path == NULL && config_descriptor < 0) {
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
	if ((config_path != NULL && config_descriptor >= 0) ||
	    (assignment_prefix &&
	     (config_descriptor < 0 || runtime_profile != NULL ||
	      assignment_manifest_descriptor >= 0 ||
	      assignment_ack_descriptor >= 0)) ||
	    ((assignment_manifest_descriptor >= 0) !=
	     (assignment_ack_descriptor >= 0)) ||
	    (assignment_manifest_descriptor >= 0 &&
	     (config_descriptor < 0 || runtime_profile == NULL))) {
		fprintf(stderr, "invalid descriptor mode combination\n");
		return -1;
	}

	// Runtime shutdown must reach the closed gate before any thread exits.
	if (runtime_profile != NULL) {
		sigset_t signals;
		if (sigemptyset(&signals) != 0 ||
		    sigaddset(&signals, SIGTERM) != 0 ||
		    sigaddset(&signals, SIGINT) != 0 ||
		    sigprocmask(SIG_BLOCK, &signals, NULL) != 0) {
			perror("failed to block l3b runtime shutdown signals");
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
	FILE *config_file = config_descriptor >= 0
				    ? open_sealed_config(config_descriptor)
				    : fopen(config_path, "r");
	if (config_file == NULL) {
		if (config_descriptor >= 0) {
			fprintf(stderr,
				"failed to open sealed dataplane "
				"configuration\n");
		} else {
			fprintf(stderr,
				"failed to open dataplane configuration: %s\n",
				config_path);
		}
		return -1;
	}
	int rc = dataplane_config_init(config_file, &config);
	fclose(config_file);
	if (rc) {
		fprintf(stderr, "invalid dataplane configuration\n");
		return -1;
	}
	if (assignment_prefix) {
		uint8_t *prefix = NULL;
		uint32_t prefix_bytes = 0;
		rc = dataplane_config_encode_worker_assignment_manifest_prefix(
			config, &prefix, &prefix_bytes
		);
		if (rc == 0) {
			rc = write_all(STDOUT_FILENO, prefix, prefix_bytes);
		}
		free(prefix);
		dataplane_config_free(config);
		return rc == 0 ? 0 : -1;
	}

	uint8_t assignment_digest[32];
	if (assignment_manifest_descriptor >= 0 &&
	    dataplane_worker_assignment_manifest_match(
		    config, assignment_manifest_descriptor, assignment_digest
	    ) != 0) {
		fprintf(stderr,
			"assignment manifest does not match configuration\n");
		dataplane_config_free(config);
		return -1;
	}
	if (assignment_manifest_descriptor >= 0) {
		close(assignment_manifest_descriptor);
	}

	log_enable_name(config->loglevel);

	if (runtime_profile && !l3b_runtime_attach(&runtime, runtime_profile)) {
		LOG(ERROR, "l3b DP runtime attachment refused");
		return -1;
	}
	if (!runtime_profile && !l3b_guest_bootstrap()) {
		LOG(ERROR, "failed to attach l3b guest dataplane authority");
		dataplane_config_free(config);
		return -1;
	}

	// The statistics thread uses this storage until process exit.
	static struct dataplane dataplane;

	LOG(INFO, "initialize dataplane");
	// FIXME: dataplane error handling
	rc = dataplane_init(&dataplane, argv[0], config);
	if (rc != 0) {
		LOG(ERROR, "failed to initialize dataplane");
		return -1;
	}
	if (assignment_ack_descriptor >= 0 &&
	    !l3b_runtime_validate_workers(&runtime, &dataplane)) {
		LOG(ERROR, "l3b DP worker roster validation refused");
		return -1;
	}
	if (assignment_ack_descriptor >= 0) {
		if (dataplane_worker_assignment_manifest_acknowledge(
			    assignment_ack_descriptor, assignment_digest
		    ) != 0) {
			LOG(ERROR, "failed to acknowledge assignment manifest");
			return -1;
		}
		close(assignment_ack_descriptor);
	}

	LOG(INFO, "start dataplane");
	if (runtime_profile && !l3b_runtime_bind(&runtime, &dataplane)) {
		LOG(ERROR, "l3b DP worker registration refused");
		return -1;
	}
	if (runtime_profile) {
		l3b_active_runtime = &runtime;
	}
	rc = dataplane_start(&dataplane);
	if (rc != 0) {
		LOG(ERROR, "failed to start dataplane");
		for (uint32_t worker_index = 0;
		     worker_index < dataplane.worker_count;
		     ++worker_index) {
			dataplane_worker_request_stop(
				dataplane.workers + worker_index
			);
		}
		dataplane_stop(&dataplane);
		if (runtime_profile) {
			l3b_runtime_drain_unstarted(&runtime, &dataplane);
		}
		l3b_active_runtime = NULL;
		if (runtime_profile) {
			l3b_runtime_leave(&runtime);
			munmap((void *)runtime.view.layout,
			       runtime.profile.mapping_bytes);
		}
		return -1;
	}

	LOG(INFO, "wait dataplane");
	if (runtime_profile) {
		for (uint32_t worker_index = 0;
		     worker_index < dataplane.worker_count;
		     ++worker_index) {
			dataplane_worker_stop(dataplane.workers + worker_index);
		}
		l3b_runtime_wait_peer_drain(&runtime);
	}
	dataplane_stop(&dataplane);
	l3b_active_runtime = NULL;
	LOG(INFO, "dataplane is stopped");
	if (runtime_profile) {
		l3b_runtime_leave(&runtime);
		if (munmap((void *)runtime.view.layout,
			   runtime.profile.mapping_bytes) != 0) {
			LOG(ERROR, "failed to unmap l3b dataplane authority");
			dataplane_config_free(config);
			return -1;
		}
	}

	LOG(INFO, "deallocate dataplane");
	dataplane_config_free(config);
	return 0;
}
