package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	testRepo     = "aphelion-labs/aphelion"
	testClientID = "Iv23testclient"

	// Sentinels: no test may find one of these where it does not belong.
	appToken     = "ghs_POSTING_TOKEN_SENTINEL"
	jobToken     = "ghs_JOB_TOKEN_SENTINEL"
	anthropicKey = "sk-ant-KEY_SENTINEL"
)

// files maps a path to its content; an empty content removes the file.
type files map[string]string

// emptyFile is the content of a file that is there and has none.
const emptyFile = "(empty)"

// call is one request that a fake server received.
type call struct {
	method, uri, auth, body string
}

type response struct {
	status int
	body   string
	header map[string]string
}

// fakeGitHub answers from routes, keyed by "METHOD /path" with the query for a GET.
// A test replaces single routes. An unknown route is a 404, as on GitHub.
type fakeGitHub struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []call
	routes map[string]response
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{routes: map[string]response{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, call{r.Method, r.RequestURI, r.Header.Get("Authorization"), string(body)})
		answer, ok := f.routes[r.Method+" "+r.RequestURI]
		if !ok {
			answer = response{status: http.StatusNotFound, body: `{"message":"Not Found"}`}
		}
		if answer.status >= http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0") // keeps the retries short
		}
		for name, value := range answer.header {
			w.Header().Set(name, value)
		}
		w.WriteHeader(answer.status)
		_, _ = io.WriteString(w, answer.body)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitHub) on(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[route] = response{status: status, body: body}
}

// fakeClaude answers request n with turns[n]; a request after the last turn fails
// the test.
type fakeClaude struct {
	*httptest.Server
	mu    sync.Mutex
	calls []call
	turns []response
}

func newFakeClaude(t *testing.T) *fakeClaude {
	f := &fakeClaude{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, call{r.Method, r.RequestURI, r.Header.Get("Authorization"), string(body)})
		if len(f.calls) > len(f.turns) {
			t.Errorf("unexpected request %d to Anthropic", len(f.calls))
			w.WriteHeader(http.StatusTeapot)
			return
		}
		turn := f.turns[len(f.calls)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After-Ms", "1") // keeps the SDK's own retries short
		}
		w.WriteHeader(turn.status)
		_, _ = io.WriteString(w, turn.body)
	}))
	t.Cleanup(f.Close)
	return f
}

func quoted(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

type tokens struct{ input, cacheWrite, cacheRead, output int }

// turn is a complete streamed response with the given content blocks.
func turn(stop string, used tokens, blocks ...string) response {
	var out strings.Builder
	event := func(name, data string) { fmt.Fprintf(&out, "event: %s\ndata: %s\n\n", name, data) }
	event("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":1}}}`,
		used.input, used.cacheWrite, used.cacheRead))
	for i, block := range blocks {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, block))
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
	}
	event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null},"usage":{"output_tokens":%d}}`, quoted(stop), used.output))
	event("message_stop", `{"type":"message_stop"}`)
	return response{status: http.StatusOK, body: out.String()}
}

func thinking(signature string) string {
	return fmt.Sprintf(`{"type":"thinking","thinking":"","signature":%s}`, quoted(signature))
}

func text(content string) string {
	return fmt.Sprintf(`{"type":"text","text":%s}`, quoted(content))
}

func use(id, tool, input string) string {
	return fmt.Sprintf(`{"type":"tool_use","id":%s,"name":%s,"input":%s}`, quoted(id), quoted(tool), input)
}

// readChange is the usual first turn: the model asks for the change.
func readChange() response {
	return turn("tool_use", tokens{input: 10, output: 10}, thinking("sig-1"), use("toolu_1", "get_change", `{}`))
}

func answerJSON(findings ...finding) string {
	return quoted(answer{Findings: append([]finding{}, findings...), NotChecked: []string{}, Summary: "It changes a file."})
}

func finish(findings ...finding) response {
	return turn("end_turn", tokens{input: 10, output: 10}, thinking("sig-2"), text(answerJSON(findings...)))
}

// bench is one run of the program against the two fakes and a real git repository.
type bench struct {
	*testing.T
	cfg    config
	github *fakeGitHub
	claude *fakeClaude
	log    *bytes.Buffer
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir string, content files) {
	t.Helper()
	for name, text := range content {
		file := filepath.Join(dir, name)
		if text == "" {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(strings.TrimPrefix(text, emptyFile)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// newBench commits base to main and head on a branch, and prepares the answers for
// an eligible pull request without earlier checks.
func newBench(t *testing.T, base, head files) *bench {
	t.Helper()
	root := t.TempDir()
	pr, main := filepath.Join(root, "pr"), filepath.Join(root, "main")
	if err := os.Mkdir(pr, 0o755); err != nil {
		t.Fatal(err)
	}
	start := files{"CLAUDE.md": "Rule 1: be kind.\n", "docs/decisions/README.md": "0001 Decisions\n", "internal/app.go": "package app\n"}
	maps.Copy(start, base)
	gitIn(t, pr, "init", "-q", "-b", "main")
	write(t, pr, start)
	gitIn(t, pr, "add", "-Af")
	gitIn(t, pr, "commit", "-qm", "base")
	gitIn(t, pr, "switch", "-qc", "change")
	write(t, pr, head)
	gitIn(t, pr, "add", "-Af")
	gitIn(t, pr, "commit", "-qm", "head")
	gitIn(t, pr, "worktree", "add", "-q", "--detach", main, "main")

	b := &bench{T: t, github: newFakeGitHub(t), claude: newFakeClaude(t), log: &bytes.Buffer{}}
	b.cfg = config{
		repo: testRepo, headSHA: gitIn(t, pr, "rev-parse", "HEAD"), mainDir: main, prDir: pr,
		appClientID: testClientID, appToken: appToken, jobToken: jobToken, anthropicKey: anthropicKey,
		githubURL: b.github.URL, anthropicURL: b.claude.URL,
	}
	log.SetOutput(b.log)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	b.pulls(b.pull(nil))
	b.checks()
	b.main(gitIn(t, main, "rev-parse", "HEAD"))
	b.github.on("POST /repos/"+testRepo+"/pulls/7/reviews", http.StatusOK, `{"html_url":"https://github.com/review"}`)
	b.github.on("POST /repos/"+testRepo+"/check-runs", http.StatusCreated, `{}`)
	return b
}

// simple is a bench with a change that needs no lookups and no owner.
func simple(t *testing.T) *bench {
	return newBench(t, nil, files{"internal/app.go": "package app\n\nvar answer = 42\n"})
}

// pull is the eligible pull request, changed by edit.
func (b *bench) pull(edit func(*pullRequest)) pullRequest {
	pr := pullRequest{Number: 7, State: "open", Title: "feat: answer", Body: "Closes #3"}
	pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = b.cfg.headSHA, testRepo, "main"
	if edit != nil {
		edit(&pr)
	}
	return pr
}

func (b *bench) pulls(list ...pullRequest) {
	b.github.on(fmt.Sprintf("GET /repos/%s/commits/%s/pulls?per_page=100", testRepo, b.cfg.headSHA), http.StatusOK, quoted(list))
}

// main sets the commit that main has on GitHub.
func (b *bench) main(commit string) {
	b.github.on("GET /repos/"+testRepo+"/git/ref/heads/main", http.StatusOK, fmt.Sprintf(`{"ref":"refs/heads/main","object":{"type":"commit","sha":%s}}`, quoted(commit)))
}

// moveMain commits to main after the change has left it.
func (b *bench) moveMain(content files) {
	write(b.T, b.cfg.mainDir, content)
	gitIn(b.T, b.cfg.mainDir, "add", "-Af")
	gitIn(b.T, b.cfg.mainDir, "commit", "-qm", "later")
	b.main(gitIn(b.T, b.cfg.mainDir, "rev-parse", "HEAD"))
}

func check(clientID, conclusion string) string {
	return fmt.Sprintf(`{"name":"aphelion-review","conclusion":%s,"app":{"client_id":%s}}`, quoted(conclusion), quoted(clientID))
}

func (b *bench) checksRoute() string {
	return fmt.Sprintf("GET /repos/%s/commits/%s/check-runs?check_name=aphelion-review&filter=all&per_page=100", testRepo, b.cfg.headSHA)
}

func (b *bench) checks(runs ...string) {
	b.github.on(b.checksRoute(), http.StatusOK, fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, len(runs), strings.Join(runs, ",")))
}

func (b *bench) advisories(ecosystem, name, repo, global, upstream string) {
	b.github.on(fmt.Sprintf("GET /advisories?affects=%s&ecosystem=%s&per_page=100", strings.NewReplacer("/", "%2F").Replace(name), ecosystem), http.StatusOK, global)
	if repo != "" {
		b.github.on("GET /repos/"+repo+"/security-advisories?state=published&per_page=100", http.StatusOK, upstream)
	}
}

func (b *bench) tag(repo, tag, commit string) {
	b.github.on("GET /repos/"+repo+"/git/ref/tags/"+tag, http.StatusOK, fmt.Sprintf(`{"ref":%s,"object":{"type":"commit","sha":%s}}`, quoted("refs/tags/"+tag), quoted(commit)))
}

func (b *bench) run(turns ...response) error {
	b.claude.turns = turns
	return run(context.Background(), b.cfg)
}

// posts returns everything written to GitHub, in order.
func (b *bench) posts() []call {
	return slices.DeleteFunc(slices.Clone(b.github.calls), func(c call) bool { return c.method == http.MethodGet })
}

type postedReview struct {
	CommitID string `json:"commit_id"`
	Event    string `json:"event"`
	Body     string `json:"body"`
}

type postedCheck struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

// wantVerdict checks that the review was posted before the check, both once, and
// that the check has the conclusion.
func (b *bench) wantVerdict(conclusion string) (postedReview, postedCheck) {
	b.Helper()
	posts := b.posts()
	if len(posts) != 2 || !strings.HasSuffix(posts[0].uri, "/reviews") || !strings.HasSuffix(posts[1].uri, "/check-runs") {
		b.Fatalf("want a review and then a check, got %v\nlog:\n%s", posts, b.log)
	}
	var review postedReview
	var check postedCheck
	b.decode(posts[0].body, &review)
	b.decode(posts[1].body, &check)
	if review.Event != "COMMENT" || review.CommitID != b.cfg.headSHA {
		b.Errorf("review has event %q and commit %q", review.Event, review.CommitID)
	}
	b.wantCheck(check, conclusion)
	return review, check
}

// wantNoVerdict checks that only the check action_required was posted, with the
// reason in its title.
func (b *bench) wantNoVerdict(err error, reason string) {
	b.Helper()
	if err == nil {
		b.Error("run returned no error")
	}
	posts := b.posts()
	if len(posts) != 1 || !strings.HasSuffix(posts[0].uri, "/check-runs") {
		b.Fatalf("want only a check, got %v\nlog:\n%s", posts, b.log)
	}
	var check postedCheck
	b.decode(posts[0].body, &check)
	b.wantCheck(check, "action_required")
	if !strings.Contains(check.Output.Title, reason) {
		b.Errorf("title %q does not say %q", check.Output.Title, reason)
	}
}

func (b *bench) wantCheck(check postedCheck, conclusion string) {
	b.Helper()
	if check.Conclusion != conclusion {
		b.Errorf("conclusion %q, want %q (title %q)", check.Conclusion, conclusion, check.Output.Title)
	}
	if check.Name != "aphelion-review" || check.HeadSHA != b.cfg.headSHA || check.Status != "completed" {
		b.Errorf("wrong check: %+v", check)
	}
}

func (b *bench) decode(data string, out any) {
	b.Helper()
	if err := json.Unmarshal([]byte(data), out); err != nil {
		b.Fatalf("%v in %s", err, data)
	}
}

// toolResult runs one tool through the whole program and returns what the model got.
func (b *bench) toolResult(tool, input string) (result string, isError bool) {
	b.Helper()
	if err := b.run(readChange(), turn("tool_use", tokens{}, use("toolu_2", tool, input)), finish()); err != nil {
		b.Fatalf("%v\nlog:\n%s", err, b.log)
	}
	last := b.results(2)[0]
	return last.text, last.isError
}

type toolAnswer struct {
	text    string
	isError bool
}

// results returns what the tools gave the model in request n, counted from 0.
func (b *bench) results(n int) []toolAnswer {
	b.Helper()
	var request struct {
		Messages []struct {
			Content []struct {
				Type    string `json:"type"`
				IsError bool   `json:"is_error"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	b.decode(b.claude.calls[n].body, &request)
	var list []toolAnswer
	for _, block := range request.Messages[len(request.Messages)-1].Content {
		if block.Type != "tool_result" {
			b.Fatalf("the last message has a %s", block.Type)
		}
		list = append(list, toolAnswer{block.Content[0].Text, block.IsError})
	}
	return list
}
