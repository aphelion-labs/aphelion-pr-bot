package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestReadFile(t *testing.T) {
	base := files{"lines.txt": "one\ntwo\nthree\nfour\n"}
	for input, want := range map[string]string{
		`{"ref":"main","path":"lines.txt"}`:                              `"1: one\n2: two\n3: three\n4: four\n"`,
		`{"ref":"main","path":"lines.txt","start_line":2,"end_line":3}`:  `"2: two\n3: three\n"`,
		`{"ref":"main","path":"lines.txt","start_line":4}`:               `"4: four\n"`,
		`{"ref":"main","path":"lines.txt","start_line":-3,"end_line":1}`: `"1: one\n"`,
		`{"ref":"main","path":"lines.txt","start_line":3,"end_line":99}`: `"3: three\n4: four\n"`,
		`{"ref":"pr","path":"lines.txt"}`:                                `"1: changed\n"`,
	} {
		b := newBench(t, base, files{"lines.txt": "changed\n"})
		if got, isError := b.toolResult("read_file", input); isError || !strings.Contains(got, `"untrusted":true,"content":`+want) {
			t.Errorf("%s: %s", input, got)
		}
	}
}

func TestReadFileStaysInTheCheckout(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"../pr/internal/app.go", "../../secret.txt", "docs/../internal/app.go", "docs/../../pr/internal/app.go", "/etc/passwd", outside,
		"link-absolute", "link-relative", "link-environ", "link-dir/passwd", "", ".", "missing",
	} {
		b := newBench(t, nil, files{"internal/app.go": "package other\n"})
		for name, target := range map[string]string{
			"link-absolute": outside, "link-relative": "../../../../../../../../../../" + outside,
			"link-environ": "/proc/self/environ", "link-dir": "/etc",
		} {
			if err := os.Symlink(target, filepath.Join(b.cfg.prDir, name)); err != nil {
				t.Fatal(err)
			}
		}
		box := &toolbox{tree: must(openWorkspace(t.Context(), b.cfg, newGitHub(b.github.URL, ""))), seen: map[string]string{}}
		for _, ref := range []string{"pr", "main", "elsewhere"} {
			if _, content, err := box.readFile(t.Context(), fileInput{Ref: ref, Path: path}); err == nil {
				t.Errorf("%s:%s is readable: %v", ref, path, content)
			}
			if box.confirmed(finding{Source: ref + ":" + path, Quote: "OUTSIDE_SECRET"}) {
				t.Errorf("%s:%s confirms a quote", ref, path)
			}
		}
		if got, isError := b.toolResult("read_file", quoted(fileInput{Ref: "pr", Path: path})); !isError || strings.Contains(got, "OUTSIDE_SECRET") {
			t.Errorf("%s: %s", path, got)
		}
	}
}

func TestSearchFiles(t *testing.T) {
	b := newBench(t, files{"a/b.txt": "x\nneedle 1\n", "bin": "needle\x00"}, files{"a/b.txt": "x\ny\nneedle 2\n"})
	if err := os.Symlink("/etc", filepath.Join(b.cfg.prDir, "link")); err != nil {
		t.Fatal(err)
	}
	if got, isError := b.toolResult("search_files", `{"ref":"pr","pattern":"^needle \\d$|root:"}`); isError || !strings.Contains(got, `"content":"pr:a/b.txt:3: needle 2\n"`) {
		t.Error(got)
	}
	b = newBench(t, files{"a/b.txt": "needle 1\n"}, files{"a/b.txt": "gone\n"})
	if got, isError := b.toolResult("search_files", `{"ref":"main","pattern":"needle"}`); isError || !strings.Contains(got, "main:a/b.txt:1: needle 1") {
		t.Error(got)
	}
	if got, isError := simple(t).toolResult("search_files", `{"ref":"main","pattern":"("}`); !isError {
		t.Error(got)
	}
}

func TestGithubGet(t *testing.T) {
	b := simple(t)
	b.github.on("GET /repos/o/r/contents/f?ref=v1", http.StatusOK, "plain <text>\n")
	if got, isError := b.toolResult("github_get", `{"path":"/repos/o/r/contents/f?ref=v1"}`); isError || !strings.Contains(got, `"content":"plain <text>\n"`) {
		t.Error(got)
	}
	b = simple(t)
	b.github.on("GET /advisories?affects=x", http.StatusOK, `[{"range":"\u003c 1"}]`)
	if got, isError := b.toolResult("github_get", `{"path":"/advisories?affects=x"}`); isError || !strings.Contains(got, `"content":[{"range":"< 1"}]`) {
		t.Error(got)
	}
}

func TestFailedRequestOfTheModelGivesNoVerdict(t *testing.T) {
	ask := turn("tool_use", tokens{}, use("toolu_2", "github_get", `{"path":"/repos/o/r"}`), use("toolu_3", "read_file", `{"ref":"pr","path":"internal/app.go"}`))
	for name, answer := range map[string]response{
		"403 with no requests left": {status: http.StatusForbidden, header: map[string]string{"X-RateLimit-Remaining": "0"}},
		"403 with Retry-After":      {status: http.StatusForbidden, header: map[string]string{"Retry-After": "0"}},
		"429":                       {status: http.StatusTooManyRequests},
		"500":                       {status: http.StatusInternalServerError},
		"502":                       {status: http.StatusBadGateway},
	} {
		b := simple(t)
		b.github.routes["GET /repos/o/r"] = answer
		b.wantNoVerdict(b.run(readChange(), ask), fmt.Sprintf("HTTP %d from GitHub", answer.status))
		if len(b.claude.calls) != 2 {
			t.Errorf("%s: %d requests to Anthropic", name, len(b.claude.calls))
		}
	}

	b := simple(t)
	inner := b.github.Config.Handler
	b.github.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r" {
			panic(http.ErrAbortHandler) // closes the connection
		}
		inner.ServeHTTP(w, r)
	})
	b.wantNoVerdict(b.run(readChange(), ask), "was not answered")
}

func TestGuessOfTheModelIsNoFailure(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized, http.StatusGone, http.StatusUnprocessableEntity} {
		b := simple(t)
		b.github.on("GET /repos/o/r", status, ``)
		if got, isError := b.toolResult("github_get", `{"path":"/repos/o/r"}`); !isError || !strings.Contains(got, fmt.Sprintf("HTTP %d", status)) {
			t.Errorf("HTTP %d: %s", status, got)
		}
		b.wantVerdict("success")
	}
}

func TestReadsAreRepeatedAndPostsAreNot(t *testing.T) {
	// fail lets the first requests to a path fail.
	fail := func(b *bench, path string, times int) *int {
		tries := 0
		inner := b.github.Config.Handler
		b.github.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == path {
				if tries++; tries <= times {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			}
			inner.ServeHTTP(w, r)
		})
		return &tries
	}
	b := simple(t)
	b.github.on("GET /repos/o/r", http.StatusOK, `"answer"`)
	tries := fail(b, "/repos/o/r", 2)
	if got, isError := b.toolResult("github_get", `{"path":"/repos/o/r"}`); isError || *tries != 3 {
		t.Errorf("%d tries: %s", *tries, got)
	}

	// GitHub asks not to repeat a rate-limited request unless it says when.
	b = simple(t)
	count := 0
	inner := b.github.Config.Handler
	b.github.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r" {
			count++
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		inner.ServeHTTP(w, r)
	})
	b.wantNoVerdict(b.run(readChange(), turn("tool_use", tokens{}, use("toolu_2", "github_get", `{"path":"/repos/o/r"}`))), "a rate limit")
	if count != 1 {
		t.Errorf("a rate-limited request was sent %d times", count)
	}

	b = simple(t)
	tries = fail(b, "/repos/"+testRepo+"/pulls/7/reviews", 1)
	b.wantNoVerdict(b.run(readChange(), finish()), "could not be posted")
	if *tries != 1 {
		t.Errorf("the review was posted %d times", *tries)
	}
}

func TestGithubGetRefuses(t *testing.T) {
	for _, input := range []string{
		`{"path":"https://example.com/repos/o/r"}`,
		`{"path":"//example.com/repos/o/r"}`,
		`{"path":"http:/repos/o/r"}`,
		`{"path":"http:repos/o/r"}`,
		`{"path":"@example.com/repos/o/r"}`,
		`{"path":"/user"}`,
		`{"path":"/repos"}`,
		`{"path":"/reposx/o/r"}`,
		`{"path":"/advisoriesx"}`,
		`{"path":"/orgs/aphelion-labs"}`,
		`{"path":"/repos/../user"}`,
		`{"path":"/repos/o/r/../../../user"}`,
		`{"path":"/repos/%2e%2e/user"}`,
		`{"path":"/repos/o%2F..%2F..%2Fuser"}`,
		`{"path":"/repos//user"}`,
		`{"path":""}`,
		`{"path":"/repos/o/r","method":"DELETE"}`,
		`{"path":"/repos/o/r","host":"example.com"}`,
	} {
		b := simple(t)
		if got, isError := b.toolResult("github_get", input); !isError || strings.Contains(got, "GitHub") && strings.Contains(got, "HTTP") {
			t.Errorf("%s: %s", input, got)
		}
		for _, c := range b.github.calls {
			if c.auth == "Bearer "+jobToken && c.uri != "/repos/"+testRepo+"/git/ref/heads/main" {
				t.Errorf("%s reached GitHub as %s %s", input, c.method, c.uri)
			}
		}
	}
}

func TestRedirects(t *testing.T) {
	reached := 0
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		_, _ = fmt.Fprint(w, `"ELSEWHERE"`)
	}))
	defer elsewhere.Close()
	redirect := func(b *bench, from, to string) {
		b.github.routes["GET "+from] = response{status: http.StatusMovedPermanently, header: map[string]string{"Location": to}}
	}

	b := simple(t)
	redirect(b, "/repos/o/r/tarball", elsewhere.URL+"/x")
	if got, isError := b.toolResult("github_get", `{"path":"/repos/o/r/tarball"}`); !isError || strings.Contains(got, elsewhere.URL) || reached != 0 {
		t.Errorf("another host: %s, reached %d times", got, reached)
	}
	b = simple(t)
	redirect(b, "/repos/old/r", "/repositories/1")
	b.github.on("GET /repositories/1", http.StatusOK, `"renamed"`)
	if got, isError := b.toolResult("github_get", `{"path":"/repos/old/r"}`); isError || !strings.Contains(got, "renamed") {
		t.Errorf("a renamed repository: %s", got)
	}
	b = simple(t)
	redirect(b, "/repos/loop/r", "/repos/loop/r")
	if got, isError := b.toolResult("github_get", `{"path":"/repos/loop/r"}`); !isError {
		t.Errorf("a loop: %s", got)
	}
}

func TestToolResultLimit(t *testing.T) {
	big := strings.Repeat("é", maxToolResult)
	for tool, input := range map[string]string{
		"read_file":    `{"ref":"main","path":"big.txt"}`,
		"search_files": `{"ref":"main","pattern":"é"}`,
		"github_get":   `{"path":"/repos/o/r/contents/big"}`,
	} {
		b := newBench(t, files{"big.txt": big + "\n"}, files{"internal/app.go": "package other\n"})
		b.github.on("GET /repos/o/r/contents/big", http.StatusOK, big)
		got, isError := b.toolResult(tool, input)
		if !isError || strings.Contains(got, "é") || !strings.Contains(got, "the limit is 50000") || !strings.Contains(got, "ask for less") {
			t.Errorf("%s: %.200s", tool, got)
		}
	}
	// Characters count, not bytes: this one is over 50,000 bytes and under the limit.
	b := newBench(t, files{"fits.txt": strings.Repeat("é", maxToolResult-200) + "\n"}, files{"internal/app.go": "package other\n"})
	if got, isError := b.toolResult("read_file", `{"ref":"main","path":"fits.txt"}`); isError {
		t.Errorf("%.200s", got)
	}
}
