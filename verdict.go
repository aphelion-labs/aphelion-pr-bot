package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// outcome is how a run ended. The zero value blocks, so a forgotten assignment
// cannot become a pass.
type outcome int

const (
	noVerdict  outcome = iota // the review did not finish or was not posted
	needsOwner                // no serious finding, but the change touches the gate
	serious                   // at least one serious finding
	clean                     // complete review, no serious finding
)

const (
	conclusionSuccess = "success"
	conclusionFailure = "failure"
	conclusionAction  = "action_required"
)

// conclusion is the only place that turns an outcome into a check conclusion.
// GitHub counts neutral and skipped as passing, so neither exists here (ADR 0016).
func conclusion(result outcome) string {
	switch result {
	case clean:
		return conclusionSuccess
	case serious:
		return conclusionFailure
	default:
		return conclusionAction
	}
}

const (
	severitySerious = "serious"
	severityMinor   = "minor"
)

// answerSchema is the structured output. It is raw JSON because the order of the
// properties matters and a Go map would sort them. Severity is last in a finding:
// a list can stop after its first item when each item ends in long free text
// (https://platform.claude.com/docs/en/build-with-claude/structured-outputs/troubleshooting).
const answerSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["findings", "not_checked", "summary"],
  "properties": {
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["kind", "title", "file", "line", "quote", "source", "why", "severity"],
        "properties": {
          "kind": {"type": "string", "enum": ["vulnerable_dependency", "security_hole", "breakage", "broken_requirement", "other"]},
          "title": {"type": "string", "description": "One short sentence that names the problem"},
          "file": {"type": ["string", "null"], "description": "Path in the pull request, or null if no file applies"},
          "line": {"type": ["integer", "null"], "description": "Line number in that file, or null"},
          "quote": {"type": "string", "description": "The evidence, copied exactly from the source, at best one line"},
          "source": {"type": "string", "description": "Where the quote is: main:<path> or pr:<path> for a file, otherwise the source value of the tool result"},
          "why": {"type": "string", "description": "Why it matters, in a few sentences"},
          "severity": {"type": "string", "enum": ["serious", "minor"]}
        }
      }
    },
    "not_checked": {"type": "array", "items": {"type": "string"}, "description": "What could not be checked, and why"},
    "summary": {"type": "string", "description": "What the change does, in one to three sentences"}
  }
}`

type finding struct {
	Kind     string  `json:"kind"`
	Title    string  `json:"title"`
	File     *string `json:"file"`
	Line     *int    `json:"line"`
	Quote    string  `json:"quote"`
	Source   string  `json:"source"`
	Why      string  `json:"why"`
	Severity string  `json:"severity"`
}

type answer struct {
	Findings   []finding `json:"findings"`
	NotChecked []string  `json:"not_checked"`
	Summary    string    `json:"summary"`
}

// parseAnswer is strict: an answer that misses a part must not count as one
// without findings.
func parseAnswer(text string) (answer, error) {
	var a answer
	if err := json.Unmarshal([]byte(text), &a, json.RejectUnknownMembers(true)); err != nil {
		return answer{}, errors.New("the answer is not valid JSON for the schema")
	}
	if a.Findings == nil || a.NotChecked == nil || a.Summary == "" {
		return answer{}, errors.New("the answer is incomplete")
	}
	for _, f := range a.Findings {
		if f.Severity != severitySerious && f.Severity != severityMinor {
			return answer{}, errors.New("a finding has no valid severity")
		}
	}
	return a, nil
}

// report is a complete review, ready to post.
type report struct {
	outcome outcome
	title   string
	body    string
}

// judge computes the verdict from the program's own findings and the model's; the
// model gives none. A finding whose quote is not in its source is dropped if it is
// minor. A serious one stays and still blocks, because dropping it would turn a
// doubt into a pass (ADR 0016).
func judge(cfg config, c *change, a answer, cost usage, confirmed func(finding) bool) report {
	var blocking, minor []string
	dropped := 0
	for _, f := range slices.Concat(c.Findings, a.Findings) {
		ok := confirmed(f)
		switch {
		case f.Severity == severitySerious:
			blocking = append(blocking, f.markdown(cfg, len(blocking)+1, ok))
		case ok:
			minor = append(minor, f.markdown(cfg, len(minor)+1, ok))
		default:
			dropped++
		}
	}

	result := report{outcome: clean, title: "No serious finding"}
	switch {
	case len(blocking) > 0:
		result.outcome, result.title = serious, fmt.Sprintf("Serious findings: %d", len(blocking))
	case len(c.owner) > 0:
		result.outcome, result.title = needsOwner, "No serious finding, but only the owner may merge this change"
	case len(a.NotChecked) > 0:
		result.title += fmt.Sprintf(", not checked: %d", len(a.NotChecked))
	}

	var body strings.Builder
	fmt.Fprintf(&body, "**%s.** Reviewed at %s.\n\n%s\n", result.title, cfg.headSHA, a.Summary)
	section := func(heading string, parts []string) {
		if len(parts) > 0 {
			fmt.Fprintf(&body, "\n### %s\n\n%s\n", heading, strings.Join(parts, "\n"))
		}
	}
	section("Needs the owner", bullets(c.owner))
	section("Serious", blocking)
	section("Minor", minor)
	section("Not checked", bullets(a.NotChecked))
	if dropped > 0 {
		fmt.Fprintf(&body, "\nMinor findings dropped because their quote is not in the source they name: %d.\n", dropped)
	}
	fmt.Fprintf(&body, "\n%s\n", cost)
	result.body = body.String()
	return result
}

func bullets(items []string) []string {
	list := make([]string, len(items))
	for i, item := range items {
		list[i] = "- " + item
	}
	return list
}

func (f finding) markdown(cfg config, number int, confirmed bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "**%d. %s** (%s)", number, f.Title, strings.ReplaceAll(f.Kind, "_", " "))
	if f.File != nil {
		place, address := *f.File, (&url.URL{Path: *f.File}).EscapedPath()
		if f.Line != nil {
			place, address = fmt.Sprintf("%s:%d", place, *f.Line), fmt.Sprintf("%s#L%d", address, *f.Line)
		}
		fmt.Fprintf(&out, " [%s](https://github.com/%s/blob/%s/%s)", place, cfg.repo, cfg.headSHA, address)
	}
	fmt.Fprintf(&out, "\n\n%s\n\n", f.Why)
	if !confirmed {
		out.WriteString("Evidence not confirmed: this quote is not in the source it names.\n\n")
	}
	fence := "```"
	for strings.Contains(f.Quote, fence) {
		fence += "`"
	}
	fmt.Fprintf(&out, "From `%s`:\n\n%s\n%s\n%s\n", f.Source, fence, f.Quote, fence)
	return out.String()
}

// inert keeps text from doing anything on GitHub: notify a person, command another
// bot, or hide what follows it. A zero-width space after the character breaks every
// mention, HTML entity (&#64; is an @) and HTML tag or comment.
func inert(text string) string {
	return strings.NewReplacer("@", "@\u200b", "&", "&\u200b", "<", "<\u200b").Replace(text)
}
