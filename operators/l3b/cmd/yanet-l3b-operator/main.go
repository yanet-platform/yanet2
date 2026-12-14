package main

import (
	"fmt"
	"os"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/operators/l3b"
)

func main() {
	if err := operator.Run("yanet-l3b-operator", "Reconcile L3B VIPs with the local desired snapshot", l3boperator.NewOperator); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
