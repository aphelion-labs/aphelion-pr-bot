package main

import (
	"fmt"
	"strings"
	"testing"
)

// record is a decision record with that status line.
func record(statusLine string) string {
	return "---\ntitle: \"A decision\"\n" + statusLine + "\ndate: 2026-12-24\n---\n\n# A decision\n\nstatus: accepted\n"
}

func TestFrontMatter(t *testing.T) {
	for text, want := range map[string]string{
		"---\nstatus: proposed\n---\n":                     "proposed",
		"---\nstatus:   proposed  \n---\nstatus: other\n":  "proposed",
		"---\nstatus:proposed\n---\n":                      "proposed",
		"---\nstatus: superseded by 0012\n---\n":           "superseded by 0012",
		"---\nstatus: accepted # note\n---\n":              "accepted # note",
		"---\nstatus: \"accepted\"\n---\n":                 `"accepted"`,
		"---\nstatus: accepted\nstatus: accepted\n---\n":   "",
		"---\ntitle: x\n---\nstatus: accepted\n":           "",
		"\n---\nstatus: accepted\n---\n":                   "",
		"--- \nstatus: accepted\n---\n":                    "",
		"---\r\nstatus: accepted\r\n---\r\n":               "",
		"---\nstatus: accepted\n":                          "",
		"---\nstatus: accepted\n----\n":                    "",
		"---\n status: accepted\n---\n":                    "",
		"---\nstatus : accepted\n---\n":                    "",
		"status: accepted\n":                               "",
		"":                                                 "",
		"---":                                              "",
		"120000 blob 0123\tdocs/decisions/0001-x.md\n":     "",
		"---\nSTATUS: accepted\nstatus:\n---\n":            "",
		"---\nstatus: proposed\nstatuses: accepted\n---\n": "proposed",
	} {
		if got := frontMatter(text, "status"); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

func TestChangesToDecisions(t *testing.T) {
	const (
		one, two = "docs/decisions/0001-one.md", "docs/decisions/0002-two.md"
		readme   = "docs/decisions/README.md"
		table    = "# Decisions\n\n| No. | Title | Status |\n|---|---|---|\n| [0001](0001-one.md) | One | accepted |\n"
		row      = "| [0002](0002-two.md) | Two | proposed |\n"
	)
	proposed, accepted := record("status: proposed"), record("status: accepted")
	edited := func(text string) string { return text + "\nOne more sentence.\n" }

	for name, test := range map[string]struct {
		base, head, later files // later is committed to main after the change left it
		owner             bool
	}{
		"new, proposed":                    {head: files{two: proposed}},
		"new, proposed, with its row":      {base: files{readme: table}, head: files{two: proposed, readme: table + row}},
		"edit of a proposed one":           {base: files{two: proposed}, head: files{two: edited(proposed)}},
		"edit of a proposed one and row":   {base: files{two: proposed, readme: table + row}, head: files{two: edited(proposed), readme: table + strings.Replace(row, "Two", "Second", 1)}},
		"two proposed ones":                {head: files{one: proposed, two: proposed}},
		"proposed one added to main since": {head: files{two: proposed}, later: files{two: edited(proposed)}},

		"new, accepted":                 {head: files{two: accepted}, owner: true},
		"proposed to accepted":          {base: files{two: proposed}, head: files{two: accepted}, owner: true},
		"accepted to proposed":          {base: files{two: accepted}, head: files{two: proposed}, owner: true},
		"edit of an accepted one":       {base: files{two: accepted}, head: files{two: edited(accepted)}, owner: true},
		"accepted on main since":        {base: files{two: proposed}, head: files{two: edited(proposed)}, later: files{two: accepted}, owner: true},
		"unreadable on main since":      {base: files{two: proposed}, head: files{two: edited(proposed)}, later: files{two: "x\n"}, owner: true},
		"empty on main since":           {base: files{two: proposed}, head: files{two: edited(proposed)}, later: files{two: emptyFile}, owner: true},
		"deleted":                       {base: files{two: proposed}, head: files{two: ""}, owner: true},
		"renamed":                       {base: files{two: proposed}, head: files{two: "", "docs/decisions/0002-second.md": proposed}, owner: true},
		"one passes, another does not":  {base: files{one: accepted}, head: files{one: edited(accepted), two: proposed}, owner: true},
		"status missing":                {head: files{two: record("state: proposed")}, owner: true},
		"status repeated":               {head: files{two: record("status: proposed\nstatus: proposed")}, owner: true},
		"status quoted":                 {head: files{two: record(`status: "proposed"`)}, owner: true},
		"status with a comment":         {head: files{two: record("status: proposed # until May")}, owner: true},
		"status in upper case":          {head: files{two: record("status: Proposed")}, owner: true},
		"another status":                {head: files{two: record("status: rejected")}, owner: true},
		"no front matter":               {head: files{two: "# Two\n\nstatus: proposed\n"}, owner: true},
		"another name":                  {head: files{"docs/decisions/two.md": proposed}, owner: true},
		"a subfolder":                   {head: files{"docs/decisions/old/0002-two.md": proposed}, owner: true},
		"another kind of file":          {head: files{"docs/decisions/0002-two.yml": proposed}, owner: true},
		"row, accepted, added":          {base: files{readme: table}, head: files{readme: table + strings.Replace(row, "proposed", "accepted", 1)}, owner: true},
		"row, accepted, removed":        {base: files{readme: table + row}, head: files{readme: strings.Replace(table, "| [0001](0001-one.md) | One | accepted |\n", "", 1) + row}, owner: true},
		"row, accepted, to proposed":    {base: files{readme: table}, head: files{readme: strings.Replace(table, "accepted", "proposed", 1)}, owner: true},
		"row, approved":                 {base: files{readme: table}, head: files{readme: table + strings.Replace(row, "proposed", "approved", 1)}, owner: true},
		"row, accepted as an entity":    {base: files{readme: table}, head: files{readme: table + strings.Replace(row, "proposed", "acc&#101;pted", 1)}, owner: true},
		"row with a fourth cell":        {base: files{readme: table}, head: files{readme: table + "| [0002](0002-two.md) | Two | accepted | proposed |\n"}, owner: true},
		"row with two cells":            {base: files{readme: table}, head: files{readme: table + "| [0002](0002-two.md) | proposed |\n"}, owner: true},
		"row without a link":            {base: files{readme: table}, head: files{readme: table + "| 0002 | Two | proposed |\n"}, owner: true},
		"text after a row":              {base: files{readme: table}, head: files{readme: table + strings.TrimSuffix(row, "\n") + " and more\n"}, owner: true},
		"line outside the table":        {base: files{readme: table}, head: files{readme: table + "\nAll of them are accepted.\n"}, owner: true},
		"line hidden inside a row":      {base: files{readme: table}, head: files{readme: table + strings.Replace(row, "Two", "Two\r\rAll of them are accepted.\r\r", 1)}, owner: true},
		"status hidden inside a line":   {head: files{two: record("status: proposed\ntitle: x\rstatus: accepted")}, owner: true},
		"accepted one added to main":    {head: files{two: proposed}, later: files{two: accepted}, owner: true},
		"README removed":                {base: files{readme: table}, head: files{readme: ""}, owner: true},
		"proposed, and a row that lies": {base: files{readme: table}, head: files{two: proposed, readme: table + strings.Replace(row, "proposed", "accepted", 1)}, owner: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, test.base, test.head)
			if test.later != nil {
				b.moveMain(test.later)
			}
			if err := b.run(readChange(), finish()); err != nil {
				t.Fatalf("%v\n%s", err, b.log)
			}
			b.wantVerdict(map[bool]string{true: "action_required", false: "success"}[test.owner])
		})
	}
	t.Run("a link", func(t *testing.T) {
		b := newBench(t, files{two: proposed}, files{"docs/other.md": proposed})
		b.link(two, proposed) // the target of a link can be any text, also a valid record
		if err := b.run(readChange(), finish()); err != nil {
			t.Fatal(err)
		}
		b.wantVerdict("action_required")
	})
}

func TestOnlyAcceptedDecisionsAreRules(t *testing.T) {
	name := func(number int) string { return fmt.Sprintf("docs/decisions/%04d-x.md", number) }
	b := newBench(t, files{
		name(1):                    record("status: accepted"),
		name(2):                    record("status: proposed"),
		name(3):                    record("status: rejected"),
		name(4):                    record("status: deprecated"),
		name(5):                    record("status: superseded by 0001"),
		name(6):                    record("status: Accepted"),
		name(7):                    record("status: accepted # 2026-12-24"),
		name(8):                    "# No front matter\n",
		name(9):                    record("status: proposed"),
		"docs/decisions/README.md": "| No. | Title | Status |\n|---|---|---|\n| [0002](0002-x.md) | X | accepted |\n",
		"docs/decisions/notes.md":  record("status: accepted"),
	}, files{name(2): record("status: accepted"), name(10): record("status: accepted")})
	b.moveMain(files{name(9): record("status: accepted")})
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	var message struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	b.decode(string(b.sent()[0].Messages[0]), &message)
	_, list, _ := strings.Cut(message.Content[0].Text, "No other record is a rule.\n\n")
	if want := "- " + name(1) + ": A decision\n- " + name(9) + ": A decision\n"; list != want {
		t.Errorf("got\n%s\nwant\n%s", list, want)
	}
	review, _ := b.wantVerdict("action_required")
	_, notChecked, _ := strings.Cut(review.Body, "### Not checked")
	for number := 1; number <= 10; number++ {
		unread := number >= 6 && number <= 8
		if strings.Contains(notChecked, name(number)) != unread {
			t.Errorf("%s under \"Not checked\": %t, want %t", name(number), !unread, unread)
		}
	}
}

func TestNoAcceptedDecision(t *testing.T) {
	b := simple(t)
	if err := b.run(readChange(), finish()); err != nil {
		t.Fatal(err)
	}
	if first := string(b.sent()[0].Messages[0]); !strings.Contains(first, "None is accepted.") {
		t.Errorf("the message does not say so: %s", first)
	}
}
