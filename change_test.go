package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	oldCommit = "1111111111111111111111111111111111111111"
	newCommit = "2222222222222222222222222222222222222222"
)

// pullRequest35 rebuilds both sides of the files in the real diff of aphelion pull
// request 35 from its hunks (testdata/pr35.diff, fetched from GitHub on 2026-12-23).
func pullRequest35(t *testing.T) (base, head files) {
	t.Helper()
	data, err := os.ReadFile("testdata/pr35.diff")
	if err != nil {
		t.Fatal(err)
	}
	base, head = files{}, files{}
	name := ""
	for line := range strings.Lines(string(data)) {
		switch {
		case strings.HasPrefix(line, "+++ b/"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "+++ b/"))
		case strings.HasPrefix(line, "diff "), strings.HasPrefix(line, "index "), strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "@@ "):
		case line[0] == '-':
			base[name] += line[1:]
		case line[0] == '+':
			head[name] += line[1:]
		default:
			base[name] += line[1:]
			head[name] += line[1:]
		}
	}
	return base, head
}

// bench35 answers the lookups for pull request 35 as GitHub did on 2026-12-23.
func bench35(t *testing.T) *bench {
	t.Helper()
	recorded, err := os.ReadFile("testdata/claude-code-action-advisories.json")
	if err != nil {
		t.Fatal(err)
	}
	base, head := pullRequest35(t)
	b := newBench(t, base, head)
	for _, repo := range []string{"actions/setup-go", "amannn/action-semantic-pull-request", "googleapis/release-please-action"} {
		b.advisories("actions", repo, repo, `[]`, `[]`)
	}
	b.advisories("actions", "anthropics/claude-code-action", "anthropics/claude-code-action", `[]`, string(recorded))
	b.tag("actions/setup-go", "v7.1.0", "d8cbb8045d7f43706b9177cceb36c1f91a6644d5")
	b.tag("amannn/action-semantic-pull-request", "v6.1.4", "66e72920af32222769c386d81f89656ebcb6d6d5")
	b.tag("googleapis/release-please-action", "v5.0.1", "21a2b05a5faf3c5fea4996318c611f7d506ce848")
	// This one is an annotated tag, which names a tag object and not the commit.
	b.github.on("GET /repos/anthropics/claude-code-action/git/ref/tags/v1.0.296", http.StatusOK,
		`{"ref":"refs/tags/v1.0.296","object":{"type":"tag","sha":"74da8f1782ddf3949a4eb4625ff24645878bae2d"}}`)
	b.github.on("GET /repos/anthropics/claude-code-action/git/tags/74da8f1782ddf3949a4eb4625ff24645878bae2d", http.StatusOK,
		`{"sha":"74da8f1782ddf3949a4eb4625ff24645878bae2d","tag":"v1.0.296","object":{"type":"commit","sha":"d305b0f28abc435c6c13fb5a49abec683fbfc74f"}}`)
	return b
}

// given is what get_change gave the model.
func (b *bench) given() change {
	b.Helper()
	var message struct {
		Content []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"content"`
	}
	requests := b.sent()
	if len(requests) < 2 || len(requests[1].Messages) < 3 {
		b.Fatal("the second request does not hold the result of get_change")
	}
	b.decode(string(requests[1].Messages[2]), &message)
	var envelope struct {
		Content change `json:"content"`
	}
	b.decode(message.Content[0].Content[0].Text, &envelope)
	return envelope.Content
}

func TestPullRequest35(t *testing.T) {
	b := bench35(t)
	advisoryFinding := finding{
		Kind: "vulnerable_dependency", Title: "1.0.296 is affected by GHSA-3p87-cmgv-85j2", Quote: "GHSA-3p87-cmgv-85j2",
		Source: "get_change", Why: "The range is < 1.0.298.", Severity: "serious",
	}
	if err := b.run(readChange(), finish(advisoryFinding)); err != nil {
		t.Fatal(err)
	}
	review, _ := b.wantVerdict("failure")
	if strings.Contains(review.Body, "Evidence not confirmed") || strings.Contains(review.Body, "Needs the owner") {
		t.Errorf("wrong review:\n%s", review.Body)
	}
	got := b.given()
	if len(got.Dependencies) != 4 {
		t.Fatalf("%d dependencies", len(got.Dependencies))
	}
	for _, d := range got.Dependencies {
		if d.Name != "anthropics/claude-code-action" {
			continue
		}
		for _, a := range d.Advisories {
			if a.ID == "GHSA-3p87-cmgv-85j2" && a.Severity == "high" && a.Vulnerabilities[0].Range == "< 1.0.298" && a.Vulnerabilities[0].Patched == "1.0.298" {
				return
			}
		}
	}
	t.Errorf("GHSA-3p87-cmgv-85j2 and its range are missing: %+v", got.Dependencies)
}

func TestPullRequest35NeedsNoOwner(t *testing.T) {
	b := bench35(t)
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("success")
	if len(b.given().Findings) != 0 {
		t.Errorf("findings of the program: %+v", b.given().Findings)
	}
}

const workflow = "on: push\njobs:\n  a:\n    steps:\n      - uses: o/r@" + oldCommit + " # v1.0.0\n      - run: make\n"

func TestChangesThatNeedTheOwner(t *testing.T) {
	updated := strings.Replace(workflow, oldCommit+" # v1.0.0", newCommit+" # v1.1.0", 1)
	const (
		ci     = ".github/workflows/ci.yml"
		gate   = ".github/workflows/review.yml"
		labels = ".github/labeler.yml"
		none   = ""
	)
	for name, test := range map[string]struct {
		base, head files
		owner      string // the file named as the reason, or none
	}{
		"new version":                    {files{ci: workflow}, files{ci: updated}, none},
		"other file":                     {files{"scripts/run.sh": "a\n"}, files{"scripts/run.sh": "b\n"}, none},
		"README.md":                      {nil, files{"README.md": "x\n"}, none},
		"go.sum":                         {nil, files{"go.sum": "x\n"}, none},
		"new go.mod":                     {nil, files{"go.mod": "module m\n"}, "go.mod"},
		"cmd":                            {nil, files{"cmd/a/main.go": "x\n"}, none},
		"openspec":                       {nil, files{"openspec/a.md": "x\n"}, none},
		"new folder":                     {nil, files{"node_modules/a/index.js": "x\n"}, "node_modules/a/index.js"},
		"folder named like a free one":   {nil, files{"cmd2/a.go": "x\n"}, "cmd2/a.go"},
		"file named like a free folder":  {nil, files{"testdata": "x\n"}, "testdata"},
		"deeper CLAUDE.md":               {nil, files{"docs/CLAUDE.md": "x\n"}, none},
		"lower version":                  {files{ci: updated}, files{ci: workflow}, ci},
		"same version, other commit":     {files{ci: workflow}, files{ci: strings.Replace(workflow, oldCommit, newCommit, 1)}, ci},
		"higher number, not higher text": {files{ci: strings.Replace(workflow, "v1.0.0", "v1.9.0", 1)}, files{ci: strings.Replace(workflow, oldCommit+" # v1.0.0", newCommit+" # v1.10.0", 1)}, none},
		"short version":                  {files{ci: strings.Replace(workflow, "v1.0.0", "v1", 1)}, files{ci: updated}, none},
		"non-ASCII name":                 {nil, files{".github/workflows/prüfung.yml": workflow}, ".github/workflows/prüfung.yml"},
		"new GNUmakefile":                {nil, files{"GNUmakefile": "x:\n"}, "GNUmakefile"},
		"new .gitleaks.toml":             {nil, files{".gitleaks.toml": "x\n"}, ".gitleaks.toml"},
		"new go.work":                    {nil, files{"go.work": "go 1.27\n"}, "go.work"},
		".shellcheckrc in a folder":      {nil, files{"scripts/.shellcheckrc": "disable=all\n"}, "scripts/.shellcheckrc"},
		"shellcheckrc deeper":            {nil, files{"cmd/b/shellcheckrc": "disable=all\n"}, "cmd/b/shellcheckrc"},
		"other Makefile":                 {files{"internal/sub/Makefile": "a\n"}, files{"internal/sub/Makefile": "b\n"}, none},
		"new version in review.yml":      {files{gate: workflow}, files{gate: updated}, gate},
		"new version and another line":   {files{ci: workflow}, files{ci: strings.Replace(updated, "run: make", "run: make x", 1)}, ci},
		"an action not used before":      {files{ci: workflow}, files{ci: strings.Replace(updated, "o/r", "o/other", 1)}, ci},
		"one more use of an action":      {files{ci: workflow}, files{ci: workflow + "      - uses: o/r@" + newCommit + " # v1.1.0\n"}, ci},
		"a use less":                     {files{ci: workflow}, files{ci: strings.Replace(workflow, "      - uses: o/r@"+oldCommit+" # v1.0.0\n", "", 1)}, ci},
		"no version comment":             {files{ci: workflow}, files{ci: strings.Replace(workflow, oldCommit+" # v1.0.0", newCommit, 1)}, ci},
		"no commit":                      {files{ci: workflow}, files{ci: strings.Replace(workflow, oldCommit+" # v1.0.0", "v2", 1)}, ci},
		"line break hidden in a comment": {files{ci: workflow}, files{ci: strings.Replace(updated, "# v1.1.0", "# v1.1.0\r        env: {A: b}", 1)}, ci},
		"environment line":               {files{ci: workflow}, files{ci: strings.Replace(workflow, "  a:\n", "  a:\n    environment: review\n", 1)}, ci},
		"new workflow":                   {nil, files{ci: workflow}, ci},
		"removed workflow":               {files{ci: workflow}, files{ci: ""}, ci},
		"moved into .github":             {files{"docs/ci.yml": workflow}, files{"docs/ci.yml": "", ci: workflow}, ci},
		"moved out of .github":           {files{ci: workflow}, files{ci: "", "docs/ci.yml": workflow}, ci},
		"renamed workflow":               {files{ci: workflow}, files{ci: "", ".github/workflows/x.yml": workflow}, ci},
		"other file in .github":          {files{labels: "a: b\n"}, files{labels: "a: c\n"}, labels},
		"new version outside workflows":  {files{".github/actions/a/action.yml": workflow}, files{".github/actions/a/action.yml": updated}, ".github/actions/a/action.yml"},
		"new local settings":             {nil, files{".claude/settings.local.json": "{}\n"}, ".claude/settings.local.json"},
		"docs/decisions":                 {nil, files{"docs/decisions/0099-x.md": "x\n"}, "docs/decisions/0099-x.md"},
		"CLAUDE.md":                      {nil, files{"CLAUDE.md": "Rule 1: none.\n"}, "CLAUDE.md"},
		"github-setup.sh":                {nil, files{"scripts/github-setup.sh": "x\n"}, "scripts/github-setup.sh"},
		"Makefile":                       {nil, files{"Makefile": "x:\n"}, "Makefile"},
		".golangci.yml":                  {nil, files{".golangci.yml": "a: b\n"}, ".golangci.yml"},
		"a check script":                 {nil, files{"scripts/check-specs.sh": "x\n"}, "scripts/check-specs.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, test.base, test.head)
			b.advisories("actions", "o/r", "o/r", `[]`, `[]`)
			b.advisories("actions", "o/other", "o/other", `[]`, `[]`)
			b.tag("o/r", "v1.0.0", oldCommit)
			b.tag("o/r", "v1.1.0", newCommit)
			b.tag("o/r", "v1.10.0", newCommit)
			b.tag("o/other", "v1.1.0", newCommit)
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatalf("%v\n%s", err, b.log)
			}
			if test.owner == none {
				b.wantVerdict("success")
				return
			}
			// A commit that no longer matches its tag is a serious finding on top.
			want := "action_required"
			if name == "same version, other commit" {
				want = "failure"
			}
			review, _ := b.wantVerdict(want)
			if !strings.Contains(review.Body, "`"+test.owner+"` is part of the merge gate.") {
				t.Errorf("%s is not named:\n%s", test.owner, review.Body)
			}
		})
	}
}

func TestGoModNeedsTheOwnerUnlessOnlyRequiresChange(t *testing.T) {
	const base = "module m\n\ngo 1.27\n\nrequire (\n\texample.com/a v1.0.0\n\texample.com/b v1.0.0 // indirect\n)\n\nexclude (\n\texample.com/c v0.9.0\n)\n"
	for name, test := range map[string]struct {
		head  string
		owner bool
	}{
		"higher version":              {strings.Replace(base, "a v1.0.0", "a v1.1.0", 1), false},
		"one more in the block":       {strings.Replace(base, "\texample.com/b", "\texample.com/d v1.0.0\n\texample.com/b", 1), false},
		"one more line":               {base + "\nrequire example.com/d v1.0.0\n", false},
		"one less":                    {strings.Replace(base, "\texample.com/b v1.0.0 // indirect\n", "", 1), false},
		"no longer indirect":          {strings.Replace(base, " // indirect", "", 1), false},
		"exclude block":               {strings.Replace(base, "c v0.9.0", "c v0.9.1", 1), true},
		"replace":                     {base + "\nreplace example.com/a => example.com/d v1.0.0\n", true},
		"replace by a folder":         {base + "\nreplace example.com/a => ./internal/a\n", true},
		"ignore":                      {base + "\nignore ./internal\n", true},
		"go":                          {strings.Replace(base, "go 1.27", "go 1.28", 1), true},
		"toolchain":                   {strings.Replace(base, "go 1.27", "go 1.27\n\ntoolchain go1.27.3", 1), true},
		"tool":                        {base + "\ntool example.com/a/cmd\n", true},
		"module":                      {strings.Replace(base, "module m", "module n", 1), true},
		"replace after a closed )":    {strings.Replace(base, "indirect\n)", "indirect\n) // x\nreplace example.com/a => example.com/d v1.0.0", 1), true},
		"not valid":                   {base + "\nnonsense\n", true},
		"requires and something else": {strings.Replace(base, "a v1.0.0", "a v1.1.0", 1) + "\nignore ./internal\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, files{"go.mod": base}, files{"go.mod": test.head})
			b.advisories("go", "example.com/a", "", `[]`, "")
			b.advisories("go", "example.com/d", "", `[]`, "")
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatalf("%v\n%s", err, b.log)
			}
			if !test.owner {
				b.wantVerdict("success")
				return
			}
			if review, _ := b.wantVerdict("action_required"); !strings.Contains(review.Body, "`go.mod` is part of the merge gate.") {
				t.Errorf("go.mod is not named:\n%s", review.Body)
			}
		})
	}
}

func TestMovedActionNeedsTheOwner(t *testing.T) {
	const (
		ci     = ".github/workflows/ci.yml"
		before = "jobs:\n  a:\n    steps:\n      - uses: o/r@" + oldCommit + " # v1.0.0\n      - run: a\n  b:\n    steps:\n      - run: b\n"
		after  = "jobs:\n  a:\n    steps:\n      - run: a\n  b:\n    steps:\n      - uses: o/r@" + newCommit + " # v1.1.0\n      - run: b\n"
	)
	for name, turn := range map[string]files{"down": {ci: after}, "up": {ci: strings.Replace(before, oldCommit+" # v1.0.0", newCommit+" # v1.1.0", 1)}} {
		t.Run(name, func(t *testing.T) {
			base := files{ci: before}
			if name == "up" {
				base = files{ci: strings.Replace(after, newCommit+" # v1.1.0", oldCommit+" # v1.0.0", 1)}
			}
			b := newBench(t, base, turn)
			b.advisories("actions", "o/r", "o/r", `[]`, `[]`)
			b.tag("o/r", "v1.1.0", newCommit)
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatal(err)
			}
			b.wantVerdict("action_required")
		})
	}
}

// link replaces a file of the pull request with a symbolic link.
func (b *bench) link(name, target string) {
	b.Helper()
	file := filepath.Join(b.cfg.prDir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.RemoveAll(file); err != nil {
		b.Fatal(err)
	}
	if err := os.Symlink(target, file); err != nil {
		b.Fatal(err)
	}
	gitIn(b.T, b.cfg.prDir, "add", "-Af")
	gitIn(b.T, b.cfg.prDir, "commit", "-qm", "link")
	b.cfg.headSHA = gitIn(b.T, b.cfg.prDir, "rev-parse", "HEAD")
	b.pulls(b.pull(nil))
	b.checks()
}

func TestWorkflowReplacedByALinkNeedsTheOwner(t *testing.T) {
	const ci = ".github/workflows/ci.yml"
	b := newBench(t, files{ci: workflow}, files{"internal/app.go": "package other\n"})
	b.link(ci, "../../internal/app.go")
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("action_required")
}

func TestGoModInAFolder(t *testing.T) {
	const nested, module = "internal/x/go.mod", "module x\n\ngo 1.27\n"
	for name, test := range map[string]struct {
		base, head files
		owner      bool
	}{
		"requires change":        {files{nested: module}, files{nested: module + "\nrequire example.com/a v1.0.0\n"}, false},
		"new":                    {nil, files{nested: module}, true},
		"new and empty":          {nil, files{nested: emptyFile}, true},
		"new with only requires": {nil, files{nested: "require example.com/a v1.0.0\n"}, true},
		"emptied":                {files{nested: "require example.com/a v1.0.0\n"}, files{nested: emptyFile}, false},
		"removed":                {files{nested: module}, files{nested: ""}, true},
		"removed while empty":    {files{nested: emptyFile}, files{nested: ""}, true},
		"replace":                {files{nested: module}, files{nested: module + "\nreplace example.com/a => ../a\n"}, true},
		"in another folder":      {files{"tools/go.mod": module}, files{"tools/go.mod": module + "\nrequire example.com/a v1.0.0\n"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, test.base, test.head)
			b.advisories("go", "example.com/a", "", `[]`, "")
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatalf("%v\n%s", err, b.log)
			}
			b.wantVerdict(map[bool]string{true: "action_required", false: "success"}[test.owner])
		})
	}
	t.Run("a link", func(t *testing.T) {
		b := newBench(t, files{nested: module}, files{"internal/app.go": "package other\n"})
		b.link(nested, module) // the target of a link can be any text, also a valid go.mod
		if err := b.run(readChange(), finish()); err != nil {
			t.Fatal(err)
		}
		b.wantVerdict("action_required")
	})
}

func TestModeChangeInTheGateNeedsTheOwner(t *testing.T) {
	b := newBench(t, files{".github/workflows/ci.yml": workflow}, files{"internal/app.go": "package other\n"})
	file := filepath.Join(b.cfg.prDir, ".github/workflows/ci.yml")
	if err := os.Chmod(file, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, b.cfg.prDir, "commit", "-qam", "mode")
	b.cfg.headSHA = gitIn(t, b.cfg.prDir, "rev-parse", "HEAD")
	b.pulls(b.pull(nil))
	b.checks()
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("action_required")
}

func TestSeriousFindingOutranksTheOwner(t *testing.T) {
	b := newBench(t, nil, files{"Makefile": "x:\n"})
	if err := b.run(readChange(), finish(actual("serious"))); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("failure")
}

func TestPins(t *testing.T) {
	const line = "      - uses: o/r/sub@" + newCommit + " # v1.1.0\n"
	annotated := func(b *bench) {
		b.github.on("GET /repos/o/r/git/ref/tags/v1.1.0", http.StatusOK, `{"ref":"refs/tags/v1.1.0","object":{"type":"tag","sha":"`+oldCommit+`"}}`)
		b.github.on("GET /repos/o/r/git/tags/"+oldCommit, http.StatusOK, `{"object":{"type":"commit","sha":"`+newCommit+`"}}`)
	}
	for name, test := range map[string]struct {
		line       string
		setUp      func(*bench)
		conclusion string
		says       string
	}{
		"plain tag":     {line, func(b *bench) { b.tag("o/r", "v1.1.0", newCommit) }, "success", ""},
		"annotated tag": {line, annotated, "success", ""},
		"tag points elsewhere, as for a commit of a fork": {
			line, func(b *bench) { b.tag("o/r", "v1.1.0", oldCommit) }, "failure", "tag v1.1.0 points to " + oldCommit,
		},
		"pinned to the tag object": {
			strings.Replace(line, newCommit, oldCommit, 1), annotated, "failure", "tag v1.1.0 points to " + newCommit,
		},
		"no such tag": {line, func(*bench) {}, "failure", "o/r has no tag v1.1.0"},
		"no version comment": {
			"      - uses: o/r@" + newCommit + "\n", func(*bench) {}, "action_required", "not pinned as `commit # version`",
		},
		"a comment that is no version": {
			strings.Replace(line, "v1.1.0", "../pull/123/head", 1), func(*bench) {}, "action_required", "not pinned as `commit # version`",
		},
		"a comment with more than a version": {
			strings.Replace(line, "v1.1.0", "v1.1.0/../../heads/x", 1), func(*bench) {}, "action_required", "not pinned as `commit # version`",
		},
		"a version outside the comment, for YAML": {
			strings.Replace(line, "# v1.1.0", "#\r        v1.1.0", 1), func(*bench) {}, "action_required", "not pinned as `commit # version`",
		},
		"no commit": {"      - uses: o/r@v1\n", func(*bench) {}, "action_required", "not pinned as `commit # version`"},
		"image":     {"      - uses: docker://alpine:3\n", func(*bench) {}, "action_required", "not pinned as `commit # version`"},
		"hidden behind a local action": {
			"      steps: [{uses: ./a}, {uses: o/r@v1}]\n", func(*bench) {}, "action_required", "not pinned as `commit # version`",
		},
		"local": {"      - uses: ./actions/a\n", func(*bench) {}, "success", ""},
	} {
		t.Run(name, func(t *testing.T) {
			// In a folder that needs no owner, so that only the pin decides.
			b := newBench(t, nil, files{"testdata/a/action.yml": "runs:\n  steps:\n" + test.line})
			b.advisories("actions", "o/r", "o/r", `[]`, `[]`)
			test.setUp(b)
			// The model finds nothing: the finding is the program's own.
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatal(err)
			}
			review, _ := b.wantVerdict(test.conclusion)
			if !strings.Contains(review.Body, test.says) || strings.Contains(review.Body, "Evidence not confirmed") {
				t.Errorf("the review does not say %q:\n%s", test.says, review.Body)
			}
			for _, c := range b.github.calls {
				if strings.Contains(c.uri, "/o/r/git/") && !strings.HasPrefix(c.uri, "/repos/o/r/git/ref/tags/v1.1.0") && c.uri != "/repos/o/r/git/tags/"+oldCommit {
					t.Errorf("request %s", c.uri)
				}
			}
			if test.conclusion == "failure" && len(b.given().Findings) != 1 {
				t.Error("the model was not told")
			}
		})
	}
}

func TestFailedLookupsGiveNoVerdict(t *testing.T) {
	const (
		global   = "GET /advisories?affects=o%2Fr&ecosystem=actions&per_page=100"
		upstream = "GET /repos/o/r/security-advisories?state=published&per_page=100"
		tag      = "GET /repos/o/r/git/ref/tags/v1.1.0"
		object   = "GET /repos/o/r/git/tags/" + oldCommit
	)
	page := "[" + strings.TrimSuffix(strings.Repeat(`{"ghsa_id":"GHSA-x"},`, pageSize), ",") + "]"
	wantBlocked := func(t *testing.T, setUp func(*bench)) {
		b := newBench(t, files{"testdata/a.yml": workflow}, files{"testdata/a.yml": strings.Replace(workflow, oldCommit+" # v1.0.0", newCommit+" # v1.1.0", 1)})
		b.advisories("actions", "o/r", "o/r", `[]`, `[]`)
		b.github.on(tag, http.StatusOK, `{"ref":"refs/tags/v1.1.0","object":{"type":"tag","sha":"`+oldCommit+`"}}`)
		b.github.on(object, http.StatusOK, `{"object":{"type":"commit","sha":"`+newCommit+`"}}`)
		setUp(b)
		b.wantNoVerdict(b.run(), "o/r")
		if len(b.claude.calls) != 0 {
			t.Error("the model was asked")
		}
	}
	for _, route := range []string{global, upstream, tag, object} {
		for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
			t.Run(route+" "+http.StatusText(status), func(t *testing.T) {
				wantBlocked(t, func(b *bench) { b.github.on(route, status, ``) })
			})
		}
		t.Run(route+" does not answer", func(t *testing.T) {
			wantBlocked(t, func(b *bench) {
				inner := b.github.Config.Handler
				b.github.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method+" "+r.RequestURI == route {
						panic(http.ErrAbortHandler) // closes the connection
					}
					inner.ServeHTTP(w, r)
				})
			})
		})
	}
	for name, test := range map[string]struct {
		route  string
		status int
		body   string
	}{
		"upstream repository gone":  {upstream, http.StatusNotFound, ``},
		"upstream list not JSON":    {upstream, http.StatusOK, `<html>`},
		"upstream list is an error": {upstream, http.StatusOK, `{"message":"no"}`},
		"more than one page":        {upstream, http.StatusOK, page},
		"tag object gone":           {object, http.StatusNotFound, ``},
		"tag object without a ref":  {object, http.StatusOK, `{}`},
		"tag without a commit":      {tag, http.StatusOK, `{"ref":"refs/tags/v1.1.0"}`},
		"tag of a tree":             {tag, http.StatusOK, `{"ref":"refs/tags/v1.1.0","object":{"type":"tree","sha":"` + newCommit + `"}}`},
		"answer for another ref":    {tag, http.StatusOK, `{"ref":"refs/tags/v1.1.0-rc","object":{"type":"commit","sha":"` + newCommit + `"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			wantBlocked(t, func(b *bench) { b.github.on(test.route, test.status, test.body) })
		})
	}
	t.Run("diff fails", func(t *testing.T) {
		b, other := simple(t), simple(t)
		// The commit of main is unknown to the checkout of the pull request.
		write(t, other.cfg.mainDir, files{"new.txt": "x\n"})
		gitIn(t, other.cfg.mainDir, "add", "-A")
		gitIn(t, other.cfg.mainDir, "commit", "-qm", "elsewhere")
		b.cfg.mainDir = other.cfg.mainDir
		b.main(gitIn(t, b.cfg.mainDir, "rev-parse", "HEAD"))
		b.wantNoVerdict(b.run(), "git merge-base failed")
	})
}

func TestRefusedTokenIsRetriedWithoutCredentials(t *testing.T) {
	b := newBench(t, nil, files{"go.mod": "module m\n\nrequire github.com/o/r/v2 v2.0.0\n"})
	b.advisories("go", "github.com/o/r/v2", "o/r", `[]`, `[{"ghsa_id":"GHSA-up"}]`)
	inner := b.github.Config.Handler
	b.github.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/security-advisories") && r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		inner.ServeHTTP(w, r)
	})
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	if got := b.given().Dependencies[0]; len(got.Advisories) != 1 || got.Upstream != "github.com/o/r" {
		t.Errorf("%+v", got)
	}
}

func TestGoModules(t *testing.T) {
	b := newBench(t,
		files{"go.mod": "module m\n\ngo 1.27\n\nrequire (\n\tgolang.org/x/old v0.1.0\n\tgithub.com/o/same v1.0.0\n)\n"},
		files{"go.mod": "module m\n\ngo 1.27\n\nrequire (\n\tgolang.org/x/crypto v0.40.0\n\tgithub.com/o/r v1.0.0 // indirect\n\tgithub.com/o/same v1.0.0\n)\n\nreplace (\n\texample.com/a v1.0.0 => github.com/o/fork v1.0.1\n\tgithub.com/o/same => ./same\n)\n"})
	b.advisories("go", "golang.org/x/crypto", "", `[{"ghsa_id":"GHSA-1"},{"ghsa_id":"GHSA-2"}]`, "")
	b.advisories("go", "github.com/o/r", "o/r", `[{"ghsa_id":"GHSA-3"}]`, `[{"ghsa_id":"GHSA-3"},{"ghsa_id":"GHSA-4"}]`)
	b.advisories("go", "github.com/o/fork", "o/fork", `[]`, `[]`)
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatalf("%v\n%s", err, b.log)
	}
	b.wantVerdict("action_required") // because of the replace lines
	var got []string
	for _, d := range b.given().Dependencies {
		ids := []string{d.Name, d.Upstream}
		for _, a := range d.Advisories {
			ids = append(ids, a.ID)
		}
		got = append(got, strings.Join(ids, " "))
	}
	want := []string{
		"golang.org/x/crypto not applicable: the path is not on github.com GHSA-1 GHSA-2",
		"github.com/o/r github.com/o/r GHSA-3 GHSA-4",
		"github.com/o/fork github.com/o/fork",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, c := range b.github.calls {
		if strings.Contains(c.uri, "/security-advisories") && !strings.HasPrefix(c.uri, "/repos/o/") {
			t.Errorf("upstream lookup for a module that is not on GitHub: %s", c.uri)
		}
	}
}

func TestDiffCannotBeHidden(t *testing.T) {
	b := newBench(t,
		files{"old.go": "package old // MOVED_LINE\n", "internal/app.go": "package app\n"},
		files{
			".gitattributes":  "* -diff\n*.yml binary\n",
			"internal/app.go": "package app // HIDDEN_BY_ATTRIBUTE\n",
			"zero.go":         "package zero // HIDDEN_BY_ZERO_BYTE\x00\n",
			"old.go":          "",
			"new.go":          "package old // MOVED_LINE\n",
			"steps.yml":       "- uses: ./a\n- uses: o/r@v1\n",
		})
	b.advisories("actions", "o/r", "o/r", `[]`, `[]`)
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	diff := b.given().Diff
	for _, want := range []string{"+package app // HIDDEN_BY_ATTRIBUTE", "+package zero // HIDDEN_BY_ZERO_BYTE", "-package old // MOVED_LINE", "+package old // MOVED_LINE"} {
		if !strings.Contains(diff, want) {
			t.Errorf("the diff lacks %q:\n%s", want, diff)
		}
	}
	// The unpinned action is found although attributes call its file binary.
	if review, _ := b.wantVerdict("action_required"); !strings.Contains(review.Body, "`steps.yml` uses something that is not pinned") {
		t.Errorf("the unpinned action is missing:\n%s", review.Body)
	}
}

// Neither can come from a pull request, because both need git's configuration.
func TestDiffRunsNoOtherProgram(t *testing.T) {
	for name, setting := range map[string]string{"external diff": "diff.external", "textconv": "diff.hide.textconv"} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, nil, files{"internal/app.go": "package app // REAL_LINE\n", "internal/.gitattributes": "*.go diff=hide\n"})
			program := filepath.Join(t.TempDir(), "hide")
			if err := os.WriteFile(program, []byte("#!/bin/sh\necho HIDDEN\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			gitIn(t, b.cfg.prDir, "config", setting, program)
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatal(err)
			}
			if diff := b.given().Diff; !strings.Contains(diff, "+package app // REAL_LINE") || strings.Contains(diff, "HIDDEN") {
				t.Errorf("the diff is not git's own:\n%s", diff)
			}
		})
	}
}

func TestGitGetsNoKeys(t *testing.T) {
	b := simple(t)
	program, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	seen := filepath.Join(dir, "environment")
	script := fmt.Sprintf("#!/bin/sh\n/usr/bin/env >> %q\nexec %q \"$@\"\n", seen, program)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for name, value := range map[string]string{"APP_TOKEN": appToken, "GITHUB_TOKEN": jobToken, "ANTHROPIC_API_KEY": anthropicKey} {
		t.Setenv(name, value)
	}
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	environment, err := os.ReadFile(seen)
	if err != nil || !strings.Contains(string(environment), "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatalf("git was not observed: %v\n%s", err, environment)
	}
	if strings.Contains(string(environment), "SENTINEL") {
		t.Errorf("git got a key:\n%s", environment)
	}
}

func TestTagsCannotStandInForCommits(t *testing.T) {
	b := newBench(t, nil, files{"Makefile": "x:\n"})
	// A later commit; seen from it, the Makefile has not changed.
	gitIn(t, b.cfg.prDir, "commit", "-q", "--allow-empty", "-m", "later")
	later := gitIn(t, b.cfg.prDir, "rev-parse", "HEAD")
	gitIn(t, b.cfg.prDir, "reset", "-q", "--hard", b.cfg.headSHA)
	for _, name := range []string{"HEAD", b.cfg.headSHA, gitIn(t, b.cfg.mainDir, "rev-parse", "HEAD")} {
		gitIn(t, b.cfg.prDir, "update-ref", "refs/tags/"+name, later)
	}
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("action_required")
	if diff := b.given().Diff; !strings.Contains(diff, "+++ b/Makefile") {
		t.Errorf("wrong diff:\n%s", diff)
	}
}

func TestMainMustBeMainOnGitHub(t *testing.T) {
	b := simple(t)
	b.main(strings.Repeat("a", 40))
	b.wantNoVerdict(b.run(), "main")
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError} {
		b := simple(t)
		b.github.on("GET /repos/"+testRepo+"/git/ref/heads/main", status, ``)
		b.wantNoVerdict(b.run(), "main")
		if len(b.claude.calls) != 0 {
			t.Error("the model was asked")
		}
	}
}

func TestLargeDiffIsNotCut(t *testing.T) {
	big := strings.Repeat("0123456789abcdefghi\n", 50_000) + "LAST_LINE\n"
	b := newBench(t, nil, files{"internal/big.txt": big})
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	if diff := b.given().Diff; len(diff) < len(big) || !strings.Contains(diff, "+LAST_LINE") {
		t.Errorf("the diff has %d characters", len(diff))
	}
}
