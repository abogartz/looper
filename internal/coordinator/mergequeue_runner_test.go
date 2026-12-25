package coordinator

import (
	"strings"
	"testing"

	"github.com/nexu-io/looper/internal/diffanchor"
)

// The review quality gate rejects top-level review bodies without an exact
// location (file, heading, line). The merge queue's mechanical re-approval
// must carry a location or SubmitReview fails and the queue stalls.
func TestMergeQueueApprovalBodyPassesLocationGate(t *testing.T) {
	t.Parallel()
	body := mergeQueueApprovalBody("6f55d655b2dbc34d1818f77d337b9cdeb05dd9b9")
	if !strings.HasPrefix(body, "## ") {
		t.Fatalf("body lost its heading: %q", body)
	}
	result := diffanchor.ValidateTopLevelLocation(body)
	if !result.Valid {
		t.Fatalf("ValidateTopLevelLocation() = %+v, want valid", result)
	}
}
