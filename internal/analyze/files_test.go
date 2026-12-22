package analyze

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/victorgxn/gh-ciwait/internal/github"
)

const split = `
name: CI
on: pull_request
concurrency: {group: "${{ github.ref }}", cancel-in-progress: true}
jobs:
  api:
    runs-on: ubuntu-latest
    timeout-minutes: 20
    defaults: {run: {working-directory: api}}
    steps:
      - uses: actions/checkout@v7
      - run: go test ./...
  web:
    runs-on: ubuntu-latest
    timeout-minutes: 20
    steps:
      - uses: actions/checkout@v7
      - run: cd web && npm test
  lint:
    runs-on: ubuntu-latest
    timeout-minutes: 20
    steps:
      - uses: actions/checkout@v7
      - run: npx eslint .
`

var parts = map[string]float64{"Run go test ./...": 400, "Run cd web && npm test": 150, "Run npx eslint .": 40}

// changing gives each push's pull request these files.
func changing(h *github.History, files func(push int) []string) {
	h.Changes = map[string][]string{}
	for i, r := range h.Runs {
		if f := files(i); f != nil {
			h.Changes[r.SHA] = f
		}
	}
}

func TestOtherFolder(t *testing.T) {
	files := func(push int) []string {
		switch push % 10 {
		case 0, 1, 2, 3:
			return []string{"web/src/app.tsx", "web/README.md"}
		case 4, 5:
			return []string{"api/main.go"}
		case 6:
			return []string{"api/main.go", "web/src/app.tsx"}
		case 7:
			return []string{"package.json", "web/src/app.tsx"} // the top belongs to everybody
		case 8:
			return []string{"tools/gen.go", "web/src/app.tsx"} // nobody knows who uses this
		}
		return nil
	}
	is := world{yaml: split, pushes: 100, step: usual(parts)}
	h := is.history(t)
	changing(h, files)
	h.Required = []string{"api", "web", "lint"}
	rep := Rank(h, prices())
	f := find(rep, "other-folder")
	if f == nil || !f.Strong || f.Title != "2 jobs run for pushes that change nothing in their folders" || f.Touches != .4 || f.File != ".github/workflows/ci.yml" {
		t.Fatalf("%+v\n%s", f, titles(rep))
	}
	if why := strings.Join(f.Why, " "); !strings.Contains(why, "`api` and `web` only build and check `api/` and `web/`. The pull requests of 60 pushes change nothing there.") {
		t.Error(why)
	}
	if !strings.Contains(f.Fix, "Let a first job find out which files changed, and put an `if` on each of these: GitHub counts a skipped job as passed.") {
		t.Error(f.Fix)
	}

	fixed := is // the same luck, with those jobs skipped and a job that looks
	fixed.skips = func(push int, job string) bool {
		return push%10 < 4 && job == "api" || (push%10 == 4 || push%10 == 5) && job == "web"
	}
	was, n := waited(h, start)
	now, m := waited(fixed.history(t), start)
	real := was/float64(n) - now/float64(m) - lookup
	if promised := f.Weekly / h.PerWeek; math.Abs(promised-real) > .05*real {
		t.Errorf("promised %.0f s a push, really %.0f", promised, real)
	}

	// Once it is done, there is nothing to say; nor when the tests do find something, or are for the whole product.
	h = is.until(t, 50, fixed)
	changing(h, files)
	if f := find(Rank(h, prices()), "other-folder"); f != nil {
		t.Errorf("after the fix: %+v", f)
	}
	picky := is
	picky.fail = func(push int, job string, attempt int) string {
		switch {
		case attempt > 1:
			return "stop"
		case push%10 == 1 && job == "api":
			return "Run go test ./..."
		}
		return ""
	}
	h = picky.history(t)
	changing(h, files)
	if f := find(Rank(h, prices()), "other-folder"); f != nil && strings.Contains(strings.Join(f.Why, " "), "`api`") {
		t.Errorf("the api's tests fail when the web app changes: %+v", f)
	}
	e2e := is
	e2e.yaml = strings.Replace(strings.Replace(split, "  api:\n", "  api-e2e:\n", 1), "  web:\n", "  web-e2e:\n", 1)
	h = e2e.history(t)
	changing(h, files)
	if f := find(Rank(h, prices()), "other-folder"); f != nil {
		t.Errorf("end-to-end tests: %+v", f)
	}
	h = is.history(t) // GraphQL didn't answer
	if f := find(Rank(h, prices()), "other-folder"); f != nil {
		t.Errorf("without the files: %+v", f)
	}
}

func TestOneOtherFolder(t *testing.T) {
	is := world{yaml: strings.Replace(split, "  lint:\n", "  changes:\n    runs-on: ubuntu-latest\n    steps: [{uses: dorny/paths-filter@v4}]\n  lint:\n    needs: changes\n", 1), pushes: 100, step: usual(parts)}
	h := is.history(t)
	changing(h, func(push int) []string {
		if push%2 == 0 {
			return []string{"web/src/app.tsx"}
		}
		return []string{"web/src/app.tsx", "api/main.go"}
	})
	f := find(Rank(h, prices()), "other-folder")
	if f == nil || f.Title != "`api` runs for pushes that change nothing in `api/`" || !strings.HasPrefix(f.Fix, "`changes` already finds out what changed") || f.Job != "api" || math.Abs(f.Weekly-f.Saves*f.Touches*h.PerWeek) > 1 {
		t.Errorf("%+v", f)
	}
}

func TestDocsOnly(t *testing.T) {
	is := world{yaml: split, pushes: 100, step: usual(parts)}
	h := is.history(t)
	files := func(push int) []string {
		switch push % 5 {
		case 0:
			return []string{"README.md", "docs/setup.png", "docs/setup.md"}
		case 1:
			return []string{"README.md", "api/testdata/page.md"} // a test reads this
		}
		return []string{"api/main.go", "README.md"}
	}
	changing(h, files)
	rep := Rank(h, prices())
	f := find(rep, "docs-only")
	if f == nil || !f.Strong || f.Title != "Pushes that only change documentation wait for the tests" || f.Why[0] != "The pull requests of 20 of 100 pushes change nothing but files like `README.md`. `api` and `web` ran for them all the same." ||
		f.Patch != "" || !strings.Contains(f.Fix, "put an `if` on the tests") || !strings.Contains(f.Fix, "would skip its other jobs too") {
		t.Fatalf("%+v\n%s", f, titles(rep))
	}
	if f.Saves < 325 || f.Saves > 365 { // the linter still runs
		t.Errorf("%.0f s: %+v", f.Saves, f)
	}
	h.Required = []string{"api", "web", "lint"}
	if f := find(Rank(h, prices()), "docs-only"); f == nil || f.Patch != "" || !strings.Contains(f.Fix, "pending for ever") {
		t.Errorf("with required checks: %+v", f)
	}
	alone := is
	alone.yaml, _, _ = strings.Cut(split, "  lint:\n")
	h = alone.history(t)
	changing(h, files)
	if f := find(Rank(h, prices()), "docs-only"); f == nil || !strings.Contains(f.Patch, "paths-ignore: ['**.md', 'docs/**']") || math.Abs(f.Weekly-f.Saves*f.Touches*h.PerWeek) > 1 {
		t.Errorf("with nothing but tests: %+v", f)
	}
	linked := is // these tests look at the documentation
	linked.yaml = strings.NewReplacer("      - run: go test ./...\n", "      - run: go test ./...\n      - run: ./check-links\n", "npm test\n", "npm test\n      - name: Test docs\n        run: npm run docs\n").Replace(split)
	h = linked.history(t)
	changing(h, files)
	if f := find(Rank(h, prices()), "docs-only"); f != nil {
		t.Errorf("with tests that read the documentation: %+v", f)
	}
	fixed := is
	fixed.skips = func(push int, job string) bool { return push%5 == 0 && job != "lint" }
	h = is.until(t, 50, fixed)
	changing(h, files)
	if f := find(Rank(h, prices()), "docs-only"); f != nil {
		t.Errorf("after the fix: %+v", f)
	}
	quicker := is // tests that got shorter leave less to skip
	quicker.step = usual(with(parts, "Run go test ./...", 200., "Run cd web && npm test", 110.))
	h = is.until(t, 50, quicker)
	changing(h, files)
	rep = Rank(h, prices())
	if f := find(rep, "docs-only"); f == nil || f.Saves < 125 || f.Saves > 165 || rep.Changed == nil || len(rep.Changed.What) != 1 || rep.Changed.What[0] != "`Run go test ./...` in `api`" {
		t.Errorf("after the tests got shorter: %+v, %+v", f, rep.Changed)
	}
}

// TestLookupCosts has fewer and fewer pushes that only change documentation, among many that fail. Finding out what
// changed costs every push a moment, and there comes a point where that is more than it saves.
func TestLookupCosts(t *testing.T) {
	is := world{yaml: split, pushes: 100, step: usual(with(parts, "Run go test ./...", 150., "Run cd web && npm test", 140.)), fail: func(push int, job string, _ int) string {
		if job == "lint" && push%2 == 1 {
			return "Run npx eslint ."
		}
		return ""
	}}
	h := is.history(t)
	shown := 0
	for _, docs := range []int{50, 40, 30, 20, 15, 12, 10, 8, 6, 5, 4, 3, 2} {
		changing(h, func(push int) []string {
			if push < 2*docs {
				return []string{"README.md"}
			}
			return []string{"api/main.go"}
		})
		rep := Rank(h, prices())
		f := find(rep, "docs-only")
		if rep.Changed != nil {
			t.Errorf("%d pushes: nothing about the jobs changed: %+v", docs, rep.Changed)
		}
		if f == nil {
			continue
		}
		shown++
		net := (f.Saves+lookup)*f.Touches - lookup // seconds off the average green push
		if want := net * h.PerWeek / 2; net <= 0 || math.Abs(f.Weekly-want) > .02*want {
			t.Errorf("%d pushes: saves %.0f s on %.0f%%, and %.0f s a week, not %.0f", docs, f.Saves, 100*f.Touches, f.Weekly, want)
		}
	}
	if shown < 5 || shown > 11 {
		t.Errorf("shown %d times", shown)
	}
}

func TestProse(t *testing.T) {
	for name, want := range map[string]bool{"README.md": true, "docs/a/b.png": true, "LICENSE": true, "LICENSE.txt": true, ".github/ISSUE_TEMPLATE/bug.yml": true, "CODEOWNERS": true, "guide/start.rst": true,
		"requirements.txt": false, "CMakeLists.txt": false, "src/docs.go": false, "content/post.mdx": false, "docs/post.mdx": true, "tests/fixtures/a.md": false, "docs/__snapshots__/a.md": false, ".github/workflows/ci.yml": false, "licenses.go": false, "mydocs/x.ts": false} {
		if got := isProse(name); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestOnlyMain(t *testing.T) {
	yes, no := true, false
	w := world{yaml: plain, pushes: 100, step: usual(with(quick, "Run npm test", 300.)), branch: func(push int) string { return fmt.Sprint("feat/", push/4) }}
	h := w.history(t)
	h.Updates = map[string]bool{}
	for i, r := range h.Runs {
		if i%4 == 2 {
			h.Updates[r.SHA] = true
		}
	}
	for name, c := range map[string]struct {
		strict *bool
		queue  bool
		want   []string
	}{
		"not asked for": {&no, false, []string{"The branch rules don't ask for it.", "Bring it in only to resolve a conflict"}},
		"asked for":     {&yes, false, []string{"The branch rules ask for it", "A merge queue does it once", "Enterprise Cloud", "you can drop the rule"}},
		"unknown":       {nil, false, []string{"If a branch rule asks for it"}},
		"with a queue":  {nil, true, []string{"The merge queue tests every pull request with the latest `main` anyway."}},
	} {
		h.Strict, h.Workflows[".github/workflows/ci.yml"].Events["merge_group"] = c.strict, c.queue
		f := find(Rank(h, prices()), "only-main")
		if f == nil || f.Title != "25% of pushes only bring `main` into their pull request" || f.Why[0][:52] != "25 of 100 pushes merge it and change nothing else. E" || len(f.Examples) != 3 || !f.Strong {
			t.Fatalf("%s: %+v", name, f)
		}
		for _, want := range c.want {
			if !strings.Contains(strings.Join(f.Why, " ")+" "+f.Fix, want) {
				t.Errorf("%s: no %q in %q %q", name, want, f.Why, f.Fix)
			}
		}
	}
	for _, r := range h.Runs[50:] { // they stopped doing it
		delete(h.Updates, r.SHA)
	}
	if f := find(Rank(h, prices()), "only-main"); f != nil {
		t.Errorf("long after the last one: %+v", f)
	}
}

// TestMergeQueue reads the builds of a merge queue, some of which fail and take the ones behind them along.
func TestMergeQueue(t *testing.T) {
	w := world{yaml: strings.Replace(plain, "  pull_request:\n", "  pull_request:\n  merge_group:\n", 1), pushes: 90, step: usual(with(quick, "Run npm test", 200.)), branch: func(push int) string {
		return fmt.Sprintf("gh-readonly-queue/main/pr-%d-%040d", push/2, push)
	}, fail: func(push int, job string, attempt int) string {
		switch {
		case attempt > 1:
			return "stop"
		case push%6 == 1 && job == "test":
			return "Run npm test"
		}
		return ""
	}}
	h := w.history(t)
	for i, r := range h.Runs {
		if r.Event = "merge_group"; i%3 == 2 {
			r.Conclusion = "cancelled"
			for k := range r.Jobs {
				r.Jobs[k].Conclusion = "cancelled"
			}
		}
	}
	rep := Rank(h, prices())
	f := find(rep, "queue-rebuilds")
	if f == nil || f.Title != "The merge queue throws 33% of its builds away" || !strings.HasPrefix(f.Why[0], "30 of 90 builds were cancelled and 15 failed.") || f.Why[1] != "They were for 45 pull requests." || f.Minutes < .3*rep.Minutes {
		t.Fatalf("%+v\n%s", f, titles(rep))
	}
	if notes := strings.Join(rep.Notes, " "); !strings.Contains(notes, "Each push here is a build of the merge queue") {
		t.Error(notes)
	}
	w.branch = nil
	rep = Rank(w.history(t), prices())
	if notes := strings.Join(rep.Notes, " "); find(rep, "queue-rebuilds") != nil || !strings.Contains(notes, "`--event merge_group` measures the wait there") {
		t.Error(notes)
	}
}

// alongside adds what another workflow did for the same pushes.
func alongside(h, o *github.History, file string) {
	for path, w := range o.Workflows {
		w.Path = file
		for i := range w.Jobs {
			w.Jobs[i].File = file
		}
		delete(o.Workflows, path)
		h.Workflows[file] = w
	}
	for _, r := range o.Runs {
		r.ID, r.Path = r.ID+1e6, file
		h.Runs = append(h.Runs, r)
	}
}

// TestFolderOfItsOwn has a workflow for each folder. A filter can stop them from starting, and that costs nothing.
func TestFolderOfItsOwn(t *testing.T) {
	const only = "name: %s\non: pull_request\njobs:\n  %s:\n    runs-on: ubuntu-latest\n    steps: [{run: %s, working-directory: %s}]\n"
	made := func(change func(push int) []string) *github.History {
		h := world{yaml: fmt.Sprintf(only, "API", "api", "go test ./...", "api"), pushes: 100, step: usual(map[string]float64{"Run go test ./...": 400})}.history(t)
		alongside(h, world{yaml: fmt.Sprintf(only, "Web", "web", "npm test", "web"), pushes: 100, step: usual(map[string]float64{"Run npm test": 150})}.history(t), ".github/workflows/web.yml")
		changing(h, change)
		return h
	}
	h := made(func(push int) []string {
		if push%2 == 0 {
			return []string{"web/src/app.tsx", "README.md"}
		}
		return []string{"web/src/app.tsx", "api/main.go"}
	})
	f := find(Rank(h, prices()), "other-folder")
	if f == nil || f.Title != "`api` runs for pushes that change nothing in `api/`" || f.Patch != "on:\n  pull_request:\n    paths-ignore: ['web/**', '**.md']" ||
		!strings.HasPrefix(f.Fix, "Leave the other folders out of what starts the workflow.") || math.Abs(f.Weekly-f.Saves*f.Touches*h.PerWeek) > 1 {
		t.Errorf("%+v", f)
	}
	h.Required = []string{"web"} // a rule waits for a check: the filter would leave it pending
	if f := find(Rank(h, prices()), "other-folder"); f != nil && f.Patch != "" {
		t.Errorf("with a required check: %+v", f)
	}
	h = made(func(push int) []string { return [][]string{{"web/src/app.tsx"}, {"api/main.go"}}[push%2] })
	f = find(Rank(h, prices()), "other-folder")
	if f == nil || f.Title != "2 jobs run for pushes that change nothing in their folders" || f.Patch != "" || !strings.HasPrefix(f.Fix, "Leave the folders of the others out of what starts each workflow") {
		t.Errorf("%+v", f)
	}
}
