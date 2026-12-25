package github

import (
	"strings"
	"testing"
)

// TestParseWorkflowRunsJSONMapsID pins the run-id decode: REST workflow
// runs key the id as "id". The old projection asked for "databaseId",
// which does not exist on these objects, so every run decoded with ID=0
// and the merge-queue rerun lookup missed the failed run entirely
// (#817/#821 consumed the rerun budget on no-ops and dropped).
func TestParseWorkflowRunsJSONMapsID(t *testing.T) {
	stdout := `{"workflow_runs":[` +
		`{"id":111,"name":"ci","head_sha":"9e820e46772ad3fd29bffd0451affa01f921ed05","status":"completed","conclusion":"failure","created_at":"2026-12-25T21:03:54Z"},` +
		`{"id":222,"name":"ci","head_sha":"9e820e46772ad3fd29bffd0451affa01f921ed05","status":"completed","conclusion":"success","created_at":"2026-12-25T20:00:00Z"},` +
		`{"databaseId":333,"name":"stale-shape","head_sha":"abc","status":"completed","conclusion":"failure","created_at":"2026-12-25T19:00:00Z"}` +
		`]}`
	runs, err := parseWorkflowRunsJSON(stdout)
	if err != nil {
		t.Fatalf("parseWorkflowRunsJSON() error = %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("parsed %d runs, want 3", len(runs))
	}
	if runs[0].ID != 111 || runs[0].Name != "ci" || runs[0].HeadSHA != "9e820e46772ad3fd29bffd0451affa01f921ed05" ||
		runs[0].Status != "completed" || runs[0].Conclusion != "failure" || runs[0].CreatedAt != "2026-12-25T21:03:54Z" {
		t.Errorf("run[0] = %#v, want id 111 with all fields mapped", runs[0])
	}
	if runs[1].ID != 222 {
		t.Errorf("run[1].ID = %d, want 222", runs[1].ID)
	}
	// A payload carrying only the nonexistent databaseId decodes to ID=0;
	// callers must not treat that as a rerunnable run.
	if runs[2].ID != 0 {
		t.Errorf("run[2].ID = %d, want 0 (databaseId is not a REST field)", runs[2].ID)
	}
}

// TestWorkflowRunsJqProjectionUsesID keeps the --jq projection in sync
// with the decoder: it must project "id" and must not project
// "databaseId".
func TestWorkflowRunsJqProjectionUsesID(t *testing.T) {
	if strings.Contains(workflowRunsJqProjection, "databaseId") {
		t.Errorf("projection asks for databaseId, which projects as null: %s", workflowRunsJqProjection)
	}
	if !strings.Contains(workflowRunsJqProjection, "{id,") && !strings.Contains(workflowRunsJqProjection, "{ id,") {
		t.Errorf("projection does not project id: %s", workflowRunsJqProjection)
	}
}
