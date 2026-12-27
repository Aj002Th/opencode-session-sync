package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

func openState(dataDir string) (*state.State, error) {
	st, err := state.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	return st, nil
}

func newMachinesCmd(opts *options, stdout io.Writer) *cobra.Command {
	machinesCmd := &cobra.Command{
		Use:   "machines",
		Short: "Manage registered machines (default: list)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	var addName, addMode string
	addCmd := &cobra.Command{
		Use:   "add",
		Short: "Register a machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(addName)
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if addMode != "pull" && addMode != "push" && addMode != "both" {
				return fmt.Errorf("invalid --mode %q: must be pull, push, or both", addMode)
			}
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			m, err := st.AddMachine(name, addMode)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "machine_id: %s\nname: %s\n", m.MachineID, m.DisplayName)
			return nil
		},
	}
	addCmd.Flags().StringVar(&addName, "name", "", "machine display name (required)")
	addCmd.Flags().StringVar(&addMode, "mode", "push", "collection mode: pull, push, or both (observed ingest updates it automatically)")

	renameCmd := &cobra.Command{
		Use:   "rename <machine> <new-name>",
		Short: "Rename a machine",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			if err := st.RenameMachine(args[0], args[1]); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "renamed machine to %s\n", strings.TrimSpace(args[1]))
			return nil
		},
	}

	archiveCmd := &cobra.Command{
		Use:   "archive <machine>",
		Short: "Archive a machine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			if err := st.ArchiveMachine(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "archived machine %s\n", args[0])
			return nil
		},
	}

	mergeCmd := &cobra.Command{
		Use:   "merge <source> <target>",
		Short: "Merge a duplicate source machine into an active target machine",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			source, err := st.ResolveMachine(args[0])
			if err != nil {
				return err
			}
			target, err := st.ResolveMachine(args[1])
			if err != nil {
				return err
			}
			if source.MachineID == target.MachineID {
				return fmt.Errorf("source and target resolve to the same machine %q", source.MachineID)
			}
			if source.ArchivedAt != nil {
				return fmt.Errorf("source machine %q is archived", source.DisplayName)
			}
			if target.ArchivedAt != nil {
				return fmt.Errorf("target machine %q is archived", target.DisplayName)
			}

			repo, err := archive.Open(opts.dataDir)
			if err != nil {
				return fmt.Errorf("open archive: %w", err)
			}
			idx, err := index.Open(filepath.Join(opts.dataDir, "index.db"))
			if err != nil {
				return fmt.Errorf("open index: %w", err)
			}
			defer idx.Close()

			mergedSessions, err := idx.CountSessions(source.MachineID)
			if err != nil {
				return fmt.Errorf("count source sessions: %w", err)
			}
			at := time.Now().UnixMilli()
			if _, err := repo.AppendMerge(source.MachineID, target.MachineID, at); err != nil {
				return fmt.Errorf("append merge record: %w", err)
			}
			if err := idx.ApplyMerge(source.MachineID, target.MachineID); err != nil {
				return fmt.Errorf("merge manifest record was appended, but index merge failed (run `opencode-sync --data-dir %s repo rebuild`): %w", opts.dataDir, err)
			}
			if err := st.MergeMachines(source.MachineID, target.MachineID, at); err != nil {
				return fmt.Errorf("manifest and index merge succeeded, but state merge failed (inspect state for machine %s/%s and archive source manually if needed): %w", source.MachineID, target.MachineID, err)
			}
			targetSessions, err := idx.CountSessions(target.MachineID)
			if err != nil {
				return fmt.Errorf("count target sessions: %w", err)
			}
			fmt.Fprintf(stdout, "source_machine_id: %s\ntarget_machine_id: %s\nmerged_sessions: %d\ntarget_sessions: %d\n",
				source.MachineID, target.MachineID, mergedSessions, targetSessions)
			return nil
		},
	}

	var listAll bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List machines",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			machines, err := st.ListMachines(listAll)
			if err != nil {
				return err
			}
			tw := newTabWriter(stdout)
			fmt.Fprintln(tw, "NAME\tMACHINE_ID\tHOSTNAME\tMODE\tSTATUS\tLAST_SEEN\tLAST_ERROR")
			for _, m := range machines {
				lastSeen := "-"
				if m.LastSeenAt != nil {
					lastSeen = formatMillis(*m.LastSeenAt)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					m.DisplayName,
					m.MachineID,
					m.Hostname,
					m.Mode,
					machineStatus(m),
					lastSeen,
					m.LastError,
				)
			}
			return tw.Flush()
		},
	}
	listCmd.Flags().BoolVar(&listAll, "all", false, "include archived machines")
	machinesCmd.RunE = listCmd.RunE

	machinesCmd.AddCommand(addCmd, renameCmd, archiveCmd, mergeCmd, listCmd)
	return machinesCmd
}

func machineStatus(m state.Machine) string {
	if m.ArchivedAt != nil {
		return "archived"
	}
	if m.ConsecutiveFailures > 0 {
		return fmt.Sprintf("failing(%d)", m.ConsecutiveFailures)
	}
	if m.LastSeenAt == nil {
		return "never"
	}
	return "ok"
}

func newTokensCmd(opts *options, stdout io.Writer) *cobra.Command {
	tokensCmd := &cobra.Command{
		Use:   "tokens",
		Short: "Manage agent tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	var machine string
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create an agent token for a machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := strings.TrimSpace(machine)
			if ref == "" {
				return fmt.Errorf("--machine is required")
			}
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			token, tokenID, err := st.CreateToken(ref)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "token_id: %s\ntoken: %s\n", tokenID, token)
			return nil
		},
	}
	createCmd.Flags().StringVar(&machine, "machine", "", "machine name, hostname, or id (required)")

	var listMachine string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List agent token metadata (never prints token secrets)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			tokens, err := st.ListTokens(listMachine)
			if err != nil {
				return err
			}
			tw := newTabWriter(stdout)
			fmt.Fprintln(tw, "TOKEN_ID\tMACHINE_ID\tMACHINE_NAME\tCREATED_AT\tREVOKED_AT")
			for _, tok := range tokens {
				revoked := "-"
				if tok.RevokedAt != nil {
					revoked = formatMillis(*tok.RevokedAt)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					tok.TokenID, tok.MachineID, tok.DisplayName,
					formatMillis(tok.CreatedAt), revoked)
			}
			return tw.Flush()
		},
	}
	listCmd.Flags().StringVar(&listMachine, "machine", "", "filter by machine name, hostname, or id")

	revokeCmd := &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke an agent token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tokenID := strings.TrimSpace(args[0])
			if tokenID == "" {
				return fmt.Errorf("token id must not be empty")
			}
			st, err := openState(opts.dataDir)
			if err != nil {
				return err
			}
			defer st.Close()
			if err := st.RevokeToken(tokenID); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "revoked token %s\n", tokenID)
			return nil
		},
	}

	tokensCmd.AddCommand(createCmd, listCmd, revokeCmd)
	return tokensCmd
}

func newRepoCmd(opts *options, stdout io.Writer) *cobra.Command {
	repoCmd := &cobra.Command{
		Use:   "repo",
		Short: "Verify and rebuild the local archive repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	verifyCmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify archive objects match the manifest",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			repo, err := archive.Open(opts.dataDir)
			if err != nil {
				return err
			}
			if err := repo.Verify(); err != nil {
				return fmt.Errorf("verify archive: %w", err)
			}
			fmt.Fprintln(stdout, "archive verify: ok")
			return nil
		},
	}

	rebuildCmd := &cobra.Command{
		Use:   "rebuild",
		Short: "Rebuild index.db from the archive manifest without touching state.db",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			repo, err := archive.Open(opts.dataDir)
			if err != nil {
				return err
			}
			idx, err := index.Open(filepath.Join(opts.dataDir, "index.db"))
			if err != nil {
				return fmt.Errorf("open index: %w", err)
			}
			replayed, rebuildErr := rebuildIndex(repo, idx)
			closeErr := idx.Close()
			if rebuildErr != nil {
				return rebuildErr
			}
			if closeErr != nil {
				return fmt.Errorf("close index: %w", closeErr)
			}
			fmt.Fprintf(stdout, "replayed %d records\n", replayed)
			return nil
		},
	}

	repoCmd.AddCommand(verifyCmd, rebuildCmd)
	return repoCmd
}

func rebuildIndex(repo *archive.Repo, idx *index.Index) (int, error) {
	if err := idx.Reset(); err != nil {
		return 0, err
	}
	records, err := repo.Records()
	if err != nil {
		return 0, err
	}
	replayed := 0
	for _, rec := range records {
		switch rec.Source {
		case "delete":
			if err := idx.ApplyDeletion(rec); err != nil {
				return replayed, fmt.Errorf("apply deletion record for session %s: %w", rec.SessionID, err)
			}
		case "merge":
			if err := idx.ApplyMerge(rec.FromMachineID, rec.IntoMachineID); err != nil {
				return replayed, fmt.Errorf("apply merge record %s -> %s: %w", rec.FromMachineID, rec.IntoMachineID, err)
			}
		default:
			raw, err := repo.Get(rec.Hash)
			if err != nil {
				return replayed, fmt.Errorf("load archive object %s: %w", rec.Hash, err)
			}
			if err := idx.Apply(rec, raw); err != nil {
				return replayed, fmt.Errorf("apply archive record %s: %w", rec.Hash, err)
			}
		}
		replayed++
	}
	return replayed, nil
}
