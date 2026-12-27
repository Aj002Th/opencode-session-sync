// Package cli implements the opencode-sync command line interface.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/apiclient"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

type options struct {
	dataDir string
	server  string
	token   string
}

func defaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("OPENCODE_SYNC_DATA_DIR")); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "opencode-sync")
	}
	return filepath.Join(".", ".opencode-sync")
}

// Execute runs the CLI with args and writes output to stdout and stderr. It
// returns the process exit code.
func Execute(args []string, stdout, stderr io.Writer) int {
	cmd := newRootCmd(stdout, stderr)
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func newRootCmd(stdout, stderr io.Writer) *cobra.Command {
	opts := &options{
		dataDir: defaultDataDir(),
		server:  strings.TrimSpace(os.Getenv("OPENCODE_SYNC_SERVER")),
		token:   strings.TrimSpace(os.Getenv("OPENCODE_SYNC_TOKEN")),
	}

	root := &cobra.Command{
		Use:           "opencode-sync",
		Short:         "Archive, search, and restore OpenCode sessions across machines",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().StringVar(&opts.dataDir, "data-dir", opts.dataDir, "data directory (default $OPENCODE_SYNC_DATA_DIR or ~/.local/share/opencode-sync)")
	root.PersistentFlags().StringVar(&opts.server, "server", opts.server, "sync server base URL (default $OPENCODE_SYNC_SERVER)")
	root.PersistentFlags().StringVar(&opts.token, "token", opts.token, "server API token (default $OPENCODE_SYNC_TOKEN)")

	root.AddCommand(
		newServerCmd(stderr),
		newAgentCmd(),
		newMachinesCmd(opts, stdout),
		newTokensCmd(opts, stdout),
		newRepoCmd(opts, stdout),
		newSessionsCmd(opts, stdout),
		newRestoreCmd(opts, stdout, stderr),
		newDoctorCmd(opts, stdout),
		newMCPCmd(opts),
	)
	return root
}

func (o *options) newClient() (*apiclient.Client, error) {
	server := strings.TrimSpace(o.server)
	if server == "" {
		return nil, fmt.Errorf("server URL is required: pass --server or set OPENCODE_SYNC_SERVER")
	}
	token := strings.TrimSpace(o.token)
	if token == "" {
		return nil, fmt.Errorf("API token is required: pass --token or set OPENCODE_SYNC_TOKEN")
	}
	return &apiclient.Client{BaseURL: server, Token: token}, nil
}

func newSessionsCmd(opts *options, stdout io.Writer) *cobra.Command {
	sessionsCmd := &cobra.Command{
		Use:   "sessions",
		Short: "List, search, and show archived sessions on a server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	var listHost string
	var listLimit int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List archived sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := opts.newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			sessions, err := client.ListSessions(ctx, listHost, listLimit)
			if err != nil {
				return err
			}
			names := machineDisplayNames(ctx, client)
			tw := newTabWriter(stdout)
			fmt.Fprintln(tw, "MACHINE\tSESSION_ID\tUPDATED\tMESSAGES\tTITLE")
			for _, s := range sessions {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
					machineLabel(names, s.MachineID),
					s.SessionID,
					formatMillis(s.TimeUpdated),
					s.MessageCount,
					s.Title,
				)
			}
			return tw.Flush()
		},
	}
	listCmd.Flags().StringVar(&listHost, "host", "", "machine name, hostname, or id")
	listCmd.Flags().IntVar(&listLimit, "limit", 0, "maximum number of sessions")

	var searchHost string
	searchCmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search archived message text",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := opts.newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			hits, err := client.Search(ctx, args[0], searchHost)
			if err != nil {
				return err
			}
			names := machineDisplayNames(ctx, client)
			tw := newTabWriter(stdout)
			fmt.Fprintln(tw, "MACHINE\tSESSION_ID\tTIME\tTEXT")
			for _, h := range hits {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
					machineLabel(names, h.MachineID),
					h.SessionID,
					formatMillis(h.TimeCreated),
					snippet(h.Text, 200),
				)
			}
			return tw.Flush()
		},
	}
	searchCmd.Flags().StringVar(&searchHost, "host", "", "machine name, hostname, or id")

	var showHost string
	showCmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Show a session summary and flattened messages",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := opts.newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			raw, hash, summary, err := client.RawSession(ctx, args[0], showHost)
			if err != nil {
				return err
			}
			doc, err := transfer.Parse(raw)
			if err != nil {
				return fmt.Errorf("parse archived session: %w", err)
			}

			sessionID := summary.SessionID
			if sessionID == "" {
				sessionID = doc.Info.ID
			}
			title := summary.Title
			if title == "" {
				title = doc.Info.Title
			}
			directory := summary.Directory
			if directory == "" {
				directory = doc.Info.Location.Directory
			}
			created := doc.Info.Time.Created
			if created == 0 {
				created = summary.TimeCreated
			}
			updated := doc.Info.Time.Updated
			if updated == 0 {
				updated = summary.TimeUpdated
			}
			model := modelLabel(doc.Info)
			if model == "-" && summary.ModelID != "" {
				if summary.ModelProvider != "" {
					model = summary.ModelProvider + "/" + summary.ModelID
				} else {
					model = summary.ModelID
				}
			}
			machineID := summary.MachineID
			names := machineDisplayNames(ctx, client)
			machine := machineID
			if machineID != "" {
				machine = machineLabel(names, machineID)
			}
			if hash == "" {
				hash = summary.LatestHash
			}

			flat, _ := doc.Flatten()
			fmt.Fprintf(stdout, "session_id: %s\n", sessionID)
			fmt.Fprintf(stdout, "title: %s\n", title)
			if machine != "" {
				fmt.Fprintf(stdout, "machine: %s\n", machine)
			}
			fmt.Fprintf(stdout, "directory: %s\n", directory)
			fmt.Fprintf(stdout, "created: %s\n", formatMillis(created))
			fmt.Fprintf(stdout, "updated: %s\n", formatMillis(updated))
			fmt.Fprintf(stdout, "model: %s\n", model)
			if hash != "" {
				fmt.Fprintf(stdout, "hash: %s\n", hash)
			}
			fmt.Fprintf(stdout, "messages: %d\n", len(flat))
			for _, m := range flat {
				prefix := m.Type
				if prefix == "" {
					prefix = "message"
				}
				text := m.Text
				if text == "" {
					text = "(empty)"
				}
				fmt.Fprintf(stdout, "\n[%s] %s\n", prefix, text)
			}
			return nil
		},
	}
	showCmd.Flags().StringVar(&showHost, "host", "", "machine name, hostname, or id")

	sessionsCmd.AddCommand(listCmd, searchCmd, showCmd)
	return sessionsCmd
}

func machineDisplayNames(ctx context.Context, client *apiclient.Client) map[string]string {
	names := map[string]string{}
	machines, err := client.Machines(ctx)
	if err != nil {
		return names
	}
	for _, m := range machines {
		if m.DisplayName != "" {
			names[m.MachineID] = m.DisplayName
		}
	}
	return names
}

func machineLabel(names map[string]string, machineID string) string {
	if name, ok := names[machineID]; ok && name != "" {
		return name
	}
	return machineID
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

func formatMillis(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func snippet(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "..."
	}
	return s
}

func modelLabel(info transfer.Info) string {
	if info.Model == nil {
		return "-"
	}
	provider, id := info.Model.ProviderID, info.Model.ID
	switch {
	case provider != "" && id != "":
		return provider + "/" + id
	case id != "":
		return id
	case provider != "":
		return provider
	default:
		return "-"
	}
}
