package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
)

const decisionDir = "docs/decisions/"

var (
	decisionName = regexp.MustCompile(`^docs/decisions/[0-9]{4}-[^/]*\.md$`)
	// proposedRow is a row of the README's table with exactly three cells. GitHub does
	// not show a fourth one, so it could hide what the third one says. A carriage return
	// ends a line in Markdown but not in git, so it could put text outside the table.
	proposedRow = regexp.MustCompile(`^\| \[[^|\r]*\|[^|\r]*\| proposed \|$`)
)

// frontMatter returns the value of a key in the text between a first line --- and the
// next one. It is "" unless exactly one line there has the key, so that a status can
// be read in one way only (issue 1, "Program").
func frontMatter(text, key string) string {
	lines := strings.Split(text, "\n")
	end := slices.Index(lines[1:], "---")
	if lines[0] != "---" || end < 0 {
		return ""
	}
	value, count := "", 0
	for _, line := range lines[1 : end+1] {
		if strings.Contains(line, "\r") {
			return "" // ends a line in YAML, so there may be a second status
		}
		if rest, ok := strings.CutPrefix(line, key+":"); ok {
			value = strings.Trim(rest, " ")
			count++
		}
	}
	if count != 1 {
		return ""
	}
	return value
}

// freeDecision reports whether a changed file in docs/decisions/ is one of the two
// harmless kinds: a decision that is only proposed, or rows of the README's table for
// such decisions. All else there can change the rules that the bot applies.
func (w *workspace) freeDecision(ctx context.Context, file string, lines []string) (bool, error) {
	if file == decisionDir+"README.md" {
		return !slices.ContainsFunc(lines, func(line string) bool {
			changed := strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")
			return changed && !proposedRow.MatchString(line[1:])
		}), nil
	}
	if !decisionName.MatchString(file) {
		return false, nil
	}
	changed, _, err := w.blob(ctx, w.head, file)
	if err != nil {
		return false, err
	}
	// The tip and not the merge base: the owner may have accepted it since.
	current, onMain, err := w.blob(ctx, w.tip, file)
	if err != nil {
		return false, err
	}
	return frontMatter(changed, "status") == "proposed" && (!onMain || frontMatter(current, "status") == "proposed"), nil
}

// rules returns the part of the first message that holds the project rules. They come
// from main, never from the pull request: CLAUDE.md, and a list of the accepted
// decisions, which the model reads with read_file. Unread names each decision whose
// status is none that the project uses, so that no rule is dropped in silence.
func (w *workspace) rules(ctx context.Context) (text string, unread []string, err error) {
	claude, err := fs.ReadFile(w.roots[refMain].FS(), "CLAUDE.md")
	if err != nil {
		return "", nil, errors.New("main has no readable CLAUDE.md")
	}
	names, err := git(ctx, w.dir, "ls-tree", "-z", "--name-only", w.tip, "--", decisionDir)
	if err != nil {
		return "", nil, err
	}
	accepted := ""
	for _, name := range strings.Split(names, "\x00") {
		if !decisionName.MatchString(name) {
			continue
		}
		decision, _, err := w.blob(ctx, w.tip, name)
		if err != nil {
			return "", nil, err
		}
		switch status := frontMatter(decision, "status"); {
		case status == "accepted":
			accepted += fmt.Sprintf("- %s: %s\n", name, strings.Trim(frontMatter(decision, "title"), `"`))
		case status == "proposed", status == "rejected", status == "deprecated", strings.HasPrefix(status, "superseded by "):
		default:
			unread = append(unread, fmt.Sprintf("`%s`: its status on main cannot be read, so it was not applied as a rule", name))
		}
	}
	if accepted == "" {
		accepted = "None is accepted.\n"
	}
	return fmt.Sprintf("The project rules, from main:\n\n<file path=\"CLAUDE.md\">\n%s\n</file>\n\nThe accepted decision records on main. No other record is a rule.\n\n%s", claude, accepted), unread, nil
}
