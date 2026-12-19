/**
 * @file classify.h
 * @brief Shared constants of the classification library.
 *
 * The library models a classification as explicitly composed attribute
 * classifiers joined through named value tables and decoded through
 * named value lines. A consumer defines its own classifier struct with
 * one named field per attribute it classifies by, the control plane
 * builds each field, and the dataplane joins the field classes with the
 * query helpers. Everything a classification consists of lives in a
 * consumer defined field, so its ownership is documented by each
 * consumer.
 */

#pragma once

#include <stdint.h>

#define CLASSIFY_RULE_INVALID (uint32_t)0xffffffff
#ifndef FILTER_RULE_INVALID
#define FILTER_RULE_INVALID CLASSIFY_RULE_INVALID
#endif

/*
 * Group of rules sharing the exact same attribute value inside one
 * attribute; identifies no group.
 */
#define FILTER_GROUP_INVALID (uint32_t)0xffffffff

/*
 * Yields the key bytes of the item at an index of a batch.
 *
 * The longest prefix match batch lookups of the network classifiers take
 * one, so a consumer classifies straight out of where its addresses lie
 * instead of gathering them into an array first. The library stays
 * ignorant of the items: the keys are whatever the consumer's getter
 * reads them from.
 */
typedef const uint8_t *(*classify_key_get)(const void *keys, uint32_t idx);
