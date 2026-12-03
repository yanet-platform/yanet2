package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/common/go/debugserver"
	"github.com/yanet-platform/yanet2/common/go/logging"
	"github.com/yanet-platform/yanet2/common/go/logging/clog"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xcmd"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/yncp"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

var cmd Cmd

// Cmd is the command line arguments.
type Cmd struct {
	// ConfigPath is the path to the configuration file.
	ConfigPath string
}

var rootCmd = &cobra.Command{
	Use:     "yanet-controlplane-director",
	Short:   "YANET API Gateway and director",
	Version: yncp.Version(),
	Run: func(rawCmd *cobra.Command, args []string) {
		if err := run(cmd); err != nil {
			if errors.Is(err, xcmd.Interrupted{}) {
				return
			}

			fmt.Printf("ERROR: %v\n", err)
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.Flags().StringVarP(&cmd.ConfigPath, "config", "c", "", "Path to the configuration file (required)")
	rootCmd.MarkFlagRequired("config")
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Printf("ERROR: %v\n", err)
		os.Exit(1)
	}
}

func run(cmd Cmd) error {
	// Unknown keys are ignored so that a config extended for a newer release
	// still loads on an older one during a rolling cluster upgrade.
	cfg, err := xcfg.LoadConfig[yncp.Config](cmd.ConfigPath, xcfg.WithEnv())
	if err != nil {
		if errors.Is(err, bundle.ErrPublisherV2BackendRequired) {
			return bundle.ErrPublisherV2BackendRequired
		}
		return fmt.Errorf("failed to load config: %w", err)
	}

	log, atomicLevel, err := logging.Init(&cfg.Logging)
	if err != nil {
		return fmt.Errorf("failed to initialize logging: %w", err)
	}
	defer log.Sync()

	clog.Attach(log)
	clog.SetLevel(atomicLevel.Level())

	bootstrappedAuthority, err := l3b.BootstrapGuestAuthority()
	if err != nil {
		return fmt.Errorf("failed to attach l3b guest authority: %w", err)
	}
	if bootstrappedAuthority {
		log.Info("attached l3b guest authority")
		log.Info("published empty l3b guest catalogue")
	}

	director, err := yncp.NewDirector(cfg,
		yncp.WithLog(log),
		yncp.WithAtomicLogLevel(&atomicLevel),
		yncp.WithLogLevelObserver(clog.SetLevel),
	)
	if err != nil {
		return fmt.Errorf("failed to create director: %w", err)
	}
	defer func() {
		if err := director.Close(); err != nil {
			log.Warn("failed to close director", zap.Error(err))
		}
	}()

	ctx := context.Background()
	wg, ctx := errgroup.WithContext(ctx)
	wg.Go(func() error {
		return director.Run(ctx)
	})
	debugServer := debugserver.NewServer(&cfg.Debug, debugserver.WithLog(log))
	wg.Go(func() error {
		return debugServer.Run(ctx)
	})
	wg.Go(func() error {
		err := xcmd.WaitInterrupted(ctx)
		log.Info("caught signal", zap.Error(err))
		return err
	})

	return wg.Wait()
}
