package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/apiclient"
	"github.com/Aj002Th/opencode-session-sync/internal/opencode"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

func newRestoreCmd(opts *options, stdout, stderr io.Writer) *cobra.Command {
	var from, to, location, password, serviceJSON string
	cmd := &cobra.Command{
		Use:   "restore <session-id>",
		Short: "Restore an archived session into a running OpenCode server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID := args[0]
			client, err := opts.newClient()
			if err != nil {
				return err
			}
			toTarget := strings.TrimSpace(to)
			if toTarget == "" {
				return fmt.Errorf("--to is required: pass local or an OpenCode URL")
			}

			ctx := cmd.Context()
			raw, hash, summary, err := client.RawSession(ctx, sessionID, from)
			if err != nil {
				return fmt.Errorf("fetch archived session %s: %w", sessionID, err)
			}
			doc, err := transfer.Parse(raw)
			if err != nil {
				return fmt.Errorf("parse archived session %s: %w", sessionID, err)
			}

			effectiveLocation := doc.Info.Location.Directory
			if location != "" {
				effectiveLocation = location
			}

			oc, err := opencodeForRestore(toTarget, password, serviceJSON)
			if err != nil {
				return err
			}

			machine := strings.TrimSpace(from)
			if machine == "" {
				machine = summary.MachineID
			}

			_, importErr := oc.Import(ctx, json.RawMessage(raw), effectiveLocation)
			if importErr != nil {
				audit := apiclient.RestoreRequest{
					SessionID: sessionID,
					Machine:   machine,
					Hash:      hash,
					ToTarget:  toTarget,
					Result:    "error: " + importErr.Error(),
				}
				// Audit is best effort; the import error is the important one.
				_ = client.RecordRestore(ctx, audit)
				return fmt.Errorf("restore session %s to %s: %w", sessionID, toTarget, importErr)
			}

			fmt.Fprintf(stdout, "restored %s to %s (location: %s)\n", sessionID, toTarget, effectiveLocation)
			audit := apiclient.RestoreRequest{
				SessionID: sessionID,
				Machine:   machine,
				Hash:      hash,
				ToTarget:  toTarget,
				Result:    "ok",
			}
			if err := client.RecordRestore(ctx, audit); err != nil {
				fmt.Fprintf(stderr, "warning: record restore audit failed: %v\n", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "source machine name, hostname, or id")
	cmd.Flags().StringVar(&to, "to", "local", "restore target: local or an OpenCode server URL")
	cmd.Flags().StringVar(&location, "location", "", "override session location.directory (defaults to archived directory)")
	cmd.Flags().StringVar(&password, "password", "", "OpenCode server password for a remote --to URL")
	cmd.Flags().StringVar(&serviceJSON, "service-json", "", "path to OpenCode service.json for local restore")
	return cmd
}

func opencodeForRestore(target, password, serviceJSON string) (*opencode.Client, error) {
	if target == "local" {
		return opencode.NewFromServiceJSON(serviceJSON, "")
	}
	return opencode.New(target, password), nil
}
