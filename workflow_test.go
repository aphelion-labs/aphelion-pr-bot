package main

import (
	"os"
	"strings"
	"testing"
)

// TestReviewWorkflow checks the settings of the job that holds the keys. The rest of
// the workflow only runs on GitHub.
func TestReviewWorkflow(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/review.yml")
	if err != nil {
		t.Fatal(err)
	}
	var steps, active strings.Builder
	keys := map[string][]string{} // secret name to the steps that get it
	step := ""
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, " #")
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "#") {
			continue
		}
		active.WriteString(line + "\n")
		if strings.HasPrefix(line, "      - ") {
			step = text
			steps.WriteString(text + "\n")
		}
		if _, name, ok := strings.Cut(text, "${{ secrets."); ok {
			name, _, _ = strings.Cut(name, " ")
			keys[name] = append(keys[name], step)
		}
	}
	workflow := active.String()
	for _, want := range []string{"      name: review\n", "deployment: false", "cache-mode: none", "cache: false"} {
		if strings.Count(workflow, want) != 1 {
			t.Errorf("%q is not there once", want)
		}
	}
	if strings.Contains(workflow, "actions/cache") {
		t.Error("the job uses a cache")
	}
	if got := strings.Count(workflow, "persist-credentials: false"); got != strings.Count(workflow, "actions/checkout@") {
		t.Errorf("%d checkouts drop their credentials", got)
	}
	for name, want := range map[string]string{"APP_PRIVATE_KEY": "- name: make the App token", "ANTHROPIC_API_KEY": "- name: review"} {
		if len(keys[name]) != 1 || keys[name][0] != want {
			t.Errorf("%s goes to %v, want only %q", name, keys[name], want)
		}
	}
	if len(keys) != 2 {
		t.Errorf("secrets in use: %v", keys)
	}
}
