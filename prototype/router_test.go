package main

import (
	"os"
	"reflect"
	"testing"
)

func TestRouteWMExternalPRs(t *testing.T) {
	data, err := os.ReadFile("workflows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, pr := range []int{1, 2, 3} {
		got, err := route(data, event{Kind: "pr", Author: "WhollyMindless", PR: pr})
		if err != nil {
			t.Fatalf("PR %d: %v", pr, err)
		}
		if got.Workflow != "wm-external" || !reflect.DeepEqual(got.Steps, []string{"external-contributor-review"}) {
			t.Fatalf("PR %d: unexpected result %#v", pr, got)
		}
	}
}

func TestRouteRejectsWMOutsideAllowlist(t *testing.T) {
	data, err := os.ReadFile("workflows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := route(data, event{Kind: "pr", Author: "WhollyMindless", PR: 4}); err == nil {
		t.Fatal("expected PR 4 to fail closed")
	}
}

func TestRouteTicket(t *testing.T) {
	data, err := os.ReadFile("workflows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		severity string
		want     []string
	}{
		{name: "low skips architect", severity: "low", want: []string{"triage", "fixer", "arch-check", "reviewer"}},
		{name: "medium includes architect", severity: "medium", want: []string{"triage", "architect", "fixer", "arch-check", "reviewer"}},
		{name: "high includes architect", severity: "high", want: []string{"triage", "architect", "fixer", "arch-check", "reviewer"}},
		{name: "critical includes architect", severity: "critical", want: []string{"triage", "architect", "fixer", "arch-check", "reviewer"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := route(data, event{Kind: "ticket", Severity: test.severity})
			if err != nil {
				t.Fatal(err)
			}
			if got.Workflow != "ticket" || !reflect.DeepEqual(got.Steps, test.want) {
				t.Fatalf("unexpected result %#v, want steps %#v", got, test.want)
			}
		})
	}
}

func TestRouteTicketRejectsMissingOrUnknownSeverity(t *testing.T) {
	data, err := os.ReadFile("workflows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, severity := range []string{"", "urgent"} {
		if _, err := route(data, event{Kind: "ticket", Severity: severity}); err == nil {
			t.Fatalf("severity %q: expected an error", severity)
		}
	}
}
