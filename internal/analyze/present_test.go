package analyze

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const wholeSuite = "name: CI\non: pull_request\njobs:\n  e2e:\n    runs-on: ubuntu-latest\n    steps: [{uses: actions/checkout@v7}, {name: E2E, run: npx playwright test}]\n  lint: {runs-on: ubuntu-latest, steps: [{run: npm run lint}]}\n"

const splitSuite = "name: CI\non: pull_request\njobs:\n  e2e:\n    strategy:\n      matrix:\n        shard: [1, 2, 3]\n    runs-on: ubuntu-latest\n    steps: [{uses: actions/checkout@v7}, {name: E2E, run: 'npx playwright test --shard=${{ matrix.shard }}/3'}]\n  lint: {runs-on: ubuntu-latest, steps: [{run: npm run lint}]}\n"

// since is the moment from which a finding's figures count.
func since(rep *Report, f *Finding) time.Time {
	if c := rep.Changed; c != nil && c.At.After(f.Since) {
		return c.At
	}
	return f.Since
}

// TestSuiteSplitMeanwhile has a suite that was split into three parts at some point of the window. The part of the
// saving that this has brought isn't promised again, however few pushes came since.
func TestSuiteSplitMeanwhile(t *testing.T) {
	for seed := range uint64(5) {
		whole := world{yaml: wholeSuite, seed: seed, pushes: 100, step: usual(map[string]float64{"E2E": 360})}
		split := world{yaml: splitSuite, seed: seed, pushes: 100, step: usual(map[string]float64{"E2E": 120}), legs: map[string][]string{"e2e": {"e2e (1)", "e2e (2)", "e2e (3)"}}}
		for _, at := range []int{0, 40, 85, 95, 98, 100} {
			h := whole.until(t, at, split)
			rep := Rank(h, prices())
			f, notes := find(rep, "split-tests"), strings.Join(rep.Notes, "\n")
			if said := strings.Contains(notes, "changed around the day given: `e2e` (Nov 8)."); said != (at > 95) {
				t.Errorf("seed %d, split at %d: %s", seed, at, notes)
			}
			if c := rep.Changed; (c != nil) != (at == 40 || at == 85) || c != nil && (len(c.What) != 1 || c.What[0] != "`e2e`" || c.Green != 100-at || c.Before < 360 || rep.Median > 150) {
				t.Errorf("seed %d, split at %d: %+v, and then %.0f", seed, at, c, rep.Median)
			}
			if at > 95 { // no more than two pushes say how it is now
				if f != nil {
					t.Errorf("seed %d, split at %d: %+v", seed, at, f)
				}
				continue
			}
			if f == nil || f.Saves < 50 || f.Saves > 70 || f.Touches != 1 || f.Title != fmt.Sprintf("`E2E` takes %s in each of 3 parts", strings.TrimPrefix(strings.Split(f.Title, " in ")[0], "`E2E` takes ")) || f.Fix != "Split the suite into 6 parts instead of 3." || f.Line != 6 {
				t.Errorf("seed %d, split at %d: %+v, %s", seed, at, f, titles(rep))
				continue
			}
			if at == 0 != since(rep, f).IsZero() || at > 0 && !since(rep, f).Equal(h.Runs[at].Created) || (at == 95) != strings.Contains(strings.Join(f.Why, " "), "so only the 5 green pushes since then count") {
				t.Errorf("seed %d, split at %d: since %v, %v", seed, at, since(rep, f), f.Why)
			}
			if want := 60 * h.PerWeek; f.Weekly < .8*want || f.Weekly > 1.2*want {
				t.Errorf("seed %d, split at %d: %.0f seconds a week, want about %.0f", seed, at, f.Weekly, want)
			}
		}

		// The pull request that splits it ran like that before it was merged. So did one that never will be.
		h := whole.until(t, 80, split)
		for _, i := range []int{60, 61, 62, 70} {
			h.Runs[i] = split.history(t).Runs[i]
		}
		rep := Rank(h, prices())
		if f := find(rep, "split-tests"); f == nil || !since(rep, f).Equal(h.Runs[80].Created) {
			t.Errorf("seed %d, tried out in a pull request: %+v", seed, f)
		}
	}
}

// TestJobGoneMeanwhile has a slow job that was taken out of the workflow, and one that only pull requests about the
// docs skip.
func TestJobGoneMeanwhile(t *testing.T) {
	const both = "name: CI\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: npm test}]}\n  e2e: {runs-on: x, steps: [{name: E2E, run: npx playwright test}]}\n"
	took := usual(map[string]float64{"Run npm test": 60, "E2E": 600})
	for seed := range uint64(5) {
		is := world{yaml: both, seed: seed, pushes: 100, step: took}
		without := world{yaml: strings.Split(both, "  e2e:")[0], seed: seed, pushes: 100, step: took}
		for _, at := range []int{98, 60} {
			rep := Rank(is.until(t, at, without), prices())
			for _, f := range rep.Findings {
				if strings.Contains(f.Title, "e2e") {
					t.Errorf("seed %d, gone since %d: %s", seed, at, f.Title)
				}
			}
		}
		is.skips = func(push int, job string) bool { return job == "e2e" && (push >= 96 || is.chance("docs", push) < .3) }
		if f := find(Rank(is.history(t), prices()), "split-tests"); f == nil || f.Job != "e2e" || !f.Since.IsZero() {
			t.Errorf("seed %d: the last four pushes were about the docs: %+v", seed, f)
		}
	}
}

// TestNeedRemovedMeanwhile has tests that waited for the build, until its `needs` was taken out. In another repository
// they still wait, though the file doesn't say what for.
func TestNeedRemovedMeanwhile(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  build: {runs-on: x, steps: [{name: Compile, run: make}]}\n  test: {needs: build, runs-on: x, steps: [{run: npm test}]}\n"
	after := strings.Replace(file, "needs: build, ", "", 1)
	for seed := range uint64(5) {
		is := world{yaml: file, seed: seed, pushes: 100, step: usual(map[string]float64{"Compile": 150, "Run npm test": 200})}
		fixed := is
		fixed.yaml = after
		h := is.until(t, 70, fixed)
		if c := Rank(h, prices()).Changed; c == nil || c.At.Sub(h.Runs[70].Created).Abs() > 3*time.Hour || len(c.What) != 1 || c.What[0] != "what `test` waits for" {
			t.Errorf("seed %d: %+v", seed, c)
		}
		h = is.until(t, 100, fixed)
		if rep := Rank(h, prices()); rep.Changed != nil || strings.Contains(strings.Join(rep.Notes, " "), "changed around the day given") {
			t.Errorf("seed %d: %+v, %q", seed, rep.Changed, rep.Notes)
		}
	}
}

// TestNothingChangedMeanwhile counts how often a finding is held for changed when it isn't.
func TestNothingChangedMeanwhile(t *testing.T) {
	all, wrong := 0, 0
	for seed := range uint64(100) {
		w := world{yaml: plain, seed: seed, pushes: 100, step: usual(with(quick, "Run npm test", 300., "Install dependencies", 60.))}
		w.branch = func(push int) string { return fmt.Sprint("feat/", push/3) }
		w.skips = func(push int, job string) bool { return job == "test" && w.chance("docs", push/3) < .3 }
		rep := Rank(w.history(t), prices())
		if rep.Changed != nil {
			wrong++
			t.Logf("seed %d: %+v", seed, rep.Changed)
		}
		for _, f := range rep.Findings {
			all++
			if !f.Since.IsZero() {
				wrong++
				t.Logf("seed %d: %s, since %v", seed, f.Title, f.Since)
			}
		}
		for _, n := range rep.Notes {
			if strings.Contains(n, "changed around the day given") {
				wrong++
				t.Logf("seed %d: %s", seed, n)
			}
		}
	}
	if all < 200 || wrong*50 > all {
		t.Errorf("%d of %d findings were counted from a change that never was", wrong, all)
	}
}

// TestOnePullRequestIsNoTrend has a pull request at the end whose tests take twice as long, or half.
func TestOnePullRequestIsNoTrend(t *testing.T) {
	for seed := range uint64(5) {
		for _, by := range []float64{.4, 2} {
			for _, branches := range []int{1, 6} {
				w := world{yaml: plain, seed: seed, pushes: 100, step: func(push int, job, step string, luck float64) float64 {
					if push >= 70 && step == "Run npm test" {
						luck *= by
					}
					return usual(with(quick, "Run npm test", 300.))(push, job, step, luck)
				}, branch: func(push int) string {
					if push >= 70 {
						push = 70 + push%branches
					}
					return fmt.Sprint("feat/", push)
				}}
				h := w.history(t)
				slower, moves := find(Rank(h, prices()), "slower") != nil, len(Trends(h).Moves)
				if want := branches > 1; slower != (want && by > 1) || (moves > 0) != want {
					t.Errorf("seed %d, %v times in %d branches: slower %v, %d moves", seed, by, branches, slower, moves)
				}
				rep := Rank(h, prices())
				if f := find(rep, "split-tests"); branches == 1 && (f == nil || !since(rep, f).IsZero()) || branches > 1 && by < 1 && (f == nil || since(rep, f).IsZero() || f.Saves > 90) {
					t.Errorf("seed %d, %v times in %d branches: %+v", seed, by, branches, f)
				}
			}
		}
	}
}

// TestBackToNormal has tests that were slow for a while, long enough to be seen, and aren't any more.
func TestBackToNormal(t *testing.T) {
	for seed := range uint64(5) {
		w := world{yaml: plain, seed: seed, pushes: 120, step: func(push int, job, step string, luck float64) float64 {
			if push >= 40 && push < 95 && step == "Run npm test" {
				luck *= 4
			}
			return usual(quick)(push, job, step, luck)
		}}
		h := w.history(t)
		if f := find(Rank(h, prices()), "slower"); f != nil {
			t.Errorf("seed %d: %s", seed, f.Title)
		}
	}
}

// TestFailuresThatStopped has tests that failed at random, and pushes that failed only on lint, until halfway.
func TestFailuresThatStopped(t *testing.T) {
	for _, until := range []int{50, 100} {
		w := world{yaml: plain, pushes: 100, step: usual(quick), fail: func(push int, job string, attempt int) string {
			switch {
			case push >= until:
			case push%8 == 1 && job == "test" && attempt == 1:
				return "Run npm test"
			case push%8 == 5 && job == "lint":
				return "Run npm run lint"
			case push%8 == 5 && attempt > 1:
				return "stop"
			}
			return ""
		}}
		rep := Rank(w.history(t), prices())
		for _, id := range []string{"flaky", "red-on-lint"} {
			if f := find(rep, id); (f != nil) != (until == 100) {
				t.Errorf("failures until push %d: %s %+v", until, id, f)
			}
		}
	}
}

// TestTogetherSinceTheChange replays the first findings together over the pushes that count for all of them.
func TestTogetherSinceTheChange(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  lint: {runs-on: x, steps: [{run: npm run lint}]}\n  test: {needs: lint, runs-on: x, steps: [{run: npm test}]}\n"
	h := world{yaml: file, pushes: 100, step: func(push int, _, step string, luck float64) float64 {
		switch {
		case step == "Run npm run lint":
			return 60 * luck
		case push < 92: // too few pushes since then for the whole report to rest on them
			return 600 * luck
		}
		return 240 * luck
	}}.history(t)
	rep := Rank(h, prices())
	x := rep.Together
	if x == nil || rep.Changed != nil || x.Since.Sub(h.Runs[92].Created).Abs() > 5*time.Hour || x.Before < 300 || x.Before > 325 || x.Median < 120 || x.Median > 140 || rep.Median < 400 {
		t.Errorf("%+v, %s", x, titles(rep))
	}
}
