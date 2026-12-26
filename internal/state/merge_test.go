package state

import (
	"strings"
	"testing"
)

func TestMergeMachinesMovesTokensTargetsSourcesAndArchives(t *testing.T) {
	st := newTestState(t)
	source, err := st.AddMachine("旧机器", "push")
	if err != nil {
		t.Fatalf("AddMachine(source) error = %v", err)
	}
	target, err := st.AddMachine("目标机器", "push")
	if err != nil {
		t.Fatalf("AddMachine(target) error = %v", err)
	}
	if err := st.RecordMachineSource(source.MachineID, "pull"); err != nil {
		t.Fatalf("RecordMachineSource(source) error = %v", err)
	}
	if err := st.RecordMachineSource(target.MachineID, "push"); err != nil {
		t.Fatalf("RecordMachineSource(target) error = %v", err)
	}
	activeToken, _, err := st.CreateToken(source.MachineID)
	if err != nil {
		t.Fatalf("CreateToken(active) error = %v", err)
	}
	revokedToken, revokedID, err := st.CreateToken(source.MachineID)
	if err != nil {
		t.Fatalf("CreateToken(revoked) error = %v", err)
	}
	if err := st.RevokeToken(revokedID); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}
	if _, err := st.BindPullTarget("source-pull", source.MachineID); err != nil {
		t.Fatalf("BindPullTarget(source-pull) error = %v", err)
	}
	if _, err := st.BindPullTarget("target-pull", target.MachineID); err != nil {
		t.Fatalf("BindPullTarget(target-pull) error = %v", err)
	}

	const at int64 = 777777
	if err := st.MergeMachines(source.MachineID, target.MachineID, at); err != nil {
		t.Fatalf("MergeMachines() error = %v", err)
	}

	archivedSource, err := st.GetMachine(source.MachineID)
	if err != nil {
		t.Fatalf("GetMachine(source) error = %v", err)
	}
	if archivedSource.ArchivedAt == nil || *archivedSource.ArchivedAt != at {
		t.Errorf("source ArchivedAt = %v, want %d", archivedSource.ArchivedAt, at)
	}
	if archivedSource.DisplayName != "旧机器" {
		t.Errorf("source display name = %q, want kept for history", archivedSource.DisplayName)
	}
	gotTarget, err := st.GetMachine(target.MachineID)
	if err != nil {
		t.Fatalf("GetMachine(target) error = %v", err)
	}
	if gotTarget.Mode != "both" {
		t.Errorf("target mode = %q, want both (union of pull+push)", gotTarget.Mode)
	}

	// Active token resolves to target; revoked token remains rejected.
	if machineID, ok, err := st.VerifyAgentToken(activeToken); err != nil || !ok || machineID != target.MachineID {
		t.Errorf("VerifyAgentToken(active) = (%q, %v, %v), want target %q", machineID, ok, err, target.MachineID)
	}
	if _, ok, err := st.VerifyAgentToken(revokedToken); err != nil || ok {
		t.Errorf("VerifyAgentToken(revoked) = (ok=%v, err=%v), want false", ok, err)
	}

	// Both pull target bindings now point at the target machine.
	for _, targetName := range []string{"source-pull", "target-pull"} {
		m, err := st.PullTargetMachine(targetName)
		if err != nil {
			t.Fatalf("PullTargetMachine(%q) error = %v", targetName, err)
		}
		if m.MachineID != target.MachineID {
			t.Errorf("PullTargetMachine(%q) = %s, want %s", targetName, m.MachineID, target.MachineID)
		}
	}

	// Source name is reusable after source is archived.
	if _, err := st.AddMachine("旧机器", "push"); err != nil {
		t.Errorf("reusing archived source display name failed: %v", err)
	}

	var sourceTokenCount, targetTokenCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM agent_tokens WHERE machine_id = ?`, source.MachineID).Scan(&sourceTokenCount); err != nil {
		t.Fatalf("count source tokens: %v", err)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM agent_tokens WHERE machine_id = ?`, target.MachineID).Scan(&targetTokenCount); err != nil {
		t.Fatalf("count target tokens: %v", err)
	}
	if sourceTokenCount != 0 || targetTokenCount != 2 {
		t.Errorf("token rows after merge: source=%d target=%d, want 0/2", sourceTokenCount, targetTokenCount)
	}
	var sourceRows int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM machine_sources WHERE machine_id = ?`, source.MachineID).Scan(&sourceRows); err != nil {
		t.Fatalf("count source machine_sources: %v", err)
	}
	if sourceRows != 0 {
		t.Errorf("source machine_sources rows = %d, want 0", sourceRows)
	}
}

func TestMergeMachinesRejectsInvalid(t *testing.T) {
	st := newTestState(t)
	source, err := st.AddMachine("source", "push")
	if err != nil {
		t.Fatalf("AddMachine(source) error = %v", err)
	}
	target, err := st.AddMachine("target", "push")
	if err != nil {
		t.Fatalf("AddMachine(target) error = %v", err)
	}
	if err := st.MergeMachines(source.MachineID, source.MachineID, 1); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Errorf("MergeMachines(same) error = %v, want itself error", err)
	}
	if err := st.MergeMachines("missing", target.MachineID, 1); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("MergeMachines(missing source) error = %v, want not found", err)
	}
	if err := st.MergeMachines(source.MachineID, "missing", 1); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("MergeMachines(missing target) error = %v, want not found", err)
	}
	if err := st.MergeMachines("", target.MachineID, 1); err == nil {
		t.Error("MergeMachines(empty source) error = nil, want error")
	}
	if err := st.ArchiveMachine(source.MachineID); err != nil {
		t.Fatalf("ArchiveMachine(source) error = %v", err)
	}
	if err := st.MergeMachines(source.MachineID, target.MachineID, 1); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("MergeMachines(archived source) error = %v, want archived", err)
	}
	source2, err := st.AddMachine("source2", "push")
	if err != nil {
		t.Fatalf("AddMachine(source2) error = %v", err)
	}
	if err := st.ArchiveMachine(target.MachineID); err != nil {
		t.Fatalf("ArchiveMachine(target) error = %v", err)
	}
	if err := st.MergeMachines(source2.MachineID, target.MachineID, 1); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("MergeMachines(archived target) error = %v, want archived", err)
	}
}
