package main

import (
	"context"
	"encoding/hex"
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
	ConfigPath           string
	RequireL3BPublisher  bool
	AssignmentManifestFD int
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
	rootCmd.Flags().BoolVar(&cmd.RequireL3BPublisher, "require-l3b-publisher", false, "Require an explicit l3b publisher assignment and launch backing")
	rootCmd.Flags().IntVar(&cmd.AssignmentManifestFD, "assignment-manifest-fd", -1, "Sealed l3b worker assignment manifest descriptor")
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
		return fmt.Errorf("failed to load config: %w", err)
	}

	log, atomicLevel, err := logging.Init(&cfg.Logging)
	if err != nil {
		return fmt.Errorf("failed to initialize logging: %w", err)
	}
	defer log.Sync()

	clog.Attach(log)
	clog.SetLevel(atomicLevel.Level())

	options := []yncp.DirectorOption{yncp.WithLog(log), yncp.WithAtomicLogLevel(&atomicLevel), yncp.WithLogLevelObserver(clog.SetLevel)}
	var backing *os.File
	var assignmentManifest *l3b.PublisherAssignmentManifest
	if module := cfg.Modules.L3B.Unwrap(); module != nil && module.Publisher != nil {
		if cmd.RequireL3BPublisher && cmd.AssignmentManifestFD < 0 {
			return errors.New("missing required l3b worker assignment manifest")
		}
		if cmd.AssignmentManifestFD >= 0 {
			manifest, err := l3b.ReceivePublisherAssignmentManifest(
				cmd.AssignmentManifestFD,
				module.Publisher.Profile.Guards,
			)
			if err != nil {
				return fmt.Errorf("receive l3b worker assignments: %w", err)
			}
			log.Info(
				"verified l3b worker assignment manifest",
				zap.Int("workers", len(manifest.Workers)),
				zap.String("digest", hex.EncodeToString(manifest.Digest[:])),
			)
			assignmentManifest = &manifest
		}
		var incarnation uint64
		backing, incarnation, err = l3b.ReceivePublisherBacking()
		if err != nil {
			return fmt.Errorf("receive l3b publisher launch: %w", err)
		}
		options = append(options, yncp.WithBundleOption(bundle.WithL3BPublisher(backing, incarnation, assignmentManifest)))
	} else {
		if cmd.AssignmentManifestFD >= 0 {
			return errors.New("l3b worker assignment manifest has no publisher assignment")
		}
		if cmd.RequireL3BPublisher {
			return errors.New("missing required l3b publisher assignment")
		}
		bootstrappedAuthority, err := l3b.BootstrapGuestAuthority()
		if err != nil {
			return fmt.Errorf("failed to attach l3b guest authority: %w", err)
		}
		if bootstrappedAuthority {
			log.Info("attached l3b guest authority")
			log.Info("published empty l3b guest catalogue")
		}
	}

	director, err := yncp.NewDirector(cfg, options...)
	if backing != nil {
		if closeErr := backing.Close(); closeErr != nil {
			if director != nil {
				closeErr = errors.Join(closeErr, director.Close())
			}
			return errors.Join(err, closeErr)
		}
	}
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
