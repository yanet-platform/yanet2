package main

import (
	"fmt"
	"os"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/operators/l3b"
)

func factory(config *l3boperator.Config, log *zap.Logger) (operator.Runnable, error) {
	return l3boperator.NewOperator(config, l3boperator.WithLog(log))
}

func main() {
	if err := operator.Run("yanet-l3b-operator", "Reconcile L3B VIPs with the local desired snapshot", factory); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
