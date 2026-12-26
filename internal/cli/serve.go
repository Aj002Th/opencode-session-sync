package cli

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/agent"
	"github.com/Aj002Th/opencode-session-sync/internal/server"
)

func newServerCmd(stderr io.Writer) *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the sync server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath = strings.TrimSpace(configPath)
			if configPath == "" {
				return fmt.Errorf("--config is required: pass the path to server.yaml")
			}
			cfg, err := server.LoadConfig(configPath)
			if err != nil {
				return err
			}
			srv, err := server.New(cfg)
			if err != nil {
				return err
			}
			defer srv.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			hupCh := make(chan os.Signal, 1)
			signal.Notify(hupCh, syscall.SIGHUP)
			defer signal.Stop(hupCh)
			reloadDone := make(chan struct{})
			go func() {
				defer close(reloadDone)
				for {
					select {
					case <-ctx.Done():
						return
					case <-hupCh:
						if err := srv.ReloadFromFile(configPath); err != nil {
							fmt.Fprintf(stderr, "reload failed: %v\n", err)
						} else {
							fmt.Fprintln(stderr, "reload succeeded")
						}
					}
				}
			}()
			runErr := srv.Run(ctx)
			signal.Stop(hupCh)
			stop()
			<-reloadDone
			return runErr
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "path to server.yaml (required)")
	return cmd
}

func newAgentCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the push agent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath = strings.TrimSpace(configPath)
			if configPath == "" {
				return fmt.Errorf("--config is required: pass the path to agent.yaml")
			}
			cfg, err := agent.LoadConfig(configPath)
			if err != nil {
				return err
			}
			ag, err := agent.New(cfg)
			if err != nil {
				return err
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ag.Run(ctx)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "path to agent.yaml (required)")
	return cmd
}
