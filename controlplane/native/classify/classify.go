//go:build linux && (amd64 || arm64)

// Package classify compiles the attributes of a ruleset into the
// classifier tables the dataplane reads, without cgo.
//
// Only the artefacts a consumer embeds in its configuration go to shared
// memory, in C's structures and under named memory contexts, so C's
// lookups read them. The groups of equal rules, the region refinement and
// the stage a join consumes live in the Go heap.
//
// A compile refuses input the tables cannot hold, or that would panic in
// Go, before it allocates anything, but for the IPv6 class limit the sweep
// meets. A compile or a commit that fails once it wrote shared memory frees
// what it took and leaves its artefact zeroed.
package classify

import "errors"

// ErrInvalidRule reports a ruleset the compile cannot take.
var ErrInvalidRule = errors.New("invalid classifier rule")

// InvalidGroup marks a rule outside the projection a ruleset spells
// (FILTER_GROUP_INVALID).
const InvalidGroup = ^uint32(0)

// InvalidRule marks a key no member rule matches (FILTER_RULE_INVALID).
const InvalidRule = ^uint32(0)

// none marks an absent number, of a class, a network or a row, wherever
// the package keeps one.
const none = ^uint32(0)
