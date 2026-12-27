package cli

import (
	"bytes"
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
			fromRef := strings.TrimSpace(from)
			raw, hash, summary, err := client.RawSession(ctx, sessionID, fromRef)
			if err != nil {
				return fmt.Errorf("fetch archived session %s: %w", sessionID, err)
			}
			doc, err := transfer.Parse(raw)
			if err != nil {
				return fmt.Errorf("parse archived session %s: %w", sessionID, err)
			}

			effectiveLocation := doc.Info.Location.Directory
			if trimmedLocation := strings.TrimSpace(location); trimmedLocation != "" {
				effectiveLocation = trimmedLocation
			}

			oc, err := opencodeForRestore(toTarget, password, serviceJSON)
			if err != nil {
				return err
			}

			// Prefer the canonical machine_id from the server summary; fall
			// back to the --from reference only when the summary lacks it.
			machine := strings.TrimSpace(summary.MachineID)
			if machine == "" {
				machine = fromRef
			}

			imported, importErr := oc.Import(ctx, json.RawMessage(raw), effectiveLocation)
			if importErr != nil {
				audit := apiclient.RestoreRequest{
					SessionID: sessionID,
					Machine:   machine,
					Hash:      hash,
					ToTarget:  toTarget,
					Result:    "error: " + importErr.Error(),
				}
				if err := client.RecordRestore(ctx, audit); err != nil {
					fmt.Fprintf(stderr, "warning: record restore audit failed: %v\n", err)
				}
				restoreErr := fmt.Errorf("restore session %s to %s: %w", sessionID, toTarget, importErr)
				if parentID := strings.TrimSpace(doc.Info.ParentID); parentID != "" {
					restoreErr = fmt.Errorf("%w\nhint: parent session %q must be restored first", restoreErr, parentID)
				}
				return restoreErr
			}

			fmt.Fprintf(stdout, "restored %s to %s (location: %s)\n", sessionID, toTarget, effectiveLocation)
			printImportSummary(stdout, imported)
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

func printImportSummary(stdout io.Writer, imported json.RawMessage) {
	trimmed := bytes.TrimSpace(imported)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}
	var summary struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		ParentID string `json:"parentID"`
		Info     *struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			ParentID string `json:"parentID"`
		} `json:"info"`
	}
	if err := json.Unmarshal(trimmed, &summary); err != nil {
		return
	}
	id, title, parentID := summary.ID, summary.Title, summary.ParentID
	if summary.Info != nil {
		if id == "" {
			id = summary.Info.ID
		}
		if title == "" {
			title = summary.Info.Title
		}
		if parentID == "" {
			parentID = summary.Info.ParentID
		}
	}
	if id != "" {
		fmt.Fprintf(stdout, "target_id: %s\n", id)
	}
	if title != "" {
		fmt.Fprintf(stdout, "target_title: %s\n", title)
	}
	if parentID != "" {
		fmt.Fprintf(stdout, "target_parent_id: %s\n", parentID)
	}
}

func opencodeForRestore(target, password, serviceJSON string) (*opencode.Client, error) {
	if target == "local" {
		return opencode.NewFromServiceJSON(serviceJSON, "")
	}
	return opencode.New(target, password), nil
}
