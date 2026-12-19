package main

import (
	"os"
	"strings"
	"testing"
)

// The README quotes the PATH the runner hands to jobs; it must be the constant
// bake.go writes, not a copy that drifts.
func TestREADMEQuotesRunnerPath(t *testing.T) {
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "`"+runnerPath+"`") {
		t.Fatalf("README.md does not quote runnerPath %q", runnerPath)
	}
}
