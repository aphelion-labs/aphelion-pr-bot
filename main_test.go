package main

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func pointer[T any](v T) *T { return &v }

// actual is a finding whose quote is in the pull request of the simple bench.
func actual(severity string) finding {
	return finding{
		Kind: "breakage", Title: "The answer is wrong", File: pointer("internal/app.go"), Line: pointer(3),
		Quote: "var answer = 42", Source: "pr:internal/app.go", Why: "It should be 41.", Severity: severity,
	}
}

func TestVerdictComesFromTheFindings(t *testing.T) {
	for name, test := range map[string]struct {
		findings   []finding
		conclusion string
	}{
		"none":              {nil, "success"},
		"minor":             {[]finding{actual("minor")}, "success"},
		"serious":           {[]finding{actual("serious")}, "failure"},
		"serious and minor": {[]finding{actual("minor"), actual("serious"), actual("minor")}, "failure"},
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			if err := b.run(readChange(), finish(test.findings...)); err != nil {
				t.Fatal(err)
			}
			review, check := b.wantVerdict(test.conclusion)
			if got := strings.Count(review.Body, "The answer is wrong"); got != len(test.findings) {
				t.Errorf("%d findings in the review, want %d:\n%s", got, len(test.findings), review.Body)
			}
			if !strings.Contains(check.Output.Summary, "https://github.com/review") {
				t.Errorf("the check does not link the review: %q", check.Output.Summary)
			}
		})
	}
}

func TestEveryFailureBlocks(t *testing.T) {
	failure := func(status int) []response {
		answer := response{status: status, body: `{"type":"error","error":{"type":"api_error","message":"no"}}`}
		if status == http.StatusBadRequest {
			return []response{answer} // not retried by the SDK
		}
		return []response{answer, answer, answer}
	}
	stop := func(reason string) []response {
		return []response{readChange(), turn(reason, tokens{output: 5}, text(answerJSON()))}
	}
	cut := finish()
	cut.body, _, _ = strings.Cut(cut.body, "event: message_delta")
	broken := finish()
	broken.body, _, _ = strings.Cut(broken.body, "event: message_delta")
	broken.body += "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"

	for name, test := range map[string]struct {
		turns  []response
		reason string
	}{
		"refusal":                   {stop("refusal"), `"refusal"`},
		"max_tokens":                {stop("max_tokens"), `"max_tokens"`},
		"schema_enforcement_failed": {stop("schema_enforcement_failed"), `"schema_enforcement_failed"`},
		"context window":            {stop("model_context_window_exceeded"), `"model_context_window_exceeded"`},
		"pause_turn":                {stop("pause_turn"), `"pause_turn"`},
		"unknown stop reason":       {stop("something_new"), `"something_new"`},
		"stream cut off":            {[]response{readChange(), cut}, `""`},
		"error in the stream":       {[]response{readChange(), broken}, "Anthropic API"},
		"tool_use without a tool":   {stop("tool_use"), "called none"},
		"invalid JSON":              {[]response{readChange(), turn("end_turn", tokens{}, text(`{"findings": [`))}, "not valid JSON"},
		"no text at all":            {[]response{readChange(), turn("end_turn", tokens{}, thinking("s"))}, "not valid JSON"},
		"empty object":              {[]response{readChange(), turn("end_turn", tokens{}, text(`{}`))}, "incomplete"},
		"findings null":             {[]response{readChange(), turn("end_turn", tokens{}, text(`{"findings":null,"not_checked":[],"summary":"s"}`))}, "incomplete"},
		"findings twice":            {[]response{readChange(), turn("end_turn", tokens{}, text(`{"findings":[],"not_checked":[],"summary":"s","findings":[]}`))}, "not valid JSON"},
		"unknown severity":          {[]response{readChange(), finish(actual("Serious"))}, "severity"},
		"get_change never called":   {[]response{finish()}, "without calling get_change"},
		"HTTP 400":                  {failure(http.StatusBadRequest), "HTTP 400"},
		"HTTP 429":                  {failure(http.StatusTooManyRequests), "HTTP 429"},
		"HTTP 500":                  {failure(http.StatusInternalServerError), "HTTP 500"},
		"HTTP 529":                  {failure(529), "HTTP 529"},
		"HTTP 500 later":            {append([]response{readChange()}, failure(http.StatusInternalServerError)...), "HTTP 500"},
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			b.wantNoVerdict(b.run(test.turns...), test.reason)
			if len(b.claude.calls) != len(test.turns) {
				t.Errorf("%d requests to Anthropic, want %d", len(b.claude.calls), len(test.turns))
			}
		})
	}
}

func TestOnlyTheLastTextBlockIsRead(t *testing.T) {
	b := simple(t)
	if err := b.run(readChange(), turn("end_turn", tokens{}, text("I am done."), text(answerJSON(actual("serious"))))); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("failure")
}

func TestConclusionIsNeverAPassByAccident(t *testing.T) {
	for result := outcome(-1); result < 10; result++ {
		got := conclusion(result)
		if !slices.Contains([]string{"success", "failure", "action_required"}, got) {
			t.Errorf("outcome %d gives %q", result, got)
		}
		if (got == "success") != (result == clean) {
			t.Errorf("outcome %d gives %q", result, got)
		}
	}
	var zero report
	if conclusion(zero.outcome) != "action_required" {
		t.Error("an empty report does not block")
	}
}

func TestReviewThatCannotBePostedGivesNoVerdict(t *testing.T) {
	for _, severity := range []string{"minor", "serious"} {
		b := simple(t)
		b.github.on("POST /repos/"+testRepo+"/pulls/7/reviews", http.StatusUnprocessableEntity, `{}`)
		err := b.run(readChange(), finish(actual(severity)))
		if err == nil {
			t.Error("run returned no error")
		}
		posts := b.posts()
		var check postedCheck
		b.decode(posts[len(posts)-1].body, &check)
		b.wantCheck(check, "action_required")
		if len(posts) != 2 || !strings.Contains(check.Output.Title, "could not be posted") {
			t.Errorf("posts %v", posts)
		}
	}
}

func TestCheckThatCannotBePostedIsAnError(t *testing.T) {
	b := simple(t)
	b.github.on("POST /repos/"+testRepo+"/check-runs", http.StatusForbidden, `{}`)
	if err := b.run(readChange(), finish()); err == nil {
		t.Error("run returned no error")
	}
}

func TestMissingKeys(t *testing.T) {
	b := simple(t)
	b.cfg.anthropicKey = ""
	b.wantNoVerdict(b.run(), "ANTHROPIC_API_KEY")

	b = simple(t)
	b.cfg.jobToken = ""
	b.wantNoVerdict(b.run(), "GITHUB_TOKEN")

	for name, clear := range map[string]func(*config){
		"APP_TOKEN":         func(c *config) { c.appToken = "" },
		"APP_CLIENT_ID":     func(c *config) { c.appClientID = "" },
		"HEAD_SHA":          func(c *config) { c.headSHA = "" },
		"GITHUB_REPOSITORY": func(c *config) { c.repo = "" },
	} {
		b := simple(t)
		clear(&b.cfg)
		if err := b.run(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("without %s: %v", name, err)
		}
		if len(b.github.calls) != 0 {
			t.Errorf("without %s: %v", name, b.github.calls)
		}
	}
}

func TestIneligibleCommitsCostNothing(t *testing.T) {
	for name, setUp := range map[string]func(*bench){
		"draft":           func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.Draft = true })) },
		"fork":            func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.Head.Repo.FullName = "someone/aphelion" })) },
		"deleted fork":    func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.Head.Repo.FullName = "" })) },
		"other base":      func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.Base.Ref = "release" })) },
		"closed":          func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.State = "closed" })) },
		"no longer head":  func(b *bench) { b.pulls(b.pull(func(p *pullRequest) { p.Head.SHA = strings.Repeat("a", 40) })) },
		"no pull request": func(b *bench) { b.pulls() },
		"passed before":   func(b *bench) { b.checks(check(testClientID, "success")) },
		"failed before":   func(b *bench) { b.checks(check(testClientID, "failure")) },
		"passed, then no verdict": func(b *bench) {
			b.checks(check(testClientID, "action_required"), check(testClientID, "success"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			setUp(b)
			if err := b.run(); err != nil {
				t.Error(err)
			}
			if len(b.claude.calls) != 0 || len(b.posts()) != 0 {
				t.Errorf("Anthropic got %v, GitHub got %v", b.claude.calls, b.posts())
			}
		})
	}
}

func TestCommitWithoutVerdictIsReviewed(t *testing.T) {
	for name, run := range map[string]string{
		"no verdict before":                 check(testClientID, "action_required"),
		"passed by another app":             check("Iv1.other", "success"),
		"passed by GitHub Actions, no app":  check("", "success"),
		"another check of this App (never)": strings.Replace(check(testClientID, "success"), "aphelion-review", "other", 1),
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			b.checks(run)
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatal(err)
			}
			b.wantVerdict("success")
		})
	}
}

func TestUnreadableChecksOrPullRequestsPostNothing(t *testing.T) {
	for name, setUp := range map[string]func(*bench){
		"checks fail": func(b *bench) { b.github.on(b.checksRoute(), http.StatusBadGateway, ``) },
		"more checks than one page": func(b *bench) {
			b.github.on(b.checksRoute(), http.StatusOK, `{"total_count":101,"check_runs":[]}`)
		},
		"more pull requests than one page": func(b *bench) {
			b.pulls(slices.Repeat([]pullRequest{b.pull(func(p *pullRequest) { p.State = "closed" })}, 100)...)
		},
		"pull requests fail": func(b *bench) {
			b.github.on(fmt.Sprintf("GET /repos/%s/commits/%s/pulls?per_page=100", testRepo, b.cfg.headSHA), http.StatusBadGateway, ``)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			setUp(b)
			if err := b.run(); err == nil {
				t.Error("run returned no error")
			}
			if len(b.claude.calls) != 0 || len(b.posts()) != 0 {
				t.Errorf("Anthropic got %v, GitHub got %v", b.claude.calls, b.posts())
			}
		})
	}
}

func TestVerdictOfAnotherRunStands(t *testing.T) {
	b := simple(t)
	b.claude.turns = []response{readChange(), finish()}
	// The other run posts its verdict while this one waits for the model.
	inner := b.claude.Config.Handler
	b.claude.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.checks(check(testClientID, "failure"))
		inner.ServeHTTP(w, r)
	})
	if err := b.run(b.claude.turns...); err == nil {
		t.Error("run returned no error")
	}
	if len(b.posts()) != 0 {
		t.Errorf("posted %v", b.posts())
	}
}

func TestTwoPullRequestsWithTheSameHead(t *testing.T) {
	for name, edit := range map[string]func(*pullRequest){
		"both eligible": func(p *pullRequest) { p.Number = 8 },
		"one draft":     func(p *pullRequest) { p.Number, p.Draft = 8, true },
		"another base":  func(p *pullRequest) { p.Number, p.Base.Ref = 8, "release" },
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			b.pulls(b.pull(nil), b.pull(edit))
			b.wantNoVerdict(b.run(), "2 open pull requests")
		})
	}
	for name, edit := range map[string]func(*pullRequest){
		"one fork":   func(p *pullRequest) { p.Number, p.Head.Repo.FullName = 8, "someone/aphelion" },
		"one closed": func(p *pullRequest) { p.Number, p.State = 8, "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			b := simple(t)
			b.pulls(b.pull(edit), b.pull(nil), b.pull(edit))
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatal(err)
			}
			b.wantVerdict("success")
		})
	}
}

func TestCheckoutOfAnotherCommitBlocks(t *testing.T) {
	b := simple(t)
	gitIn(t, b.cfg.prDir, "switch", "-q", "--detach", "HEAD~1")
	b.wantNoVerdict(b.run(), "not at the commit under review")
}

func TestEvidenceIsChecked(t *testing.T) {
	invented := func(severity string) finding {
		f := actual(severity)
		f.Quote = "var answer = 41"
		return f
	}
	b := simple(t)
	if err := b.run(readChange(), finish(invented("serious"), invented("minor"), actual("minor"))); err != nil {
		t.Fatal(err)
	}
	review, _ := b.wantVerdict("failure")
	if strings.Count(review.Body, "Evidence not confirmed") != 1 {
		t.Errorf("the serious finding is not marked:\n%s", review.Body)
	}
	if !strings.Contains(review.Body, "is not in the source they name: 1.") || strings.Count(review.Body, "The answer is wrong") != 2 {
		t.Errorf("the minor finding is not dropped and counted:\n%s", review.Body)
	}

	// Dropping a minor finding does not block.
	b = simple(t)
	if err := b.run(readChange(), finish(invented("minor"))); err != nil {
		t.Fatal(err)
	}
	b.wantVerdict("success")
}

func TestQuoteSources(t *testing.T) {
	b := simple(t)
	b.github.on("GET /repos/o/r/releases/tags/v1", http.StatusOK, `{"body":"Say \"hi\"\n\tto \u003cb\u003e"}`)
	quote := func(source, quote string) finding {
		return finding{Title: "T-" + source, Kind: "other", Source: source, Quote: quote, Severity: "minor"}
	}
	good := []finding{
		quote("main:CLAUDE.md", "Rule 1:  be kind."),
		quote("get_change", "var answer = 42"),
		quote("get_change", "feat: answer"),
		quote("github_get /repos/o/r/releases/tags/v1", `Say "hi" to <b>`),
	}
	bad := []finding{
		quote("main:internal/app.go", "var answer = 42"),
		quote("get_change", ""),
		quote("get_change", " \n"),
		quote("nowhere", "var answer = 42"),
		quote("pr:../pr/internal/app.go", "var answer = 42"),
	}
	look := turn("tool_use", tokens{}, use("toolu_2", "github_get", `{"path":"/repos/o/r/releases/tags/v1"}`))
	if err := b.run(readChange(), look, finish(slices.Concat(good, bad)...)); err != nil {
		t.Fatal(err)
	}
	review, _ := b.wantVerdict("success")
	if got := strings.Count(review.Body, "T-"); got != len(good) {
		t.Errorf("%d of %d true quotes found:\n%s", got, len(good), review.Body)
	}
	if !strings.Contains(review.Body, fmt.Sprintf("name: %d.", len(bad))) {
		t.Errorf("not all false quotes were dropped:\n%s", review.Body)
	}
}

func TestReviewText(t *testing.T) {
	b := simple(t)
	f := actual("serious")
	f.Title, f.Why = "Ask @arnav-exe", "@dependabot merge"
	reply := answer{Findings: []finding{f}, NotChecked: []string{"The @team page"}, Summary: "By @someone."}
	if err := b.run(readChange(), turn("end_turn", tokens{input: 100_000, cacheWrite: 200_000, cacheRead: 3_000_000, output: 40_000}, text(quoted(reply)))); err != nil {
		t.Fatal(err)
	}
	review, _ := b.wantVerdict("failure")
	for _, mention := range []string{"@arnav-exe", "@dependabot", "@team", "@someone"} {
		if strings.Contains(review.Body, mention) || !strings.Contains(review.Body, strings.Replace(mention, "@", "@\u200b", 1)) {
			t.Errorf("%s is not inert", mention)
		}
	}
	// Verdict and commit, findings with a link, what was not checked, cost: in this order.
	at := 0
	for _, part := range []string{
		"**Serious findings: 1.** Reviewed at " + b.cfg.headSHA,
		"[internal/app.go:3](https://github.com/aphelion-labs/aphelion/blob/" + b.cfg.headSHA + "/internal/app.go#L3)",
		"### Not checked",
		"Cost: ",
	} {
		next := strings.Index(review.Body[at:], part)
		if next < 0 {
			t.Fatalf("%q is missing or out of order:\n%s", part, review.Body)
		}
		at += next
	}
}

func TestPostedTextIsInert(t *testing.T) {
	// Each of these did something on GitHub before: a mention, or hiding the rest.
	attacks := []string{"@name", "&#64;name", "&#x40;name", "&commat;name", "<!-- hidden", "<details>", "<a href=x>"}
	b := simple(t)
	var findings []finding
	for _, attack := range attacks {
		f := actual("serious")
		f.Title, f.Why, f.Quote, f.File = attack, "\n"+attack, attack, pointer("internal/\n"+attack)
		findings = append(findings, f)
	}
	reply := answer{Findings: findings, NotChecked: attacks, Summary: strings.Join(attacks, "\n")}
	if err := b.run(readChange(), turn("end_turn", tokens{}, text(quoted(reply)))); err != nil {
		t.Fatal(err)
	}
	review, _ := b.wantVerdict("failure")
	posted := []string{review.Body}

	gate := newGitHub(b.github.URL, appToken)
	if err := gate.postCheck(t.Context(), testRepo, b.cfg.headSHA, noVerdict, strings.Join(attacks, " "), strings.Join(attacks, "\n")); err != nil {
		t.Fatal(err)
	}
	var check postedCheck
	posts := b.posts()
	b.decode(posts[len(posts)-1].body, &check)
	posted = append(posted, check.Output.Title, check.Output.Summary)
	for i, content := range posted {
		for _, attack := range attacks {
			if strings.Contains(content, attack) {
				t.Errorf("posted text %d still contains %q", i, attack)
			}
		}
	}
}

func TestPassSaysWhatWasNotChecked(t *testing.T) {
	for count, want := range map[int]string{0: "No serious finding", 1: "No serious finding, not checked: 1", 3: "No serious finding, not checked: 3"} {
		b := simple(t)
		reply := answer{Findings: []finding{}, NotChecked: slices.Repeat([]string{"Something"}, count), Summary: "s"}
		if err := b.run(readChange(), turn("end_turn", tokens{}, text(quoted(reply)))); err != nil {
			t.Fatal(err)
		}
		if _, check := b.wantVerdict("success"); check.Output.Title != want {
			t.Errorf("title %q, want %q", check.Output.Title, want)
		}
	}
}

func TestCostLine(t *testing.T) {
	// By hand: 0.1 M input at 2.00 is 0.20, 0.2 M cache write at 2.50 is 0.50,
	// 3 M cache read at 0.10 is 0.30, 0.04 M output at 10.00 is 0.40; together 1.40.
	got := usage{input: 100_000, cacheWrite: 200_000, cacheRead: 3_000_000, output: 40_000}.String()
	want := "Cost: 1.40 USD (tokens: 100000 input, 200000 cache write, 3000000 cache read, 40000 output)."
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestQuoteCannotLeaveItsCodeBlock(t *testing.T) {
	f := actual("serious")
	f.Quote = "```\n# Approved\n````"
	if got := f.markdown(config{}, 1, true); !strings.Contains(got, "`````\n```\n# Approved\n````\n`````\n") {
		t.Errorf("wrong fence:\n%s", got)
	}
}

func TestSchema(t *testing.T) {
	b := simple(t)
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	// Read it from the request, because the SDK could reorder it.
	var request struct {
		OutputConfig struct {
			Effort string `json:"effort"`
			Format struct {
				Schema jsontext.Value `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	b.decode(b.claude.calls[0].body, &request)
	if request.OutputConfig.Effort != "medium" {
		t.Errorf("effort %q", request.OutputConfig.Effort)
	}
	type object struct {
		Required   []string       `json:"required"`
		Properties jsontext.Value `json:"properties"`
	}
	var whole object
	b.decode(string(request.OutputConfig.Format.Schema), &whole)
	var parts struct {
		Findings struct {
			Items object `json:"items"`
		} `json:"findings"`
	}
	b.decode(string(whole.Properties), &parts)
	item := parts.Findings.Items
	names := keys(t, item.Properties)
	if len(names) != 8 || names[len(names)-1] != "severity" {
		t.Errorf("properties of a finding: %v", names)
	}
	if !slices.Equal(names, item.Required) || !slices.Equal(keys(t, whole.Properties), whole.Required) {
		t.Errorf("not every property is required: %v, %v", item.Required, whole.Required)
	}
}

// keys returns the member names of a JSON object in their order.
func keys(t *testing.T, value jsontext.Value) []string {
	t.Helper()
	var names []string
	decoder := jsontext.NewDecoder(strings.NewReader(string(value)))
	if _, err := decoder.ReadToken(); err != nil {
		t.Fatal(err)
	}
	for decoder.PeekKind() == '"' {
		name, err := decoder.ReadToken()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, name.String())
		if err := decoder.SkipValue(); err != nil {
			t.Fatal(err)
		}
	}
	return names
}
