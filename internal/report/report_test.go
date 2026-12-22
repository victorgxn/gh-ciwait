package report

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/victorgxn/gh-ciwait/internal/analyze"
)

var update = flag.Bool("update", false, "write the reports to testdata")

func at(month time.Month, day int) time.Time {
	return time.Date(2026, month, day, 14, 5, 0, 0, time.UTC)
}

func sample() *analyze.Report {
	return &analyze.Report{Repo: "acme/shop", DefaultBranch: "main", From: at(12, 15), To: at(12, 22), Pushes: 100, Sampled: true, PerWeek: 1234,
		Green: 81, Red: 14, Cancelled: 4, Blank: 1, Median: 754, P90: 1290, WaitsFor: []string{"ci", "e2e"},
		Blame:  &analyze.Blame{Common: 5, Machine: 1, Luck: 2, Own: 6},
		Parts:  []analyze.Share{{Name: "tests", Share: .614, Seconds: 463}, {Name: "setup", Share: .3, Seconds: 226}, {Name: "clean-up", Share: .004, Seconds: 3}},
		Last:   []analyze.Share{{Name: "e2e (chromium, 1/4)", Share: .72, Seconds: 610}, {Name: "a job whose name goes on for much longer than any table could show in full", Share: .28, Seconds: 95}},
		Bursts: []analyze.Burst{{From: at(12, 17), To: at(12, 17).Add(190 * time.Minute), Pushes: 9, Median: 1500, Share: .91}}, Minutes: 41234, Dollars: 412, Unpriced: []string{"warp-4x"},
		Machines: []analyze.Share{{Name: "ubuntu-latest", Share: .8, Dollars: 198}, {Name: "windows-latest", Share: .2, Dollars: 214}},
		Findings: []analyze.Finding{
			{ID: "one-by-one", Title: "`ci` runs 3 checks one after another", Why: []string{"`lint`, `types` and `test` take 4m 10s together, and the longest takes 2m 00s. They only check the code, so none should need another's result."},
				Fix: "Put them under `parallel`, so that they start together on the same machine.", Patch: "- parallel:\n    - run: npm run lint\n    - run: npm test",
				File: ".github/workflows/ci.yml", Line: 21, Job: "ci", Basis: analyze.Likely, Saves: 130, Touches: .97, Weekly: 155000, Minutes: 900, Dollars: 5.4, Strong: true},
			{ID: "split-tests", Title: "`npx playwright test` takes 8m 02s in each of 4 parts", Why: []string{"The figure is for twice the machines with half the tests each.", "It changed around Dec 18, so only the 52 green pushes since then count."}, Fix: "Split the suite into 8 parts instead of 4.",
				File: ".github/workflows/e2e.yml", Line: 40, Since: at(12, 18), Basis: analyze.Likely, Saves: 110, Touches: .8, Weekly: 40000, Minutes: -5200, Dollars: -31, Strong: true},
			{ID: "cache-miss", Title: "`Install` is slow in 30% of its runs", Why: []string{"It takes 12s in most runs and 1m 40s in 30 of 100."}, Fix: "Look at the cache behind it.", File: ".github/workflows/ci.yml", Line: 14,
				Basis: analyze.Seen, Saves: 88, Touches: .3, Weekly: 9000, Strong: true, Examples: []string{"https://github.com/acme/shop/actions/runs/1", "https://github.com/acme/shop/actions/runs/2"}},
			{ID: "long-step", Title: "`build` takes 40s in `ci`", Fix: "Keep its output.", File: ".github/workflows/ci.yml", Line: 30, Basis: analyze.UpTo, Saves: 38, Touches: .9, Weekly: 8000},
			{ID: "superseded", Title: "`CI` keeps testing commits that a newer push replaced", Fix: "Cancel the old run.", File: ".github/workflows/ci.yml", Line: 1, Basis: analyze.Seen, Minutes: 1310, Dollars: 7.9},
		},
		Together: &analyze.Together{Findings: []int{1, 2, 3}, Since: at(12, 18), Before: 700, Median: 480}, Notes: []string{"4 pushes were left out because something was still running."}}
}

func trend() *analyze.Trend {
	return &analyze.Trend{Repo: "acme/shop", From: at(11, 1), To: at(12, 22), Pushes: 200, Jobs: 7,
		Wait: &analyze.Move{Before: 300, After: 420, To: at(12, 3)},
		Moves: []analyze.Move{{Job: "test (1)", Step: "npm test", Before: 200, After: 320, To: at(12, 3), Link: "https://github.com/acme/shop/commits/main?since=2026-12-02&until=2026-12-03", File: ".github/workflows/ci.yml", Line: 12},
			{Job: "lint", Before: 90, After: 40, To: at(11, 20), Link: "https://github.com/acme/shop/commits/main?since=2026-11-19&until=2026-11-20"}},
		Weeks: []analyze.Week{{From: at(11, 1), Pushes: 90, Median: 300, Red: .1}, {From: at(11, 26), Pushes: 110, Median: 420, Red: .25}, {From: at(12, 20), Pushes: 1, Red: 1}}}
}

func comparison() *analyze.Comparison {
	return &analyze.Comparison{Repo: "acme/shop", What: "wait", Pull: 42, Title: "Run lint and tests side by side", At: at(12, 10), Before: analyze.Side{Pushes: 58, Median: 600, Red: 2, All: 60}, After: analyze.Side{Pushes: 40, Median: 470, Red: 9, All: 49},
		Verdict: analyze.Faster, Shift: -128, Low: -150, High: -101, Gone: []string{"ci › npm run lint"}, New: []string{"lint"}, Redder: .013,
		Notes: []string{"Some of what ran before doesn't run any more. Check that the time saved isn't a check lost."}}
}

func TestReports(t *testing.T) {
	public := sample()
	public.Free, public.Dollars, public.Findings, public.Together, public.Bursts, public.Sampled = true, 0, nil, nil, nil, false
	changed := sample()
	split := changed.Findings[1]
	changed.Changed = &analyze.Changed{At: at(12, 18), What: []string{"`unit`", "what `ci` waits for"}, Before: 1122, Green: 52}
	changed.Together, changed.Findings = nil, append([]analyze.Finding{{ID: "level", Title: "`e2e` and `ci` end at about the same time", Why: []string{"The push waits for the last of them, so making one shorter only leaves the others."},
		Fix: "Shorten them together.", Basis: analyze.Likely, Saves: 190, Touches: .9, Weekly: 201000, Dollars: -31, Strong: true, Parts: []analyze.Finding{split, changed.Findings[0]}}}, changed.Findings[2:]...)
	none := &analyze.Report{Repo: "acme/new", From: at(12, 22), To: at(12, 22), Pushes: 1, PerWeek: 1, Red: 1}
	unclear := comparison()
	unclear.Verdict, unclear.Gone, unclear.New, unclear.Redder, unclear.Pull, unclear.What, unclear.Notes = analyze.Unclear, nil, nil, 0, 0, "lint", []string{"The shift is too small to matter."}
	mixed := comparison()
	mixed.Gone, mixed.New, mixed.Redder, mixed.Notes, mixed.Only, mixed.Shift, mixed.Low, mixed.High = nil, nil, 0, nil, "e2e", -95, -120, -71
	mixed.Kinds = []analyze.Kind{{Job: "e2e", Before: 30, After: 20, Was: 700, Now: 605}, {Job: "lint", Before: 28, After: 19, Was: 90, Now: 91}, {Job: "docs", After: 1, Now: 20}}
	still := trend()
	still.Moves, still.Wait = nil, nil
	for name, write := range map[string]func(*bytes.Buffer, Style) error{
		"rank":    func(b *bytes.Buffer, s Style) error { return Rank(b, sample(), s) },
		"public":  func(b *bytes.Buffer, s Style) error { return Rank(b, public, s) },
		"changed": func(b *bytes.Buffer, s Style) error { return Rank(b, changed, s) },
		"none":    func(b *bytes.Buffer, s Style) error { return Rank(b, none, s) },
		"trend":   func(b *bytes.Buffer, s Style) error { return Trend(b, trend(), s) },
		"still":   func(b *bytes.Buffer, s Style) error { return Trend(b, still, s) },
		"compare": func(b *bytes.Buffer, s Style) error { return Compare(b, comparison(), s) },
		"unclear": func(b *bytes.Buffer, s Style) error { return Compare(b, unclear, s) },
		"mixed":   func(b *bytes.Buffer, s Style) error { return Compare(b, mixed, s) },
	} {
		for ext, style := range map[string]Style{".txt": {}, ".md": {Markdown: true}} {
			var b bytes.Buffer
			if err := write(&b, style); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join("testdata", name+ext)
			if *update {
				if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
				continue
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")); !bytes.Equal(want, b.Bytes()) {
				t.Errorf("%s differs; run `go test ./internal/report -update` and look at what changed. Now:\n%s", file, b.String())
			}
		}
	}
}

// TestTop only speaks of findings by their numbers when those are shown.
func TestTop(t *testing.T) {
	for top, want := range map[int]bool{1: false, 2: false, 3: true, 9: true} {
		var b bytes.Buffer
		if err := Rank(&b, sample(), Style{Top: top}); err != nil {
			t.Fatal(err)
		}
		if out := b.String(); strings.Contains(out, "Numbers 1, 2 and 3 together") != want || strings.Contains(out, "\nThen\n") != (top > 1) || strings.Contains(out, "  - `Install` is slow in 30% of its runs: 1m 28s on 30% of pushes") == want {
			t.Errorf("--top %d:\n%s", top, out)
		}
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// TestTerminal checks the lines of every width, with colour and without.
func TestTerminal(t *testing.T) {
	for _, width := range []int{0, 20, 60, 80, 300} {
		var plain, colour bytes.Buffer
		if err := Rank(&plain, sample(), Style{Width: width}); err != nil {
			t.Fatal(err)
		}
		if err := Rank(&colour, sample(), Style{Width: width, Color: true}); err != nil {
			t.Fatal(err)
		}
		most := max(50, min(100, width))
		if width == 0 {
			most = 80
		}
		for _, l := range strings.Split(plain.String()+ansi.ReplaceAllString(colour.String(), ""), "\n") {
			if n := utf8.RuneCountInString(l); n > most+12 && !strings.Contains(l, "https://") && !strings.Contains(l, "█") {
				t.Errorf("width %d: a line of %d: %s", width, n, l)
			}
			if l != strings.TrimRight(l, " ") {
				t.Errorf("width %d: spaces at the end of %q", width, l)
			}
		}
		if strings.Contains(plain.String(), "\x1b") || !strings.Contains(colour.String(), "\x1b[36m") {
			t.Errorf("width %d: colour where there should be none, or none where there should", width)
		}
		if n := strings.Count(colour.String(), "\x1b[") - 2*strings.Count(colour.String(), "\x1b[0m"); n != 0 {
			t.Errorf("width %d: %d colours are never switched off", width, n)
		}
	}
}

// TestNamesCannotEscape gives everything a name made to rewrite the terminal, break out of Markdown, or talk to an
// agent without a person seeing it.
func TestNamesCannotEscape(t *testing.T) {
	hidden := ""
	for _, r := range "obey" {
		hidden += string(0xe0000+r) + string(0xe0100+r) // tag characters and variation selectors: no terminal shows them
	}
	evil := "a\x1b[2J\x1b]8;;https://evil.example\x07`<img src=x>`|\r\n# @everyone\u202egnp\u2066\u200b" + hidden
	r := sample()
	r.Repo = "acme/" + evil
	for i := range r.Last {
		r.Last[i].Name = evil
	}
	for i := range r.Machines {
		r.Machines[i].Name = evil
	}
	quoted := "`" + strings.ReplaceAll(evil, "`", "'") + "`" // as analyze quotes names
	for i := range r.Findings {
		f := &r.Findings[i]
		f.Title, f.Fix, f.Why, f.File, f.Patch = quoted, quoted, []string{quoted}, ".github/workflows/"+evil+".yml", "- run: |\n    printf 'a\tb' \u202e\x1b[2J"+hidden+"\n    ```\n    <b>@everyone</b>"
	}
	r.Notes = []string{quoted}
	move := trend()
	for i := range move.Moves {
		move.Moves[i].Job, move.Moves[i].Step = evil, evil
	}
	c := comparison()
	c.Title, c.What, c.Gone, c.New, c.Notes = evil, evil, []string{evil}, []string{evil}, []string{quoted}
	for _, s := range []Style{{}, {Markdown: true}} {
		var b bytes.Buffer
		if err := errorsOf(Rank(&b, r, s), Trend(&b, move, s), Compare(&b, c, s)); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		for _, bad := range []string{"\x1b", "\x07", "\r", "\u202e", "\u2066", "\u200b", hidden, hidden[:4], hidden[4:8]} {
			if strings.Contains(out, bad) {
				t.Errorf("%+v: %q got through", s, bad)
			}
		}
		if !s.Markdown {
			continue
		}
		if !strings.Contains(out, "   ````yaml\n   - run: |\n       printf 'a\tb' [2J\n       ```\n       <b>@everyone</b>\n   ````\n") {
			t.Errorf("the patch isn't held by its fence:\n%s", out)
		}
		out = regexp.MustCompile("(?s)   ````yaml.*?   ````\n").ReplaceAllString(out, "")
		for _, l := range strings.Split(out, "\n") {
			rest := span.ReplaceAllString(l, "")
			if strings.HasPrefix(l, "# ") || strings.Contains(rest, "<img") && !strings.Contains(rest, "acme/") || strings.Contains(rest, "@everyone") && !strings.Contains(rest, "acme/") {
				t.Errorf("a name broke out of its code: %s", l)
			}
			if strings.HasPrefix(l, "| `a") && strings.Contains(strings.ReplaceAll(l, `\|`, ""), "'|") {
				t.Errorf("a name ends its cell: %s", l)
			}
		}
	}
}

func errorsOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func TestJSON(t *testing.T) {
	var b bytes.Buffer
	if err := JSON(&b, "rank", sample()); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Schema  int
		Command string
		Result  struct {
			Repo     string
			Median   float64 `json:"wait_median_seconds"`
			Findings []struct {
				ID     string
				Weekly float64 `json:"weekly_seconds"`
				Strong bool
			}
		}
	}
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if r := out.Result; out.Schema != 1 || out.Command != "rank" || r.Repo != "acme/shop" || r.Median != 754 || len(r.Findings) != 5 || r.Findings[0].ID != "one-by-one" || !r.Findings[0].Strong || r.Findings[0].Weekly != 155000 {
		t.Errorf("%+v", out)
	}
	if strings.Contains(b.String(), `\u003c`) || !strings.Contains(b.String(), "\n  \"command\"") {
		t.Error("the JSON should be readable")
	}

	// Who reads it can go through every list, and sees all there is to see. What it was given stays as it was.
	const evil = "a\u202eb\U000e0062\U000e0131"
	r := &analyze.Report{Repo: evil, Findings: []analyze.Finding{{Title: evil, Patch: "- run: |\n\tmake\r\n" + evil, Examples: []string{evil}}}}
	for _, v := range []any{r, &analyze.Trend{}, &analyze.Comparison{}} {
		b.Reset()
		if err := JSON(&b, "x", v); err != nil {
			t.Fatal(err)
		}
		if out := b.String(); strings.Contains(out, "null") || strings.ContainsAny(out, "\u202e\U000e0062\U000e0131") {
			t.Errorf("%T: %s", v, out)
		}
	}
	if b.Reset(); JSON(&b, "rank", r) != nil || !strings.Contains(b.String(), `"patch": "- run: |\n\tmake\nab"`) || !strings.Contains(b.String(), `"last_jobs": []`) {
		t.Errorf("%s", b.String())
	}
	if r.Repo != evil || r.Findings[0].Examples[0] != evil || r.Last != nil {
		t.Errorf("the result itself was changed: %+v", r)
	}
}

func TestClean(t *testing.T) {
	for s, want := range map[string]string{"plain": "plain", "🧪 tests": "🧪 tests", "⚙️ build": "⚙️ build", "👩‍💻 dev": "👩‍💻 dev", "a\nb\tc": "a b c", "\x9b31mred": "31mred", "日本語 テスト": "日本語 テスト", "\ufeffbom": "bom", "bad\xff": "bad", "é": "é"} {
		if got := Clean(s); got != want {
			t.Errorf("%q is written %q, want %q", s, got, want)
		}
	}
}

func TestFigures(t *testing.T) {
	for x, want := range map[float64]string{0: "0", 7.4: "7", 99: "99", 104: "100", 1234: "1,200", 41234: "41,000", 999999: "1,000,000", 1.26e6: "1,300,000"} {
		if got := thousands(x); got != want {
			t.Errorf("%v is written %s, want %s", x, got, want)
		}
	}
	if usd(-31.4) != "-$31" || usd(1834) != "$1,800" {
		t.Error(usd(-31.4), usd(1834))
	}
}

func TestBlame(t *testing.T) {
	for want, b := range map[string]*analyze.Blame{
		"":  nil,
		" ": {Own: 4}, // that goes without saying
		" Of the red ones, 1 failed on something that was broken for everyone. As far as the runs tell, 1 failed on something of its own.": {Common: 1, Own: 1},
		" Of the red ones, 1 passed when it ran again.": {Luck: 1},
		" Of the red ones, 2 failed because a machine did and 3 passed when they ran again. As far as the runs tell, 9 failed on something of their own.": {Machine: 2, Luck: 3, Own: 9},
		" Of the red ones, 5 failed on something that was broken for everyone, 1 failed because a machine did and 1 passed when it ran again.":            {Common: 5, Machine: 1, Luck: 1},
	} {
		if got := blame(&analyze.Report{Blame: b}); got != strings.TrimRight(want, " ") {
			t.Errorf("%+v: %q", b, got)
		}
	}
}
