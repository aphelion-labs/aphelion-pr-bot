# aphelion-pr-bot

The reviewer of [aphelion](https://github.com/aphelion-labs/aphelion). It reviews every same-repository, non-draft pull request into main with Claude Sonnet 5.6 and posts one COMMENT review and one check, `aphelion-review`. The check decides whether the pull request may merge.

**Status: first version, not in use yet.** The end-to-end run in the product repository comes next ([issue 1](https://github.com/aphelion-labs/aphelion-pr-bot/issues/1)). The design and its reasons are in [ADR 0016](https://github.com/aphelion-labs/aphelion/blob/main/docs/decisions/0016-reviewer-bot-as-merge-gate.md) of the product repository. All ADR numbers in this repository refer to that folder.

## What it does

1. The product repository's `ci` workflow succeeds on a pull request. A small caller workflow there starts the review job of this repository, [`.github/workflows/review.yml`](.github/workflows/review.yml).
2. The program finds the pull request for the commit. Drafts, forks, other base branches, commits that are no longer the head, and commits that already have a verdict get nothing and cost nothing.
3. It makes the diff itself, looks up the published advisories of every changed action and Go module, and compares each pinned action with the commit its version tag points to.
4. Claude reads the change with four read-only tools and returns findings. It gives no verdict. The rules it applies are CLAUDE.md and the ADRs with `status: accepted`, both from main.
5. The program checks the evidence, computes the verdict, posts the review and then the check.

| Outcome | Review | Check |
|---|---|---|
| No serious finding | posted | `success`; the title counts what could not be checked |
| A serious finding | posted | `failure` |
| No serious finding, but the change touches the merge gate | posted | `action_required`; only the owner merges |
| No verdict: a refusal, a cut-off or invalid answer, an API error, a failed lookup, the spend limit, two open pull requests with the same head | none | `action_required`, with the reason in its title |
| The job failed or never ran | none | none |

Every row except the first blocks the merge. `neutral` and `skipped` are never used, because GitHub counts them as passing.

What counts as serious is in [`prompt.md`](prompt.md). What counts as the merge gate is at the top of [`change.go`](change.go), and for ADRs in [`decisions.go`](decisions.go). The limits and prices are at the top of [`claude.go`](claude.go). A lookup has no fixed size limit: it is sent in full if it fits in what is left of the budget, and the review lists it under "Not checked" if not.

## Setup

The owner's steps, in order, are in [issue 1](https://github.com/aphelion-labs/aphelion-pr-bot/issues/1) under "Owner setup": create the GitHub App, create the environment `review` in the product repository with `main` as its only branch, create the Anthropic key in its own workspace, and store both keys in that environment. This repository stores no secret.

The product repository then needs this caller workflow, `.github/workflows/review.yml`. Merge it only when the environment exists: GitHub creates a missing one without any protection.

```yaml
name: review

on:
  workflow_run:
    workflows: [ci]
    types: [completed]

permissions: {}

concurrency:
  group: review-${{ github.event.workflow_run.head_repository.full_name }}-${{ github.event.workflow_run.head_branch }}
  cancel-in-progress: true

jobs:
  review:
    if: >-
      github.event.workflow_run.event == 'pull_request'
      && github.event.workflow_run.conclusion == 'success'
      && github.event.workflow_run.head_repository.full_name == github.repository
    permissions:
      contents: read
      issues: read
      pull-requests: read
    uses: aphelion-labs/aphelion-pr-bot/.github/workflows/review.yml@<commit> # <version>
    with:
      app-client-id: ${{ vars.REVIEW_APP_CLIENT_ID }}
    secrets:
      APP_PRIVATE_KEY: ${{ secrets.APP_PRIVATE_KEY }}
      ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}
```

- The trigger must be `workflow_run`. The review job reads the commit from `github.event.workflow_run.head_sha`.
- Pass both secrets by name, never with `secrets: inherit`, which would hand over every other secret too.
- Grant the three read permissions. A called workflow cannot raise them.
- Pin to a commit, with the version of this repository that points to it in the comment, such as `v1.0.0`. The bot checks that pin like any other.

## Permissions

| Credential | Used by | Can do |
|---|---|---|
| `APP_PRIVATE_KEY` | Only the step that makes the App token | Make tokens for the App |
| App token, one hour | The program, to find the pull request and to post | Checks write and Pull requests write, on the calling repository |
| `GITHUB_TOKEN` | The program's lookups and the model's tools | Read contents, issues and pull requests |
| `ANTHROPIC_API_KEY` | The program | Spend up to the limit of its workspace |

The tools can only read: files of the two checkouts, and GET requests to `api.github.com` under `/repos/` and `/advisories`. No key and no posting token is given to them. Code of the pull request is never built or run.

## If there is no verdict

The title of the check says why, and the log of the job says more.

- **Try again:** open the `review` workflow run of that commit in the product repository and choose "Re-run all jobs". A commit without `success` or `failure` is reviewed again. A commit with one of them is not, so a review cannot be repeated until it passes. Push a new commit instead.
- **The model refused, or the change is too large for the limit:** trying again seldom helps. The owner reviews and merges.
- **Two open pull requests have the same head commit:** close one, then re-run.

## When the bot is down

Nothing merges by itself, and that is intended. The owner merges in the browser, through the bypass that main's ruleset gives the owner. Do not remove the required check to get around an outage. If a review is wrong, the owner decides in the same way.

## Replacing a key

Paste a key only into GitHub's own form, never into a chat, an issue or a file. Both live in the product repository under Settings, Environments, `review`.

- **`APP_PRIVATE_KEY`:** in the App's settings, create a new private key. Replace the secret with the whole downloaded file, including the BEGIN and END lines, and delete the file. Re-run a review to see that it works, then delete the old key in the App's settings. If the old key leaked, delete it as soon as the new one exists: whoever has it can post a passing check.
- **`ANTHROPIC_API_KEY`:** in the Claude Console, create a new key for the workspace `aphelion-pr-bot` and replace the secret. Then disable the old key. If the old key leaked, disable it first.

## Development

```sh
scripts/setup-hooks.sh   # once per clone
make check               # formatting, vet, lint, tests with the race detector
```

The tests run the whole program against fake GitHub and Anthropic servers and a real git repository in a temporary folder. They need no key and no network. `testdata/` holds real answers of the GitHub API: the diff of aphelion pull request 35 and the upstream advisories for it, fetched on 2026-12-23, and a comparison and a commit of `amannn/action-semantic-pull-request`, fetched on 2026-12-24, with personal e-mail addresses replaced.

A change here takes effect in the product repository only when its pin moves, which always needs the owner.

## License

Apache-2.0, see LICENSE.
