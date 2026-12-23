package reviewer

import (
	"testing"

	"github.com/nexu-io/looper/internal/config"
	"github.com/nexu-io/looper/internal/storage"
)

// TestAgentSnapshotJSONForNewRunModelOverride pins the precedence the flow
// lane relies on: a non-nil model override from the queue payload replaces
// the runner's config-resolved default; a nil override keeps the default;
// and a sticky continuation copies the predecessor snapshot even when the
// override differs (native resume depends on the predecessor identity).
func TestAgentSnapshotJSONForNewRunModelOverride(t *testing.T) {
	predecessorSnapshot := `{"vendor":"claude-code","model":"old-model","profileId":"fast"}`
	cases := []struct {
		name      string
		previous  *storage.RunRecord
		sticky    bool
		override  *string
		wantModel string
	}{
		{
			name:      "override beats config default",
			override:  stringPtr("Nemochonk"),
			wantModel: "Nemochonk",
		},
		{
			name:      "nil override keeps config default",
			override:  nil,
			wantModel: "default-model",
		},
		{
			name:      "sticky copies predecessor despite override",
			previous:  &storage.RunRecord{AgentSnapshotJSON: &predecessorSnapshot},
			sticky:    true,
			override:  stringPtr("Nemochonk"),
			wantModel: "old-model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{agentRuntime: string(config.AgentVendorClaudeCode), agentProfileID: "fast", agentModel: stringPtr("default-model")}
			snapshotJSON, err := r.agentSnapshotJSONForNewRun(tc.previous, tc.sticky, tc.override)
			if err != nil {
				t.Fatalf("agentSnapshotJSONForNewRun() error = %v", err)
			}
			if snapshotJSON == nil {
				t.Fatalf("agentSnapshotJSONForNewRun() = nil snapshot, want one")
			}
			snapshot, err := config.ParseAgentSnapshot(*snapshotJSON)
			if err != nil {
				t.Fatalf("ParseAgentSnapshot() error = %v", err)
			}
			if snapshot.Model == nil || *snapshot.Model != tc.wantModel {
				t.Errorf("snapshot model = %v, want %q", snapshot.Model, tc.wantModel)
			}
		})
	}
}
