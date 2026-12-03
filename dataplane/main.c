#include <getopt.h>
#include <signal.h>
#include <stdio.h>

#include <rte_common.h>
#include <rte_cpuflags.h>
#include <rte_version.h>

#include "common/buildinfo.h"
#include "config.h"
#include "dataplane.h"
#include "l3b_guest.h"
#include "l3b_runtime.h"
#include "lib/dataplane/module/module.h"
#include "lib/logging/log.h"
#include "yanet_build_stamp.h"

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
		{"l3b-runtime", required_argument, 0, 'R'},
		{"version", no_argument, 0, 'v'},
		{"help", no_argument, 0, 'h'},
		{0, 0, 0, 0}
	};

	const char *config_path = NULL;
	char *runtime_profile = NULL;
	struct l3b_dp_runtime runtime = {0};

	int opt;
	while ((opt = getopt_long(argc, argv, "c:vh", long_options, NULL)) !=
	       -1) {
		switch (opt) {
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
	if (config_path == NULL) {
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

	// Runtime shutdown is gate-driven so handled signals cannot bypass
	// drain.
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
	FILE *config_file = fopen(config_path, "r");
	if (config_file == NULL) {
		LOG(ERROR, "failed to open config file: %s", config_path);
		return -1;
	}
	LOG(INFO, "initialize the dataplane config");
	int rc = dataplane_config_init(config_file, &config);
	fclose(config_file);
	if (rc) {
		LOG(ERROR, "invalid config file: %s", config_path);
		return -1;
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

	static struct dataplane dataplane;

	LOG(INFO, "initialize dataplane");
	// FIXME: dataplane error handling
	rc = dataplane_init(&dataplane, argv[0], config);
	if (rc != 0) {
		LOG(ERROR, "failed to initialize dataplane");
		return -1;
	}

	LOG(INFO, "start dataplane");
	if (runtime_profile && !l3b_runtime_bind(&runtime, &dataplane)) {
		LOG(ERROR, "l3b DP worker registration refused");
		return -1;
	}
	rc = dataplane_start(&dataplane);
	if (rc != 0) {
		LOG(ERROR, "failed to start dataplane");
		for (uint32_t wrk_idx = 0; wrk_idx < dataplane.worker_count;
		     ++wrk_idx) {
			dataplane_worker_request_stop(
				dataplane.workers + wrk_idx
			);
		}
		dataplane_stop(&dataplane);
		if (runtime_profile) {
			l3b_runtime_leave(&runtime);
			munmap((void *)runtime.view.layout,
			       runtime.profile.mapping_bytes);
		}
		return -1;
	}

	LOG(INFO, "wait dataplane");
	if (runtime_profile) {
		for (uint32_t wrk_idx = 0; wrk_idx < dataplane.worker_count;
		     ++wrk_idx) {
			dataplane_worker_stop(dataplane.workers + wrk_idx);
		}
		l3b_runtime_wait_peer_drain(&runtime);
	}
	dataplane_stop(&dataplane);
	LOG(INFO, "dataplane is stopped");
	if (runtime_profile) {
		l3b_runtime_leave(&runtime);
		munmap((void *)runtime.view.layout,
		       runtime.profile.mapping_bytes);
	}

	LOG(INFO, "deallocate dataplane");
	dataplane_config_free(config);
	return 0;
}
