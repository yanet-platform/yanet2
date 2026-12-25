package main

import (
	"fmt"
	"os"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/operators/acl"
)

func factory(config *acloperator.Config, log *zap.Logger) (operator.Runnable, error) {
	return acloperator.NewOperator(config, acloperator.WithLog(log))
}

func main() {
	if err := operator.Run("yanet-acl-operator", "Apply L3B Service policies", factory); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
