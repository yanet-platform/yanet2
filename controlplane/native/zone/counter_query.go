//go:build linux && (amd64 || arm64)

package zone

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// ErrInvalidQuery reports invalid syntax or limits in a counter glob query.
var ErrInvalidQuery = errors.New("invalid counter query")

const (
	maxCounterQueryPatterns = 64
	maxCounterPatternBytes  = 512
)

// counterQuery holds patterns validated before shared-memory traversal.
type counterQuery []counterPattern

type counterPattern struct {
	Pattern string
	Literal bool
	Prefix  bool
}

func validateCounterQuery(query []string) (counterQuery, error) {
	if len(query) > maxCounterQueryPatterns {
		return nil, fmt.Errorf("%w: %d patterns, at most %d accepted", ErrInvalidQuery, len(query), maxCounterQueryPatterns)
	}
	patterns := make(counterQuery, 0, len(query))
	for idx, pattern := range query {
		if strings.IndexByte(pattern, 0) >= 0 {
			return nil, fmt.Errorf("%w: pattern %d contains a NUL byte", ErrInvalidQuery, idx)
		}
		if len(pattern) > maxCounterPatternBytes {
			return nil, fmt.Errorf("%w: pattern %d exceeds %d bytes", ErrInvalidQuery, idx, maxCounterPatternBytes)
		}
		_, err := path.Match(pattern, "")
		if err != nil {
			return nil, fmt.Errorf("%w: pattern %d: %w", ErrInvalidQuery, idx, err)
		}
		item := counterPattern{Pattern: pattern}
		// Literal names and simple prefixes need no per-name glob parsing.
		if strings.IndexAny(pattern, "*?[\\") < 0 {
			item.Literal = true
		} else if prefix, ok := strings.CutSuffix(pattern, "*"); ok && strings.IndexAny(prefix, "*?[\\") < 0 {
			item.Pattern, item.Prefix = prefix, true
		}
		patterns = append(patterns, item)
	}
	return patterns, nil
}

func (m counterQuery) Match(counter *layout.Counter) bool {
	if len(m) == 0 {
		return true
	}
	for _, pattern := range m {
		var matched bool
		length := len(pattern.Pattern)
		switch {
		case pattern.Literal:
			matched = length <= len(counter.Name) && string(counter.Name[:length]) == pattern.Pattern &&
				(length == len(counter.Name) || counter.Name[length] == 0)
		case pattern.Prefix:
			matched = length <= len(counter.Name) && string(counter.Name[:length]) == pattern.Pattern &&
				bytes.IndexByte(shm.Bytes(counter.Name[length:]), '/') < 0
		default:
			matched, _ = path.Match(pattern.Pattern, counterName(counter))
		}
		if matched {
			return true
		}
	}
	return false
}
