#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "common/test_assert.h"
#include "lib/counters/counter_pattern.h"
#include "lib/logging/log.h"

static int
expect_match(const char *pattern, const char *name, bool want) {
	struct counter_pattern_set compiled;
	char err[256] = {0};

	TEST_ASSERT(
		counter_pattern_set_compile(
			&compiled, &pattern, 1, err, sizeof(err)
		) == COUNTER_PATTERN_OK,
		"pattern '%s' did not compile: %s",
		pattern,
		err
	);

	bool got = counter_pattern_set_match(&compiled, name);
	counter_pattern_set_free(&compiled);

	TEST_ASSERT_EQUAL(
		got,
		want,
		"pattern '%s' vs name '%.*s'",
		pattern,
		COUNTER_NAME_LEN,
		name
	);

	return TEST_SUCCESS;
}

static int
test_glob_matching() {
	TEST_ASSERT_SUCCESS(
		expect_match("acl_no_match", "acl_no_match", true), "exact hit"
	);
	TEST_ASSERT_SUCCESS(
		expect_match("acl_no_match", "acl_no_match_extra", false),
		"exact must not match a longer name"
	);
	TEST_ASSERT_SUCCESS(
		expect_match("acl_*", "acl_sync_sent", true), "prefix hit"
	);
	TEST_ASSERT_SUCCESS(expect_match("acl_*", "rx", false), "prefix miss");
	TEST_ASSERT_SUCCESS(
		expect_match("*_drop", "input_drop", true), "suffix hit"
	);
	TEST_ASSERT_SUCCESS(
		expect_match("*_drop", "drop_input", false),
		"suffix must not match the literal elsewhere"
	);
	TEST_ASSERT_SUCCESS(
		expect_match("*_drop", "drop", false),
		"suffix must not match a name shorter than the literal"
	);
	TEST_ASSERT_SUCCESS(expect_match("*", "anything", true), "catch-all");

	return TEST_SUCCESS;
}

// Verifies that the byte bound is inclusive and a rejected set owns nothing.
static int
test_pattern_length_bound() {
	char text[COUNTER_PATTERN_MAX + 2];
	memset(text, 'a', sizeof(text) - 1);
	text[sizeof(text) - 1] = '\0';
	const char *patterns[] = {text};
	struct counter_pattern_set set;
	char error[256] = {0};
	TEST_ASSERT_EQUAL(
		counter_pattern_set_compile(
			&set, patterns, 1, error, sizeof(error)
		),
		COUNTER_PATTERN_REJECTED,
		"overlong pattern was accepted"
	);
	TEST_ASSERT_NULL(set.patterns, "rejected set retained patterns");
	text[COUNTER_PATTERN_MAX] = '\0';
	TEST_ASSERT_EQUAL(
		counter_pattern_set_compile(
			&set, patterns, 1, error, sizeof(error)
		),
		COUNTER_PATTERN_OK,
		"pattern at the limit was rejected: %s",
		error
	);
	counter_pattern_set_free(&set);
	return TEST_SUCCESS;
}

// Verifies that libc globs match and nonterminated names are read within
// bounds.
static int
test_libc_globs() {
	struct {
		const char *pattern;
		const char *name;
		bool matched;
	} cases[] = {
		{"?", "x", true},
		{"[a-c]x", "bx", true},
		{"[!a]", "b", true},
		{"[[:digit:]]", "5", true},
		{"[", "[", true},
		{"[", "x", false},
		{"[/]", "/", false},
		{"*", "a/b", false},
		{"a/*", "a/b", true},
		{"*", ".hidden", true},
		{"rx\\*", "rx*", true},
		{"rx*rx", "rx", false},
	};
	int result = TEST_SUCCESS;
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		if (expect_match(
			    cases[idx].pattern,
			    cases[idx].name,
			    cases[idx].matched
		    ) != TEST_SUCCESS) {
			result = TEST_FAILED;
			break;
		}
	}
	TEST_ASSERT_SUCCESS(result, "libc glob contract");
	char bounded[COUNTER_NAME_LEN];
	memset(bounded, 'x', sizeof(bounded));
	TEST_ASSERT_SUCCESS(
		expect_match("*", bounded, true), "bounded nonterminated name"
	);
	return TEST_SUCCESS;
}

static int
test_pattern_set() {
	struct counter_pattern_set set;
	char err[256] = {0};
	const char *patterns[] = {"acl_*", "rule 7"};

	TEST_ASSERT(
		counter_pattern_set_compile(
			&set, patterns, 2, err, sizeof(err)
		) == COUNTER_PATTERN_OK,
		"set did not compile: %s",
		err
	);
	TEST_ASSERT(
		counter_pattern_set_match(&set, "acl_no_match"), "first pattern"
	);
	TEST_ASSERT(
		counter_pattern_set_match(&set, "rule 7"), "second pattern"
	);
	TEST_ASSERT(!counter_pattern_set_match(&set, "rx"), "neither pattern");
	counter_pattern_set_free(&set);

	TEST_ASSERT(
		counter_pattern_set_compile(&set, NULL, 0, err, sizeof(err)) ==
			COUNTER_PATTERN_OK,
		"empty set did not compile"
	);
	TEST_ASSERT(
		!counter_pattern_set_match(&set, "rx"),
		"an empty set must select nothing"
	);
	counter_pattern_set_free(&set);

	counter_pattern_set_match_all(&set);
	TEST_ASSERT(
		counter_pattern_set_match(&set, "anything"),
		"match_all must select everything"
	);
	counter_pattern_set_free(&set);

	return TEST_SUCCESS;
}

static int
test_pattern_set_partial_failure() {
	char toolong[COUNTER_PATTERN_MAX + 32];
	memset(toolong, 'a', sizeof(toolong) - 1);
	toolong[sizeof(toolong) - 1] = '\0';

	const char *patterns[] = {"*", toolong};

	struct counter_pattern_set set;
	char err[256] = {0};

	TEST_ASSERT(
		counter_pattern_set_compile(
			&set, patterns, 2, err, sizeof(err)
		) == COUNTER_PATTERN_REJECTED,
		"overlong pattern was accepted"
	);
	TEST_ASSERT_STR_CONTAINS(
		err, "longer than", "error should cite the length limit"
	);
	TEST_ASSERT_NULL(
		set.patterns, "a failed compile must leave nothing allocated"
	);

	patterns[1] = NULL;
	TEST_ASSERT_EQUAL(
		counter_pattern_set_compile(
			&set, patterns, 2, err, sizeof(err)
		),
		COUNTER_PATTERN_REJECTED,
		"NULL pattern was accepted"
	);
	TEST_ASSERT_NULL(set.patterns, "a NULL pattern must release the set");
	TEST_ASSERT_EQUAL(
		counter_pattern_set_compile(
			&set, NULL, SIZE_MAX, err, sizeof(err)
		),
		COUNTER_PATTERN_REJECTED,
		"NULL array must be rejected before attempting allocation"
	);
	TEST_ASSERT_NULL(set.patterns, "a NULL array must release the set");

	return TEST_SUCCESS;
}

int
main() {
	log_enable_name("debug");

	size_t tests_count = 0;
	size_t tests_failed = 0;

	struct {
		const char *name;
		int (*run)();
	} tests[] = {
		{"glob_matching", test_glob_matching},
		{"pattern_length_bound", test_pattern_length_bound},
		{"libc_globs", test_libc_globs},
		{"pattern_set", test_pattern_set},
		{"pattern_set_partial_failure", test_pattern_set_partial_failure
		},
	};

	for (size_t idx = 0; idx < sizeof(tests) / sizeof(tests[0]); ++idx) {
		++tests_count;
		if (tests[idx].run() != TEST_SUCCESS) {
			++tests_failed;
			LOG(ERROR, "%s failed", tests[idx].name);
		}
	}

	if (tests_failed != 0) {
		LOG(ERROR, "%zu/%zu tests failed", tests_failed, tests_count);
		return 1;
	}

	LOG(INFO, "all %zu tests passed", tests_count);

	return 0;
}
