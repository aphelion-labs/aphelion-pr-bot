package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	// checkName is the one check that main's ruleset requires (ADR 0016).
	checkName = "aphelion-review"
	// pageSize is GitHub's documented maximum for per_page:
	// https://docs.github.com/en/rest/checks/runs
	pageSize = 100

	acceptJSON = "application/vnd.github+json"
	// acceptRaw returns file contents as plain text; endpoints without a raw form
	// still answer with JSON.
	acceptRaw = "application/vnd.github.raw+json"

	// readRetries is the default of the Anthropic SDK, used for GitHub as well:
	// https://platform.claude.com/docs/en/cli-sdks-libraries/sdks/go
	readRetries = 2
	// retryWait is the time before the second try if GitHub names none. It doubles for
	// the next, as in the same SDK:
	// https://github.com/anthropics/anthropic-sdk-go/blob/v2.27.0/internal/requestconfig/requestconfig.go
	retryWait = 500 * time.Millisecond
)

// github is one credential for the GitHub REST API. The posting token and the
// token of the model's tools are two separate values of this type.
type github struct {
	baseURL string
	token   string
	http    *http.Client
}

func newGitHub(baseURL, token string) *github {
	return &github{baseURL: baseURL, token: token, http: &http.Client{CheckRedirect: checkRedirect, Transport: retryingTransport{}}}
}

// retryingTransport repeats a GET that failed for a reason that can pass. A POST is
// never repeated, because it could post twice.
type retryingTransport struct{}

func (retryingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for try := 0; ; try++ {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if req.Method != http.MethodGet || try == readRetries || err == nil && !mayPass(resp) {
			return resp, err
		}
		wait := retryWait << try
		if err == nil {
			_ = resp.Body.Close()
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				wait = time.Duration(seconds) * time.Second
			}
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

// mayPass is true for a server error, and for a rate limit if GitHub says when to come
// back. Without that, GitHub asks not to repeat the request:
// https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
func mayPass(resp *http.Response) bool {
	return resp.StatusCode >= http.StatusInternalServerError || rateLimited(resp) && resp.Header.Get("Retry-After") != ""
}

// rateLimited tells a 403 that means a rate limit from a plain refusal.
func rateLimited(resp *http.Response) bool {
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")
}

// checkRedirect follows one redirect on the same host, which is how GitHub
// answers for a renamed repository. Any other redirect is returned as it is, and
// send reports it as an error.
func checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if len(via) > 1 || req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return http.ErrUseLastResponse
	}
	return nil
}

// statusError is an answer outside 2xx.
type statusError struct {
	code    int
	limited bool // by a rate limit
}

func (e statusError) Error() string {
	if e.limited {
		return fmt.Sprintf("HTTP %d from GitHub, a rate limit", e.code)
	}
	return fmt.Sprintf("HTTP %d from GitHub", e.code)
}

func (g *github) send(ctx context.Context, method, path, accept string, body any) ([]byte, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, statusError{code: resp.StatusCode, limited: rateLimited(resp)}
	}
	return io.ReadAll(resp.Body)
}

func (g *github) get(ctx context.Context, path string, out any) error {
	data, err := g.send(ctx, http.MethodGet, path, acceptJSON, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

type pullRequest struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Head   struct {
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// findPullRequest returns the open pull request that may be reviewed at sha, or nil
// if there is none: drafts, forks, other bases and commits that are no longer the
// head are not reviewed (issue 1, "Flow"). The number counts every open pull request
// from this repository with this head. Forks do not count, or an outsider could block
// a verdict by opening one at the same commit.
func (g *github) findPullRequest(ctx context.Context, repo, sha string) (*pullRequest, int, error) {
	var all []pullRequest
	if err := g.get(ctx, fmt.Sprintf("/repos/%s/commits/%s/pulls?per_page=%d", repo, sha, pageSize), &all); err != nil {
		return nil, 0, fmt.Errorf("find the pull request: %w", err)
	}
	if len(all) >= pageSize {
		return nil, 0, errors.New("find the pull request: more than one page of them")
	}
	var found *pullRequest
	sameHead := 0
	for _, pr := range all {
		if pr.State != "open" || pr.Head.SHA != sha || pr.Head.Repo.FullName != repo {
			continue
		}
		sameHead++
		if !pr.Draft && pr.Base.Ref == "main" {
			found = &pr
		}
	}
	return found, sameHead, nil
}

// hasVerdict reports whether this App already posted success or failure on the
// commit. One verdict per commit: nobody can repeat a review until it passes
// (ADR 0016).
func (g *github) hasVerdict(ctx context.Context, repo, sha, clientID string) (bool, error) {
	var list struct {
		TotalCount int `json:"total_count"`
		CheckRuns  []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			App        struct {
				ClientID string `json:"client_id"`
			} `json:"app"`
		} `json:"check_runs"`
	}
	query := url.Values{"check_name": {checkName}, "filter": {"all"}, "per_page": {fmt.Sprint(pageSize)}}
	if err := g.get(ctx, fmt.Sprintf("/repos/%s/commits/%s/check-runs?%s", repo, sha, query.Encode()), &list); err != nil {
		return false, fmt.Errorf("read the earlier checks: %w", err)
	}
	if list.TotalCount > len(list.CheckRuns) {
		return false, errors.New("read the earlier checks: more than one page of them")
	}
	for _, run := range list.CheckRuns {
		if run.Name == checkName && run.App.ClientID == clientID && (run.Conclusion == conclusionSuccess || run.Conclusion == conclusionFailure) {
			return true, nil
		}
	}
	return false, nil
}

// postReview submits a COMMENT review and returns its address. The bot never
// approves or requests changes (ADR 0011).
func (g *github) postReview(ctx context.Context, repo string, number int, sha, body string) (string, error) {
	data, err := g.send(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number), acceptJSON,
		map[string]string{"commit_id": sha, "event": "COMMENT", "body": inert(body)})
	if err != nil {
		return "", err
	}
	var review struct {
		HTMLURL string `json:"html_url"`
	}
	err = json.Unmarshal(data, &review)
	return review.HTMLURL, err
}

// postCheck posts the completed check. It takes an outcome and not a conclusion,
// so that conclusion stays the only way to one.
func (g *github) postCheck(ctx context.Context, repo, sha string, result outcome, title, summary string) error {
	_, err := g.send(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/check-runs", repo), acceptJSON, map[string]any{
		"name":       checkName,
		"head_sha":   sha,
		"status":     "completed",
		"conclusion": conclusion(result),
		"output":     map[string]string{"title": inert(title), "summary": inert(summary)},
	})
	return err
}
