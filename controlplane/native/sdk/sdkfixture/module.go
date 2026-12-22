//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"errors"
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
)

// ErrInvalidArgument marks a request no memory state satisfies: a part
// larger than the largest block, a range that ends before it starts, an
// index past its list, a key given twice.
var ErrInvalidArgument = errors.New("invalid argument")

// countValues is the count of values of a counter of one value.
const countValues = 1

// workerFieldError preserves the fixture's error category and the SDK cause.
func workerFieldError(field string, err error) error {
	if errors.Is(err, sdk.ErrInvalidArgument) {
		return fmt.Errorf("worker %s: %w: %w", field, ErrInvalidArgument, err)
	}
	return fmt.Errorf("worker %s: %w", field, err)
}
