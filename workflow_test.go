package main

import (
	"os"
	"os/exec"
	"path/filepath"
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

// TestMainIsNotATag runs the workflow's own command where a tag and a branch have the
// short name of main. Anyone who can push a branch can push such a tag.
func TestMainIsNotATag(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/review.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, command, found := strings.Cut(string(data), "run: git -C pr worktree add ")
	command, _, _ = strings.Cut(command, "\n")
	if !found {
		t.Fatal("the workflow does not check out main")
	}

	root := t.TempDir()
	remote, pr := filepath.Join(root, "remote"), filepath.Join(root, "pr")
	for _, dir := range []string{remote, pr} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "init", "-q", "-b", "main")
	}
	gitIn(t, remote, "commit", "-q", "--allow-empty", "-m", "main")
	want := gitIn(t, remote, "rev-parse", "HEAD")
	gitIn(t, remote, "switch", "-qc", "change")
	gitIn(t, remote, "commit", "-q", "--allow-empty", "-m", "change")
	for _, name := range []string{"origin/main", "main", "remotes/origin/main", "refs/remotes/origin/main"} {
		gitIn(t, remote, "update-ref", "refs/tags/"+name, "HEAD")
	}
	gitIn(t, remote, "update-ref", "refs/heads/origin/main", "HEAD") // a branch of that name, too
	// The refspecs of actions/checkout with fetch-depth: 0.
	gitIn(t, pr, "fetch", "-q", remote, "+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*")
	gitIn(t, pr, "checkout", "-q", "--detach", "refs/remotes/origin/change")

	run := exec.Command("sh", "-c", "git -C pr worktree add "+command)
	run.Dir, run.Env = root, append(os.Environ(), "GITHUB_WORKSPACE="+root)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := gitIn(t, filepath.Join(root, "main"), "rev-parse", "HEAD"); got != want {
		t.Errorf("main is checked out at %s, want %s", got, want)
	}
}
