//go:build linux && (amd64 || arm64)

// Package decision compiles ACL class tuples into a first-match decision graph.
//
// For a fixed packet, the answer for any set of alternatives is the smallest
// matching rule index. A miss ranks after every rule. Splitting the set in
// two and taking the earlier answer gives the same result.
//
// The root selects a destination port row by device, protocol and source
// port. Each port selects a destination address row. Each destination
// selects a source address row whose entries are rule indices.
//
// At each split, wildcards contribute to every class. For example, if
// rule 7 matches any port and rule 3 matches port 80 from one source,
// the row for port 80 keeps rule 7 for all other matching sources.
//
// Alternatives sharing a class set form a group. A sparse group adds
// itself to its classes. A group covering more than half the field starts
// in every class and removes itself only from the classes it misses.
// Neighbouring classes with identical changes share the same answer.
//
// Candidates flow down from the root. Completed rows flow back up and
// share identical pages, even when different candidates produced them.
package decision

// Alternative covers one product of class sets.
//
// A rule can have several alternatives, all with the same original index.
// The position in the input slice only identifies an alternative.
type Alternative struct {
	RuleIndex uint32
	Match     [axes]ClassSet
}

// ClassSet lists unique classes within one field's domain.
//
// The zero value matches every class. An empty non-nil set matches none.
type ClassSet []uint32

// NewClassSet converts a list of distinct classes into a match condition.
//
// An absent list of classes covers nothing. Only a full list can turn
// into a wildcard.
func NewClassSet(values []uint32, count uint32) ClassSet {
	switch uint32(len(values)) {
	case 0:
		return ClassSet{}
	case count:
		return nil
	default:
		return values
	}
}

// IsAny reports whether the field is unrestricted.
func (m ClassSet) IsAny() bool { return m == nil }
