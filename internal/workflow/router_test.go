package workflow

import (
	"encoding/json"
	"reflect"
	"testing"
)

const testWorkflow = `workflows:
  ticket:
    steps:
      - triage
      - name: architect
        when:
          minSeverity: medium
      - fixer
scenarios:
  - name: ticket
    when:
      kind: ticket
    workflow: ticket
`

func TestRouteTicketSeverityLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels []string
		want   []string
	}{
		{name: "low skips architect", labels: []string{"bug", "severity:low"}, want: []string{"triage", "fixer"}},
		{name: "medium includes architect", labels: []string{"bug", "severity:medium"}, want: []string{"triage", "architect", "fixer"}},
		{name: "high includes architect", labels: []string{"severity/high"}, want: []string{"triage", "architect", "fixer"}},
		{name: "critical includes architect", labels: []string{"Severity:Critical"}, want: []string{"triage", "architect", "fixer"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := Route([]byte(testWorkflow), Event{Kind: "ticket", Labels: LabelList(test.labels)})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Steps, test.want) {
				t.Fatalf("steps = %#v, want %#v", got.Steps, test.want)
			}
		})
	}
}

func TestEventLabelsAcceptGitHubObjects(t *testing.T) {
	var event Event
	if err := json.Unmarshal([]byte(`{"kind":"ticket","labels":[{"name":"bug"},{"name":"severity:medium"}]}`), &event); err != nil {
		t.Fatal(err)
	}
	got, err := Route([]byte(testWorkflow), event)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"triage", "architect", "fixer"}
	if !reflect.DeepEqual(got.Steps, want) {
		t.Fatalf("steps = %#v, want %#v", got.Steps, want)
	}
}

func TestRouteRejectsInvalidSeverityInputs(t *testing.T) {
	for _, event := range []Event{
		{Kind: "ticket", Severity: "urgent"},
		{Kind: "ticket", Severity: "low", Labels: LabelList{"severity:medium"}},
		{Kind: "ticket", Labels: LabelList{"severity:low", "severity:high"}},
		{Kind: "ticket", Labels: LabelList{"severity:urgent"}},
	} {
		if _, err := Route([]byte(testWorkflow), event); err == nil {
			t.Fatalf("expected error for event %#v", event)
		}
	}
}
