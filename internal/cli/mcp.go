package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/mcpbridge"
)

func newMCPCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve the remote sync MCP endpoint over stdio for stdio-only MCP clients",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serverURL := strings.TrimSpace(opts.server)
			if serverURL == "" {
				return fmt.Errorf("server URL is required: pass --server or set OPENCODE_SYNC_SERVER")
			}
			token := strings.TrimSpace(opts.token)
			if token == "" {
				return fmt.Errorf("API token is required: pass --token or set OPENCODE_SYNC_TOKEN")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			bridge, err := mcpbridge.New(ctx, serverURL, token)
			if err != nil {
				return err
			}
			defer bridge.Close()

			if err := bridge.Server.Run(ctx, &mcp.StdioTransport{}); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			return nil
		},
	}
}
