// Command aphelion-pr-bot reviews one commit of a pull request with Claude and
// posts one review and one check, which decides whether the pull request may merge.
//
// Every failure must block the merge (ADR 0016). The program therefore posts
// success from one place only, after a complete review without a serious finding,
// and a run that dies posts nothing, which also blocks.
//
// ADR numbers in this repository refer to docs/decisions in aphelion-labs/aphelion,
// and "issue 1" to this repository's first issue.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
)

type config struct {
	repo         string // owner/name of the reviewed repository
	headSHA      string // the commit to review
	mainDir      string // checkout of main
	prDir        string // checkout of headSHA, sharing its history with mainDir
	appClientID  string // tells this App's checks from others of the same name
	appToken     string // posts; never given to a tool
	jobToken     string // read-only; used by the tools
	anthropicKey string

	githubURL    string
	anthropicURL string
}

func main() {
	log.SetFlags(0)
	err := run(context.Background(), config{
		repo:         os.Getenv("GITHUB_REPOSITORY"),
		headSHA:      os.Getenv("HEAD_SHA"),
		mainDir:      os.Getenv("MAIN_DIR"),
		prDir:        os.Getenv("PR_DIR"),
		appClientID:  os.Getenv("APP_CLIENT_ID"),
		appToken:     os.Getenv("APP_TOKEN"),
		jobToken:     os.Getenv("GITHUB_TOKEN"),
		anthropicKey: os.Getenv("ANTHROPIC_API_KEY"),
		// Fixed, not configurable: the tools may reach no other host (ADR 0016).
		githubURL:    "https://api.github.com",
		anthropicURL: "https://api.anthropic.com",
	})
	if err != nil {
		log.Fatalf("%q", err.Error())
	}
}

// run reviews the commit if it is eligible. An error means that there is no
// verdict; if a check could be posted, it says so too.
func run(ctx context.Context, cfg config) error {
	for _, setting := range []struct{ name, value string }{
		{"GITHUB_REPOSITORY", cfg.repo},
		{"HEAD_SHA", cfg.headSHA},
		{"APP_CLIENT_ID", cfg.appClientID},
		{"APP_TOKEN", cfg.appToken},
	} {
		if setting.value == "" {
			return fmt.Errorf("%s is empty, so nothing can be posted", setting.name)
		}
	}
	gate := newGitHub(cfg.githubURL, cfg.appToken)
	pr, sameHead, err := gate.findPullRequest(ctx, cfg.repo, cfg.headSHA)
	if err != nil {
		return err
	}
	if pr == nil {
		log.Printf("nothing to review: %q is not the head of an open, non-draft, same-repository pull request into main", cfg.headSHA)
		return nil
	}
	decided, err := gate.hasVerdict(ctx, cfg.repo, cfg.headSHA, cfg.appClientID)
	if err != nil {
		return err
	}
	if decided {
		log.Printf("nothing to review: %q already has a verdict", cfg.headSHA)
		return nil
	}

	if sameHead > 1 {
		// A check belongs to the commit, so one verdict would count for all of them.
		err := fmt.Errorf("%d open pull requests of this repository have this commit as their head", sameHead)
		return publish(ctx, gate, cfg, pr.Number, report{}, err)
	}
	log.Printf("reviewing pull request %d at %q", pr.Number, cfg.headSHA)
	result, err := review(ctx, cfg, *pr)
	return publish(ctx, gate, cfg, pr.Number, result, err)
}

// review runs the whole review. Its error is short, because it becomes the title
// of the check.
func review(ctx context.Context, cfg config, pr pullRequest) (report, error) {
	// GitHub passes an empty value without an error when a secret is missing.
	if cfg.anthropicKey == "" {
		return report{}, errors.New("the secret ANTHROPIC_API_KEY is empty or missing")
	}
	if cfg.jobToken == "" {
		return report{}, errors.New("GITHUB_TOKEN is empty or missing")
	}
	hub := newGitHub(cfg.githubURL, cfg.jobToken)
	tree, err := openWorkspace(ctx, cfg, hub)
	if err != nil {
		return report{}, err
	}
	found, err := tree.inspect(ctx, hub, pr)
	if err != nil {
		return report{}, err
	}
	data, err := json.Marshal(found, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return report{}, errors.New("the change could not be encoded")
	}
	box := &toolbox{change: data, tree: tree, hub: hub, seen: map[string]string{}}
	reply, cost, err := converse(ctx, cfg, box, pr.Number)
	log.Print(cost)
	if err != nil {
		return report{}, err
	}
	reply.NotChecked = append(reply.NotChecked, box.notChecked...)
	return judge(cfg, found, reply, cost, box.confirmed), nil
}

// publish posts the review and then the check, so that a pass always has a
// review. Without a complete, posted review the outcome stays noVerdict.
func publish(ctx context.Context, gate *github, cfg config, number int, result report, reviewErr error) error {
	// Another run may have finished meanwhile; its verdict stands.
	decided, err := gate.hasVerdict(ctx, cfg.repo, cfg.headSHA, cfg.appClientID)
	if err != nil {
		return err
	}
	if decided {
		return fmt.Errorf("%s got a verdict from another run; this one is dropped", cfg.headSHA)
	}

	final, title, summary := noVerdict, "", ""
	if reviewErr == nil {
		var address string
		address, reviewErr = gate.postReview(ctx, cfg.repo, number, cfg.headSHA, result.body)
		if reviewErr != nil {
			reviewErr = fmt.Errorf("the review could not be posted: %w", reviewErr)
		} else {
			final, title, summary = result.outcome, result.title, "Review: "+address
		}
	}
	if reviewErr != nil {
		title = "No verdict: " + reviewErr.Error()
		summary = "The pull request waits. Re-run the `review` workflow run to try again, or the owner merges in the browser."
	}
	if err := gate.postCheck(ctx, cfg.repo, cfg.headSHA, final, title, summary); err != nil {
		return errors.Join(reviewErr, fmt.Errorf("the check could not be posted: %w", err))
	}
	log.Printf("posted %s: %q", conclusion(final), title)
	return reviewErr
}
