package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/opencode"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

// PullOnce pulls changed sessions from one configured target, using a client
// built from the target's URL and password.
func (s *Server) PullOnce(ctx context.Context, target PullTarget) (ingested int, err error) {
	cl := opencode.New(target.URL, target.OpencodePassword)
	return s.pullWithClient(ctx, target, cl)
}

// pullWithClient performs one pull pass against cl. It records reachability on
// the target's machine and stops at the first error, returning any sessions
// already ingested during this pass.
func (s *Server) pullWithClient(ctx context.Context, target PullTarget, cl *opencode.Client) (int, error) {
	machine, err := s.st.PullTargetMachine(target.Name)
	if err != nil {
		return 0, fmt.Errorf("pull %s: resolve machine: %w", target.Name, err)
	}
	if machine.ArchivedAt != nil {
		return 0, fmt.Errorf("pull %s: machine %q is archived; unarchive or remove the pull target", target.Name, machine.DisplayName)
	}

	info, err := cl.Info(ctx)
	now := time.Now().UnixMilli()
	if err != nil {
		if contextCanceled(ctx, err) {
			return 0, fmt.Errorf("pull %s: info: %w", target.Name, err)
		}
		if recErr := s.st.RecordMachineCheck(machine.MachineID, "", "", false, err.Error(), now); recErr != nil {
			return 0, fmt.Errorf("pull %s: info: %w; record failure: %w", target.Name, err, recErr)
		}
		return 0, fmt.Errorf("pull %s: info: %w", target.Name, err)
	}
	hostname := ""
	if info.Hostname != nil {
		hostname = *info.Hostname
	}
	if err := s.st.RecordMachineCheck(machine.MachineID, hostname, info.Version, true, "", now); err != nil {
		return 0, fmt.Errorf("pull %s: record machine check: %w", target.Name, err)
	}

	fail := func(ingested int, cause error) (int, error) {
		if contextCanceled(ctx, cause) {
			// Shutdown cancellation is not a target failure; don't bump
			// consecutive_failures or overwrite last_error.
			return ingested, fmt.Errorf("pull %s: %w", target.Name, cause)
		}
		now := time.Now().UnixMilli()
		if recErr := s.st.RecordMachineCheck(machine.MachineID, hostname, info.Version, false, cause.Error(), now); recErr != nil {
			return ingested, fmt.Errorf("pull %s: %w; record failure: %w", target.Name, cause, recErr)
		}
		return ingested, fmt.Errorf("pull %s: %w", target.Name, cause)
	}

	sessions, err := cl.ListSessions(ctx)
	if err != nil {
		return fail(0, err)
	}
	sourceIDs := make(map[string]bool, len(sessions))
	for _, sess := range sessions {
		sourceIDs[sess.ID] = true
	}

	ingested := 0
	for _, sess := range sessions {
		latestUpdated, _, ok, err := s.idx.Latest(machine.MachineID, sess.ID)
		if err != nil {
			return fail(ingested, err)
		}
		if ok && sess.Time.Updated <= latestUpdated {
			continue
		}

		raw, err := cl.Export(ctx, sess.ID)
		if err != nil {
			return fail(ingested, err)
		}
		doc, err := transfer.Parse(raw)
		if err != nil {
			return fail(ingested, err)
		}
		if doc.Info.ID != sess.ID {
			return fail(ingested, fmt.Errorf("exported session id %q does not match listed session id %q", doc.Info.ID, sess.ID))
		}

		rec := archive.Record{
			SessionID:      sess.ID,
			MachineID:      machine.MachineID,
			Hostname:       hostname,
			ProjectID:      doc.Info.ProjectID,
			Directory:      doc.Info.Location.Directory,
			SessionUpdated: doc.Info.Time.Updated,
			ExportedAt:     time.Now().UnixMilli(),
			Source:         "pull",
			SourceID:       target.Name,
		}
		hash, _, err := s.repo.IngestParsed(rec, raw, doc)
		if err != nil {
			return fail(ingested, err)
		}
		rec.Hash = hash
		if err := s.idx.ApplyParsed(rec, raw, doc); err != nil {
			return fail(ingested, err)
		}
		if err := s.st.RecordMachineSource(machine.MachineID, "pull"); err != nil {
			return fail(ingested, err)
		}
		ingested++
	}

	// Only after a complete paginated listing succeeds do absent live sessions
	// owned by this pull target count as deleted at the source. Sessions owned
	// by push or by another pull target (for example after a machine merge) are
	// never deleted by this target. Deleted sessions leave the live index, so
	// subsequent polls do not append duplicate tombstones.
	owners, err := s.idx.SessionOwners(machine.MachineID)
	if err != nil {
		return fail(ingested, err)
	}
	ownerKey := "pull:" + target.Name
	missing := make([]string, 0)
	for _, live := range owners {
		if live.SourceOwner != ownerKey {
			continue
		}
		if !sourceIDs[live.SessionID] {
			missing = append(missing, live.SessionID)
		}
	}
	sort.Strings(missing)
	for _, id := range missing {
		if err := s.ingestDeletion(machine.MachineID, id, time.Now().UnixMilli()); err != nil {
			return fail(ingested, err)
		}
	}
	return ingested, nil
}

// contextCanceled reports whether an operation failed because the caller's
// context was canceled (typically server shutdown). Such failures must not be
// recorded as target health failures.
func contextCanceled(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled)
}

// ingestDeletion appends a manifest tombstone and applies it to the live
// index. It is shared by pull deletion propagation and the agent endpoint.
func (s *Server) ingestDeletion(machineID, sessionID string, at int64) error {
	rec, err := s.repo.AppendDeletion(machineID, sessionID, at)
	if err != nil {
		return fmt.Errorf("append deletion: %w", err)
	}
	if err := s.idx.ApplyDeletion(rec); err != nil {
		return fmt.Errorf("apply deletion: %w", err)
	}
	return nil
}

// startPullers launches one goroutine per pull target. The returned wait
// function blocks until all pull goroutines have stopped.
func (s *Server) startPullers(ctx context.Context, targets []PullTarget) (wait func()) {
	var wg sync.WaitGroup
	for _, target := range targets {
		target := target
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runPuller(ctx, target)
		}()
	}
	return wg.Wait
}

// reconcilePullers replaces the running pull generation with one built from the
// current configuration. It is called at startup and on every reload.
func (s *Server) reconcilePullers() {
	s.pullOpMu.Lock()
	defer s.pullOpMu.Unlock()

	s.pullMu.Lock()
	oldCancel, oldWait := s.pullCancel, s.pullWait
	s.pullCancel, s.pullWait = nil, nil
	s.pullMu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	if oldWait != nil {
		oldWait()
	}

	s.pullMu.Lock()
	if !s.pullActive || s.pullRootCtx == nil {
		s.pullMu.Unlock()
		return
	}
	root := s.pullRootCtx
	s.pullMu.Unlock()

	s.cfgMu.RLock()
	targets := append([]PullTarget(nil), s.cfg.PullTargets...)
	s.cfgMu.RUnlock()

	genCtx, genCancel := context.WithCancel(root)
	wait := s.startPullers(genCtx, targets)

	s.pullMu.Lock()
	if s.pullActive && s.pullRootCtx == root {
		s.pullCancel = genCancel
		s.pullWait = wait
		s.pullMu.Unlock()
		return
	}
	s.pullMu.Unlock()
	genCancel()
	wait()
}

// stopPullers cancels and waits for all pull goroutines.
func (s *Server) stopPullers() {
	s.pullOpMu.Lock()
	defer s.pullOpMu.Unlock()

	s.pullMu.Lock()
	s.pullActive = false
	cancel := s.pullCancel
	wait := s.pullWait
	rootCancel := s.pullRootCancel
	s.pullCancel, s.pullWait = nil, nil
	s.pullRootCtx, s.pullRootCancel = nil, nil
	s.pullMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if wait != nil {
		wait()
	}
	if rootCancel != nil {
		rootCancel()
	}
}

// runPuller calls PullOnce immediately and then on each interval tick until
// ctx is done.
func (s *Server) runPuller(ctx context.Context, target PullTarget) {
	interval := target.Interval
	if interval <= 0 {
		interval = defaultPullInterval
	}
	pull := func() {
		if _, err := s.PullOnce(ctx, target); err != nil {
			log.Printf("pull target %q: %v", target.Name, err)
		}
	}
	pull()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pull()
		}
	}
}
