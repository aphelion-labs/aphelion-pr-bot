package main

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

// looked is what the model got for one path of GitHub, and the review that followed.
func looked(t *testing.T, path, answer string) (content map[string]any, notChecked string) {
	t.Helper()
	b := simple(t)
	b.github.on("GET "+path, http.StatusOK, answer)
	got, isError := b.toolResult("github_get", quoted(githubInput{Path: path}))
	if isError {
		t.Fatal(got)
	}
	var envelope struct {
		Content map[string]any `json:"content"`
	}
	b.decode(got, &envelope)
	review, _ := b.wantVerdict("success")
	_, notChecked, _ = strings.Cut(review.Body, "### Not checked")
	return envelope.Content, notChecked
}

func recorded(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// wantReduced checks that nothing but the allowed fields is left.
func wantReduced(t *testing.T, content map[string]any) (messages, filesOf []any) {
	t.Helper()
	for name := range content {
		if !slices.Contains([]string{"commit_messages", "files", "left_out"}, name) {
			t.Errorf("field %q is left", name)
		}
	}
	for _, file := range content["files"].([]any) {
		for name := range file.(map[string]any) {
			if !slices.Contains([]string{"filename", "previous_filename", "status", "patch", "patch_left_out"}, name) {
				t.Errorf("field %q of a file is left", name)
			}
		}
	}
	return content["commit_messages"].([]any), content["files"].([]any)
}

func TestRecordedComparison(t *testing.T) {
	const path = "/repos/amannn/action-semantic-pull-request/compare/v6.1.2...v6.1.4"
	answer := recorded(t, "action-semantic-pull-request-compare.json")
	content, notChecked := looked(t, path, answer)
	messages, list := wantReduced(t, content)
	if len(messages) != 5 || len(list) != 9 {
		t.Errorf("%d messages and %d files", len(messages), len(list))
	}

	var original struct {
		Files []map[string]any `json:"files"`
	}
	if err := json.Unmarshal([]byte(answer), &original); err != nil {
		t.Fatal(err)
	}
	for i, file := range original.Files {
		got := list[i].(map[string]any)
		if got["filename"] != file["filename"] || got["status"] != file["status"] || got["patch"] != file["patch"] {
			t.Errorf("file %d differs: %v", i, got["filename"])
		}
		if (file["patch"] == nil) != (got["patch_left_out"] == true) {
			t.Errorf("%v: patch_left_out is %v", file["filename"], got["patch_left_out"])
		}
	}
	const want = "GitHub left out the patches of 1 of 9 files"
	if content["left_out"] != want || !strings.Contains(notChecked, "`github_get "+path+"`: "+want) {
		t.Errorf("result says %v, review says %q", content["left_out"], notChecked)
	}
}

func TestRecordedCommit(t *testing.T) {
	content, notChecked := looked(t, "/repos/amannn/action-semantic-pull-request/commits/24e6f016c1e110f5353026c0b6129a4118b9146c",
		recorded(t, "action-semantic-pull-request-commit.json"))
	messages, list := wantReduced(t, content)
	file := list[0].(map[string]any)
	if len(messages) != 1 || len(list) != 1 || file["status"] != "renamed" || file["previous_filename"] != ".github/workflows/versioning.yml" || file["patch"] == nil {
		t.Errorf("%v", slices.Sorted(maps.Keys(file)))
	}
	if content["left_out"] != nil || notChecked != "" {
		t.Errorf("result says %v, review says %q", content["left_out"], notChecked)
	}
}

func TestWhatGitHubLeavesOut(t *testing.T) {
	file := func(i int) string { return fmt.Sprintf(`{"filename":"f%d","status":"added","patch":"+x"}`, i) }
	many := func(count int) string {
		list := make([]string, count)
		for i := range list {
			list[i] = file(i)
		}
		return strings.Join(list, ",")
	}
	const renamed = `{"filename":"new","previous_filename":"old","status":"renamed","changes":0}`
	for name, test := range map[string]struct{ path, answer, want string }{
		"all there": {"/repos/o/r/compare/a...b", `{"total_commits":1,"commits":[{"commit":{"message":"m"}}],"files":[` + many(299) + `]}`, ""},
		"300 files": {
			"/repos/o/r/compare/a...b", `{"total_commits":1,"commits":[{"commit":{"message":"m"}}],"files":[` + many(300) + `]}`,
			"GitHub left out perhaps more files, because it lists at most 300",
		},
		"300 files of a commit": {
			"/repos/o/r/commits/heads/main", `{"commit":{"message":"m"},"files":[` + many(300) + `]}`,
			"GitHub left out perhaps more files, because it lists at most 300",
		},
		"commits": {
			"/repos/o/r/compare/a...b", `{"total_commits":561,"commits":[{"commit":{"message":"m"}}],"files":[]}`,
			"GitHub left out 560 of 561 commits",
		},
		"a plain rename": {
			"/repos/o/r/compare/a...b", `{"total_commits":1,"commits":[{"commit":{"message":"m"}}],"files":[` + renamed + `]}`,
			"GitHub left out the patches of 1 of 1 files",
		},
		"everything": {
			"/repos/o/r/compare/a...b", `{"total_commits":3,"commits":[{"commit":{"message":"m"}}],"files":[` + many(299) + `,` + renamed + `]}`,
			"GitHub left out the patches of 1 of 300 files; perhaps more files, because it lists at most 300; 2 of 3 commits",
		},
	} {
		t.Run(name, func(t *testing.T) {
			content, notChecked := looked(t, test.path, test.answer)
			wantReduced(t, content)
			if got, _ := content["left_out"].(string); got != test.want || !strings.Contains(notChecked, test.want) || (test.want == "") != (notChecked == "") {
				t.Errorf("result says %q, review says %q, want %q", got, notChecked, test.want)
			}
		})
	}
}

func TestOtherAnswersStayWhole(t *testing.T) {
	for path, answer := range map[string]string{
		"/repos/o/r/commits/abc/check-runs": `{"total_count":1,"check_runs":[]}`,
		"/repos/o/r/commits/abc/status":     `{"sha":"abc","state":"success","statuses":[]}`,
		"/repos/o/r/releases/tags/v1":       `{"commit":{"message":"m"},"body":"notes"}`,
	} {
		content, _ := looked(t, path, answer)
		if quoted(content) == "" || content["files"] != nil || content["commit_messages"] != nil {
			t.Errorf("%s was reduced: %v", path, content)
		}
	}
	b := simple(t)
	b.github.on("GET /repos/o/r/commits/abc/pulls", http.StatusOK, `[{"number":3}]`)
	if got, isError := b.toolResult("github_get", `{"path":"/repos/o/r/commits/abc/pulls"}`); isError || !strings.Contains(got, `"content":[{"number":3}]`) {
		t.Error(got)
	}
}
