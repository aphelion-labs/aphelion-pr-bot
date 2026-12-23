package main

import (
	"context"
	_ "embed"
	jsonv1 "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	// maxSpendUSD ends a review before its next request (owner decision of
	// 2026-12-23, ADR 0016).
	maxSpendUSD = 2.00
	// maxOutputTokens is the documented maximum of Sonnet 5.6:
	// https://platform.claude.com/docs/en/models/sonnet-5-6/overview
	maxOutputTokens = 128_000

	// Prices of Claude Sonnet 5.6 in USD per million tokens, with the five-minute
	// cache: https://platform.claude.com/docs/en/about-claude/pricing, read on
	// 2026-12-23.
	priceInput      = 2.00
	priceCacheWrite = 2.50
	priceCacheRead  = 0.10
	priceOutput     = 10.00
	pricedTokens    = 1_000_000
)

//go:embed prompt.md
var systemPrompt string

// ruleFiles are read from main, never from the pull request (ADR 0016). The model
// reads the single ADRs that a change touches with read_file.
var ruleFiles = []string{"CLAUDE.md", "docs/decisions/README.md"}

// usage is the sum of the API's usage fields over all requests of a review.
type usage struct{ input, cacheWrite, cacheRead, output int64 }

func (u *usage) add(turn anthropic.BetaUsage) {
	u.input += turn.InputTokens
	u.cacheWrite += turn.CacheCreationInputTokens
	u.cacheRead += turn.CacheReadInputTokens
	u.output += turn.OutputTokens
}

func (u usage) usd() float64 {
	return (float64(u.input)*priceInput + float64(u.cacheWrite)*priceCacheWrite +
		float64(u.cacheRead)*priceCacheRead + float64(u.output)*priceOutput) / pricedTokens
}

func (u usage) String() string {
	return fmt.Sprintf("Cost: %.2f USD (tokens: %d input, %d cache write, %d cache read, %d output).",
		u.usd(), u.input, u.cacheWrite, u.cacheRead, u.output)
}

// affordableOutput is the maximum output of the next request: what is left of the
// limit at the output price, so that one answer cannot pass it (ADR 0016). Zero or
// less means that the limit is reached.
func (u usage) affordableOutput() int64 {
	return min(maxOutputTokens, int64((maxSpendUSD-u.usd())*pricedTokens/priceOutput))
}

// converse runs the review and returns the model's answer. Every way out other
// than a complete, valid answer is an error.
func converse(ctx context.Context, cfg config, box *toolbox, number int) (answer, usage, error) {
	var spent usage
	ctx, box.stop = context.WithCancelCause(ctx)
	defer box.stop(nil)
	tools, err := box.tools()
	if err != nil {
		return answer{}, spent, err
	}
	// The project rules are ours, so they may stand outside a tool result. Text of
	// the pull request may not.
	request := fmt.Sprintf("Review pull request %d at commit %s.\n\nThe project rules, from main:\n", number, cfg.headSHA)
	for _, name := range ruleFiles {
		data, err := fs.ReadFile(box.tree.roots[refMain].FS(), name)
		if err != nil {
			return answer{}, spent, fmt.Errorf("main has no readable %s", name)
		}
		request += fmt.Sprintf("\n<file path=%q>\n%s\n</file>\n", name, data)
	}

	client := anthropic.NewClient(
		option.WithoutEnvironmentDefaults(), option.WithAPIKey(cfg.anthropicKey), option.WithBaseURL(cfg.anthropicURL))
	runner := client.Beta.Messages.NewToolRunnerStreaming(tools, anthropic.BetaToolRunnerParams{
		// A message thread would send only the new messages and keep the conversation
		// at Anthropic. Sending all of it keeps each request complete and append-only.
		DisableThread: true,
		BetaMessageNewParams: anthropic.BetaMessageNewParams{
			Model:        anthropic.ModelClaudeSonnet5_6,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
			OutputConfig: anthropic.BetaOutputConfigParam{
				Effort: anthropic.BetaOutputConfigEffortMedium,
				Format: anthropic.BetaJSONOutputFormatParam{Schema: jsonv1.RawMessage(answerSchema)},
			},
			System:   []anthropic.BetaTextBlockParam{{Text: systemPrompt}},
			Messages: []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(request))},
		},
	})
	for {
		runner.Params.MaxTokens = spent.affordableOutput()
		if runner.Params.MaxTokens <= 0 {
			return answer{}, spent, fmt.Errorf("the review reached its limit of %.2f USD", maxSpendUSD)
		}
		var failed error
		for _, err := range runner.NextStreaming(ctx) {
			failed = err // an error is always the last item
		}
		if cause := context.Cause(ctx); cause != nil {
			return answer{}, spent, cause
		}
		if failed != nil {
			return answer{}, spent, apiError(failed)
		}
		if runner.IsCompleted() {
			return answer{}, spent, errors.New("the model stopped for a tool but called none")
		}
		message := runner.LastMessage()
		spent.add(message.Usage)
		log.Printf("stop reason %q, %.2f USD so far", message.StopReason, spent.usd())
		switch message.StopReason {
		case anthropic.BetaStopReasonToolUse:
			continue // the runner runs the tools before its next request
		case anthropic.BetaStopReasonEndTurn:
			if !box.changeRead {
				return answer{}, spent, errors.New("the model finished without calling get_change")
			}
			found, err := parseAnswer(lastText(message))
			return found, spent, err
		default:
			return answer{}, spent, fmt.Errorf("the model stopped with %q", message.StopReason)
		}
	}
}

func lastText(message *anthropic.BetaMessage) string {
	text := ""
	for _, block := range message.Content {
		if block, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text = block.Text
		}
	}
	return text
}

// apiError shortens an error of the SDK, which has already retried, for the title
// of the check. The log has all of it.
func apiError(err error) error {
	log.Printf("Anthropic API: %q", err.Error())
	if status, ok := errors.AsType[*anthropic.Error](err); ok {
		return fmt.Errorf("HTTP %d from the Anthropic API", status.StatusCode)
	}
	return errors.New("the request to the Anthropic API failed")
}
