package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const (
	refMain = "main"
	refPR   = "pr"

	workflowDir    = ".github/workflows"
	reviewWorkflow = workflowDir + "/review.yml"
)

// What makes up the gate is decided here and nowhere else: a change to any of it
// needs the owner, whatever the model finds (issue 1, "Changes that always need the
// owner"). Three rules also look at the content: onlyHigherVersions, addModules for
// every go.mod, and freeDecision.
var (
	// Files in other folders count, .github/ and .claude/ among them.
	freeFolders = []string{"cmd", "internal", "docs", "openspec", "scripts", "testdata"}
	// Other files in the root count, because tools also obey files that do not exist
	// yet, such as GNUmakefile.
	freeRootFiles = []string{"README.md", "go.sum", "go.mod"}
	// These count although their folder is free. An entry that ends in / covers all
	// below it.
	ownerPaths = []string{decisionDir, "scripts/github-setup.sh", "scripts/check-*.sh"}
	// These count in any folder.
	ownerNames = []string{".shellcheckrc", "shellcheckrc"}
)

func inGate(file string) bool {
	folder, _, nested := strings.Cut(file, "/")
	if !nested {
		return !slices.Contains(freeRootFiles, file)
	}
	return !slices.Contains(freeFolders, folder) || slices.Contains(ownerNames, path.Base(file)) ||
		slices.ContainsFunc(ownerPaths, func(entry string) bool {
			if strings.HasSuffix(entry, "/") {
				return strings.HasPrefix(file, entry)
			}
			ok, _ := path.Match(entry, file)
			return ok
		})
}

// workspace is the two checkouts and the change between them.
type workspace struct {
	dir   string // checkout of the pull request; its history includes main
	roots map[string]*os.Root
	tip   string // commit of main
	base  string // commit where the change left main
	head  string // commit under review
}

func openWorkspace(ctx context.Context, cfg config, hub *github) (*workspace, error) {
	mainRoot, err := os.OpenRoot(cfg.mainDir)
	if err != nil {
		return nil, errors.New("the checkout of main is missing")
	}
	prRoot, err := os.OpenRoot(cfg.prDir)
	if err != nil {
		return nil, errors.New("the checkout of the pull request is missing")
	}
	head, err := git(ctx, cfg.prDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	// A verdict on other code than the commit it is posted on would be a false pass.
	if strings.TrimSpace(head) != cfg.headSHA {
		return nil, errors.New("the checkout is not at the commit under review")
	}
	tip, err := git(ctx, cfg.mainDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	// The diff, the owner's paths and the project rules all start from this checkout.
	tip = strings.TrimSpace(tip)
	upstream, err := hub.refCommit(ctx, cfg.repo, "heads/main")
	if err != nil {
		return nil, fmt.Errorf("look up main: %w", err)
	}
	if tip != upstream {
		return nil, errors.New("the checkout of main is not at the commit that main has on GitHub")
	}
	base, err := git(ctx, cfg.prDir, "merge-base", tip, cfg.headSHA)
	if err != nil {
		return nil, err
	}
	return &workspace{
		dir:   cfg.prDir,
		roots: map[string]*os.Root{refMain: mainRoot, refPR: prRoot},
		tip:   tip,
		base:  strings.TrimSpace(base),
		head:  cfg.headSHA,
	}, nil
}

// git runs one read-only git command without any of our environment, so that the
// keys reach no other process.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "--literal-pathspecs"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		log.Printf("git %q: %v: %q", args, err, stderr.String())
		return "", fmt.Errorf("git %s failed", args[0])
	}
	return string(out), nil
}

// diff compares the commit with the point where it left main, as GitHub does; an
// empty file means all of them. The fixed options keep a pull request from hiding
// part of its change: attributes cannot turn a file into a binary one or run a
// filter, and a moved file is a removal and an addition with all its lines.
func (w *workspace) diff(ctx context.Context, file string, options ...string) (string, error) {
	args := append([]string{"diff", "--text", "--no-ext-diff", "--no-textconv", "--no-renames"}, options...)
	args = append(args, w.base, w.head)
	if file != "" {
		args = append(args, "--", file)
	}
	return git(ctx, w.dir, args...)
}

// blob returns a file as it is at a commit. What is not a regular file, such as a
// symbolic link, gives git's own description of it, which no reader here accepts.
func (w *workspace) blob(ctx context.Context, commit, file string) (text string, found bool, err error) {
	entry, err := git(ctx, w.dir, "ls-tree", commit, "--", file)
	if err != nil || !strings.HasPrefix(entry, "100") { // the modes of regular files
		return entry, entry != "", err
	}
	text, err = git(ctx, w.dir, "cat-file", "blob", commit+":"+file)
	return text, true, err
}

// hunks returns the diff of one file from its first hunk on: the hunk headers, and the
// removed and added lines with their leading - or +.
func (w *workspace) hunks(ctx context.Context, file string) ([]string, error) {
	out, err := w.diff(ctx, file, "--unified=0")
	if err != nil {
		return nil, err
	}
	_, body, found := strings.Cut(out, "\n@@ ")
	if !found {
		return nil, nil // only the mode of the file changed, or an empty file
	}
	return strings.Split(strings.TrimRight("@@ "+body, "\r\n"), "\n"), nil
}

// change is what the program finds out itself, before the model is asked. The model
// gets it from get_change.
type change struct {
	Number       int           `json:"number"`
	Title        string        `json:"title"`
	Body         string        `json:"body"`
	Dependencies []*dependency `json:"dependencies"`
	// Findings are serious problems that the program itself can prove.
	Findings []finding `json:"program_findings"`
	Diff     string    `json:"diff"`

	// owner lists why only the owner may merge the change. The model is not told.
	owner []string
}

// dependency is one action or module that the change sets to a version.
type dependency struct {
	Ecosystem  string     `json:"ecosystem"` // GitHub's name for it: actions or go
	Name       string     `json:"name"`
	Upstream   string     `json:"upstream_repository"`
	Lines      []string   `json:"added_lines"`
	Advisories []advisory `json:"published_advisories"`
}

// advisory has the fields that GitHub's repository list and global database share,
// except for the fixed version, which each names differently.
type advisory struct {
	ID              string `json:"ghsa_id"`
	Severity        string `json:"severity"`
	Summary         string `json:"summary"`
	URL             string `json:"html_url"`
	PublishedAt     string `json:"published_at"`
	WithdrawnAt     string `json:"withdrawn_at,omitzero"`
	Vulnerabilities []struct {
		Package struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		Range        string `json:"vulnerable_version_range"`
		Patched      string `json:"patched_versions,omitzero"`
		FirstPatched string `json:"first_patched_version,omitzero"`
	} `json:"vulnerabilities"`
}

var (
	usesKey    = regexp.MustCompile(`\buses["']?\s*:`)
	usesAction = regexp.MustCompile(`\buses["']?\s*:\s*["']?([\w.-]+/[\w.-]+)(?:/[^\s"'@]*)?@[^\s"']+`)
	usesLocal  = regexp.MustCompile(`\buses["']?\s*:\s*["']?\./`)
	// pinnedUse is a whole line of the form used on main: `uses: owner/name@commit # v1.2.3`.
	// Its groups are all before the @, the repository, the commit and the tag. The tag
	// becomes part of a request, so nothing but a plain version may match. Only spaces may
	// separate the parts: \s would also match a carriage return, which ends the comment.
	pinnedUse = regexp.MustCompile(`^( *(?:- +)?uses: +([\w.-]+/[\w.-]+)(?:/[\w./-]+)?)@([0-9a-f]{40}) +# *(v?[0-9]+(?:\.[0-9]+){0,2}) *$`)
)

// onlyHigherVersions reports whether the hunks do nothing but set actions, where the
// file already uses them, to higher pinned versions. A hunk with another place in the
// new file than in the old one moves a line, and a moved step runs in another job.
func onlyHigherVersions(lines []string) bool {
	var removed, added [][]string
	for _, line := range lines {
		if place, ok := strings.CutPrefix(line, "@@ -"); ok {
			before, rest, _ := strings.Cut(place, " +")
			if after, _, _ := strings.Cut(rest, " @@"); before != after {
				return false
			}
			continue
		}
		pin := pinnedUse.FindStringSubmatch(line[1:])
		switch {
		case pin == nil:
			return false
		case line[0] == '-':
			removed = append(removed, pin)
		default:
			added = append(added, pin)
		}
	}
	return len(added) > 0 && slices.EqualFunc(removed, added, func(before, after []string) bool {
		return before[1] == after[1] && semver.Compare(version(before[4]), version(after[4])) < 0
	})
}

// version writes a tag that matched pinnedUse as package semver needs it.
func version(tag string) string { return "v" + strings.TrimPrefix(tag, "v") }

// inspect reads the diff and makes every lookup that the program is responsible
// for. Any failure is an error: a lookup that did not work must never look like one
// that found nothing (ADR 0016).
func (w *workspace) inspect(ctx context.Context, hub *github, pr pullRequest) (*change, error) {
	c := &change{Number: pr.Number, Title: pr.Title, Body: pr.Body}
	names, err := w.diff(ctx, "", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	if names == "" {
		return nil, errors.New("the pull request changes no files")
	}
	if c.Diff, err = w.diff(ctx, ""); err != nil {
		return nil, err
	}
	for _, file := range strings.Split(strings.TrimSuffix(names, "\x00"), "\x00") {
		lines, err := w.hunks(ctx, file)
		if err != nil {
			return nil, err
		}
		isYAML := path.Ext(file) == ".yml" || path.Ext(file) == ".yaml"
		needsOwner := inGate(file)
		switch {
		case isYAML:
			for _, line := range lines {
				if text, added := strings.CutPrefix(line, "+"); added {
					if err := c.addActions(ctx, hub, file, text); err != nil {
						return nil, err
					}
				}
			}
			if path.Dir(file) == workflowDir && file != reviewWorkflow && onlyHigherVersions(lines) {
				needsOwner = false
			}
		case path.Base(file) == "go.mod":
			onlyRequires, err := c.addModules(ctx, hub, w, file)
			if err != nil {
				return nil, err
			}
			needsOwner = needsOwner || !onlyRequires
		case strings.HasPrefix(file, decisionDir):
			free, err := w.freeDecision(ctx, file, lines)
			if err != nil {
				return nil, err
			}
			needsOwner = !free
		}
		if needsOwner {
			c.owner = append(c.owner, fmt.Sprintf("`%s` is part of the merge gate.", file))
		}
	}
	return c, nil
}

// addActions handles one added line of a YAML file.
func (c *change) addActions(ctx context.Context, hub *github, file, text string) error {
	for _, action := range usesAction.FindAllStringSubmatch(text, -1) {
		if err := c.addDependency(ctx, hub, "actions", action[1], file, text); err != nil {
			return err
		}
	}
	if len(usesKey.FindAllString(text, -1)) <= len(usesLocal.FindAllString(text, -1)) {
		return nil // no action, or only local ones
	}
	pin := pinnedUse.FindStringSubmatch(text)
	if pin == nil {
		c.owner = append(c.owner, fmt.Sprintf("`%s` uses something that is not pinned as `commit # version`, so the pin cannot be checked.", file))
		return nil
	}
	repo, commit, tag := pin[2], pin[3], pin[4]
	tagged, err := hub.refCommit(ctx, repo, "tags/"+tag)
	if err != nil {
		return fmt.Errorf("tag %s of %s: %w", tag, repo, err)
	}
	if tagged == commit {
		return nil
	}
	why := fmt.Sprintf("In %s, tag %s points to %s. The pinned commit is a different one, and it may exist only in a fork.", repo, tag, tagged)
	if tagged == "" {
		why = fmt.Sprintf("%s has no tag %s, so nothing shows that the pinned commit is a release of it.", repo, tag)
	}
	c.Findings = append(c.Findings, finding{
		Kind:     "security_hole",
		Title:    fmt.Sprintf("The commit pinned for %s is not %s", repo, tag),
		File:     &file,
		Quote:    strings.TrimSpace(text),
		Source:   refPR + ":" + file,
		Why:      why,
		Severity: severitySerious,
	})
	return nil
}

// addModules looks up every module version that a go.mod newly requires or puts in the
// place of another. It reports whether the file was there before, is there now, and
// changed nothing but requirements. It uses Go's own parser, because a line in a block
// does not say whether it is a requirement.
func (c *change) addModules(ctx context.Context, hub *github, w *workspace, file string) (onlyRequires bool, err error) {
	var parsed [2]*modfile.File
	both := true
	for i, commit := range []string{w.base, w.head} {
		text, found, err := w.blob(ctx, commit, file)
		if err != nil {
			return false, err
		}
		both = both && found
		parsed[i], _ = modfile.Parse(file, []byte(text), nil) // nil if it is not valid
	}
	old, current := parsed[0], parsed[1]
	if old == nil || current == nil {
		c.owner = append(c.owner, fmt.Sprintf("`%s` cannot be parsed, so its modules were not looked up.", file))
		return false, nil
	}
	known := modules(old)
	for _, m := range modules(current) {
		if !slices.Contains(known, m) {
			if err := c.addDependency(ctx, hub, "go", m.Path, file, m.Path+" "+m.Version); err != nil {
				return false, err
			}
		}
	}
	return both && withoutRequires(old) == withoutRequires(current), nil
}

// modules lists the module versions that a go.mod requires or replaces others with. A
// replacement by a folder has no version and nothing to look up.
func modules(file *modfile.File) []module.Version {
	var list []module.Version
	for _, r := range file.Require {
		list = append(list, r.Mod)
	}
	for _, r := range file.Replace {
		if r.New.Version != "" {
			list = append(list, r.New)
		}
	}
	return list
}

// withoutRequires formats all of a go.mod but its requirements. It changes the file.
func withoutRequires(file *modfile.File) string {
	for _, r := range slices.Clone(file.Require) {
		_ = file.DropRequire(r.Mod.Path) // never fails
	}
	file.Cleanup()
	return string(modfile.Format(file.Syntax))
}

// addDependency records the line and looks up the advisories of a dependency it has
// not seen yet, so that the model cannot forget to. It asks the global database and
// the upstream repository: the advisory on aphelion pull request 35 is only in the
// second.
func (c *change) addDependency(ctx context.Context, hub *github, ecosystem, name, file, text string) error {
	line := file + ": " + strings.TrimSpace(text)
	for _, d := range c.Dependencies {
		if d.Ecosystem == ecosystem && d.Name == name {
			d.Lines = append(d.Lines, line)
			return nil
		}
	}
	d := &dependency{Ecosystem: ecosystem, Name: name, Upstream: "not applicable: the path is not on github.com", Lines: []string{line}, Advisories: []advisory{}}
	c.Dependencies = append(c.Dependencies, d)

	query := url.Values{"ecosystem": {ecosystem}, "affects": {name}, "per_page": {fmt.Sprint(pageSize)}}
	lists := []string{"/advisories?" + query.Encode()}
	repo, hosted := strings.CutPrefix(name, "github.com/")
	if ecosystem == "actions" || hosted {
		owner, rest, _ := strings.Cut(repo, "/")
		project, _, _ := strings.Cut(rest, "/")
		d.Upstream = "github.com/" + owner + "/" + project
		lists = append(lists, fmt.Sprintf("/repos/%s/%s/security-advisories?state=published&per_page=%d", url.PathEscape(owner), url.PathEscape(project), pageSize))
	}
	for _, address := range lists {
		var list []advisory
		if err := hub.getPublic(ctx, address, &list); err != nil {
			return fmt.Errorf("advisories for %s: %w", name, err)
		}
		if len(list) >= pageSize {
			// The rest would be missing without a sign of it.
			return fmt.Errorf("advisories for %s: more than one page", name)
		}
		for _, a := range list {
			if !slices.ContainsFunc(d.Advisories, func(known advisory) bool { return known.ID == a.ID }) {
				d.Advisories = append(d.Advisories, a)
			}
		}
	}
	return nil
}

// getPublic reads public data of any repository. The job's token has no permission
// for some of it, such as advisories, so a refusal is followed by the same read
// without credentials (ADR 0016).
func (g *github) getPublic(ctx context.Context, address string, out any) error {
	err := g.get(ctx, address, out)
	status, ok := errors.AsType[statusError](err)
	if ok && !status.limited && (status.code == http.StatusUnauthorized || status.code == http.StatusForbidden || status.code == http.StatusNotFound) {
		anonymous := *g
		anonymous.token = ""
		return anonymous.get(ctx, address, out)
	}
	return err
}

// refCommit returns the commit that a ref, such as tags/v1.2.3, points to in the
// repository itself, or "" if it has no such ref. The advisories of an action are read
// before its tag, so a missing repository has already been an error.
func (g *github) refCommit(ctx context.Context, repo, ref string) (string, error) {
	type object struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	var answer struct {
		Ref    string `json:"ref"` // only in the first answer
		Object object `json:"object"`
	}
	err := g.getPublic(ctx, fmt.Sprintf("/repos/%s/git/ref/%s", repo, ref), &answer)
	if status, ok := errors.AsType[statusError](err); ok && status.code == http.StatusNotFound {
		return "", nil
	}
	if err == nil && answer.Ref != "refs/"+ref {
		return "", errors.New("GitHub answered for another ref")
	}
	for err == nil && answer.Object.Type == "tag" { // an annotated tag is an object of its own
		tag := answer.Object.SHA
		answer.Object = object{} // or an answer without one would repeat the request forever
		err = g.getPublic(ctx, fmt.Sprintf("/repos/%s/git/tags/%s", repo, tag), &answer)
	}
	if err == nil && answer.Object.Type != "commit" {
		err = errors.New("the ref does not point to a commit")
	}
	return answer.Object.SHA, err
}
