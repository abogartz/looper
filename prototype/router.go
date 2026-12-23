package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/nexu-io/looper/internal/workflow"
)

type event = workflow.Event
type result = workflow.Result

func route(data []byte, input event) (result, error) {
	return workflow.Route(data, input)
}

func main() {
	path := flag.String("workflows", "prototype/workflows.yaml", "workflow YAML path")
	flag.Parse()
	data, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var input event
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	output, err := route(data, input)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
