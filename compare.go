package main

import (
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
)

// maxListedFiles is how many files GitHub lists at most for a comparison, and on one
// page of a commit: https://docs.github.com/en/rest/commits/commits
const maxListedFiles = 300

var reducible = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(compare|commits)/`)

// comparison is what a review needs of GitHub's answer to a comparison or a single
// commit; the rest is bookkeeping (issue 1, "Size of a lookup").
type comparison struct {
	Messages []string       `json:"commit_messages"`
	Files    []comparedFile `json:"files"`
	LeftOut  string         `json:"left_out,omitzero"`
}

type comparedFile struct {
	Name    string  `json:"filename"`
	OldName string  `json:"previous_filename,omitzero"`
	Status  string  `json:"status"`
	Patch   *string `json:"patch,omitzero"`
	NoPatch bool    `json:"patch_left_out,omitzero"`
}

// reduce returns false for any other answer, such as the checks of a commit.
func reduce(data []byte) (comparison, bool) {
	type commit struct {
		Message string `json:"message"`
	}
	var answer struct {
		Commit  *commit `json:"commit"` // of a single commit
		Commits []struct {
			Commit commit `json:"commit"`
		} `json:"commits"` // of a comparison
		TotalCommits int            `json:"total_commits"`
		Files        []comparedFile `json:"files"`
	}
	if json.Unmarshal(data, &answer) != nil || answer.Commit == nil && answer.Commits == nil {
		return comparison{}, false
	}
	short := comparison{Files: answer.Files}
	if answer.Commit != nil {
		short.Messages = append(short.Messages, answer.Commit.Message)
	}
	for _, c := range answer.Commits {
		short.Messages = append(short.Messages, c.Commit.Message)
	}

	var leftOut []string
	missing := 0
	for i := range short.Files {
		if short.Files[i].Patch == nil {
			short.Files[i].NoPatch = true
			missing++
		}
	}
	if missing > 0 {
		leftOut = append(leftOut, fmt.Sprintf("the patches of %d of %d files", missing, len(short.Files)))
	}
	if len(short.Files) >= maxListedFiles {
		leftOut = append(leftOut, fmt.Sprintf("perhaps more files, because it lists at most %d", maxListedFiles))
	}
	if answer.TotalCommits > len(answer.Commits) {
		leftOut = append(leftOut, fmt.Sprintf("%d of %d commits", answer.TotalCommits-len(answer.Commits), answer.TotalCommits))
	}
	if len(leftOut) > 0 {
		short.LeftOut = "GitHub left out " + strings.Join(leftOut, "; ")
	}
	return short, true
}
