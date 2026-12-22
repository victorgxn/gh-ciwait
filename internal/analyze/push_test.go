package analyze

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

const gated = `
name: CI
on: pull_request
jobs:
  test: {runs-on: x, steps: [{run: npm test}]}
  lint: {runs-on: x, steps: [{run: npm run lint}]}
  build: {needs: test, runs-on: x, steps: [{run: npm run build}]}
  gate: {needs: [test], runs-on: x, steps: [{run: ./gate}]}
  far: {needs: [build], runs-on: x, steps: [{run: ./gate}]}
  always: {needs: [test], if: always(), runs-on: x, steps: [{run: ./gate}]}
`

// TestRequiredCheckThatWaits has a required check that needs other jobs. When one of them fails, GitHub lists the check
// as skipped or not at all, and the merge stays blocked: the push is red. A push cancelled half-way isn't.
func TestRequiredCheckThatWaits(t *testing.T) {
	test := func(result string) ci.Job { return did("test", result, 0, 5, 100) }
	last := func(name, result string) ci.Job {
		if result == "skipped" {
			return did(name, result, 101, 101, 101)
		}
		return did(name, result, 101, 105, 110)
	}
	for _, c := range []struct {
		what, required, run string
		jobs                []ci.Job
		want                State
		wait                float64
	}{
		{"all went well", "gate", "success", []ci.Job{test("success"), last("gate", "success")}, Green, 110},
		{"tests failed, check skipped", "gate", "failure", []ci.Job{test("failure"), last("gate", "skipped")}, Red, 0},
		{"tests timed out, check skipped", "gate", "failure", []ci.Job{test("timed_out"), last("gate", "skipped")}, Red, 0},
		{"tests failed, check not listed", "gate", "failure", []ci.Job{test("failure")}, Red, 0},
		{"tests cancelled, check skipped", "gate", "cancelled", []ci.Job{test("cancelled"), last("gate", "skipped")}, Cancelled, 0},
		{"two jobs before it", "far", "failure", []ci.Job{test("failure"), last("build", "skipped"), last("far", "skipped")}, Red, 0},
		{"something else failed", "gate", "failure", []ci.Job{test("success"), did("lint", "failure", 0, 5, 50), last("gate", "success")}, Green, 110},
		{"nothing for it to do", "gate", "success", []ci.Job{test("success"), last("gate", "skipped")}, Green, 0},
		{"tests failed, check says so", "always", "failure", []ci.Job{test("failure"), last("always", "failure")}, Red, 110},
		{"tests cancelled, check fails for it", "always", "cancelled", []ci.Job{test("cancelled"), last("always", "failure")}, Cancelled, 110},
		{"tests may fail", "gate", "success", []ci.Job{test("failure"), last("gate", "success")}, Green, 110},
		{"the check itself failed in a run that may", "test", "success", []ci.Job{test("failure")}, Red, 100},
	} {
		h := byHand(t, map[string]string{"ci.yml": gated}, 1, func(int) []*ci.Run { return one(c.run, c.jobs...) })
		ps, _ := pushes(h, map[string]bool{c.required: true})
		if ps[0].State != c.want || ps[0].Wait != c.wait {
			t.Errorf("%s: state %d and wait %v, want %d and %v", c.what, ps[0].State, ps[0].Wait, c.want, c.wait)
		}
	}
}

// TestStoppedByANewerPush has jobs that sum up others, and one that sums those up. All of them say "failed" when a newer
// push stops the tests, and so does the run. Nobody's change was at fault.
func TestStoppedByANewerPush(t *testing.T) {
	const file = `
name: CI
on: pull_request
jobs:
  tests: {strategy: {matrix: {part: [1, 2]}}, name: "tests (${{ matrix.part }})", timeout-minutes: 10, runs-on: x, steps: [{run: npm test}]}
  build: {runs-on: x, steps: [{run: npm run build}]}
  tested: {needs: [tests], if: always(), runs-on: x, steps: [{run: ./gate}]}
  passed: {needs: [tested, build], if: always(), runs-on: x, steps: [{run: ./gate}]}
`
	part := func(n int, result string, end int) ci.Job {
		return did(fmt.Sprintf("tests (%d)", n), result, 0, 5, end, "Run npm test", end-5)
	}
	unstarted := func(name string) ci.Job {
		j := did(name, "cancelled", 0, 100, 100)
		j.Runner = ""
		return j
	}
	for _, c := range []struct {
		what string
		jobs []ci.Job
		want State
		bad  string // the jobs to blame
	}{
		{"while they ran", []ci.Job{part(1, "cancelled", 100), part(2, "cancelled", 100), unstarted("build")}, Cancelled, ""},
		{"before they started", []ci.Job{unstarted("tests (1)"), unstarted("tests (2)"), did("build", "success", 0, 5, 50)}, Cancelled, ""},
		{"after one had failed", []ci.Job{part(1, "failure", 60), part(2, "cancelled", 100), unstarted("build")}, Red, "tests (1)"},
		{"after another job had failed", []ci.Job{part(1, "cancelled", 100), part(2, "cancelled", 100), did("build", "failure", 0, 5, 50, "Run npm run build", 45)}, Red, "build"},
		{"no: one ran out of time", []ci.Job{part(1, "success", 60), part(2, "cancelled", 607), did("build", "success", 0, 5, 50)}, Red, "tests (2)"},
	} {
		end := 0
		for _, j := range c.jobs {
			end = max(end, int(j.End.Sub(start).Seconds()))
		}
		sums := []ci.Job{did("tested", "failure", end+1, end+5, end+10, "Run ./gate", 5), did("passed", "failure", end+11, end+15, end+20, "Run ./gate", 5)}
		h := byHand(t, map[string]string{"ci.yml": file}, 1, func(int) []*ci.Run { return one("failure", append(c.jobs, sums...)...) })
		for _, waited := range []map[string]bool{nil, {"passed": true}} {
			ps, _ := pushes(h, waited)
			var bad []string
			for _, n := range ps[0].broken() {
				step, _ := n.failed()
				bad = append(bad, n.Name())
				if step == "" {
					t.Errorf("%s: no step for %s", c.what, n.Name())
				}
			}
			if ps[0].State != c.want || strings.Join(bad, ", ") != c.bad {
				t.Errorf("%s, waiting for %v: state %d with %q to blame, want %d with %q", c.what, waited, ps[0].State, bad, c.want, c.bad)
			}
		}
	}
}

// TestLintBehindAGate checks that a required job that sums up the others hides nothing: the pushes that fail on lint
// alone are the same ones as without it.
func TestLintBehindAGate(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  lint: {runs-on: x, steps: [{run: npm run lint}]}\n  test: {runs-on: x, steps: [{run: npm test}]}\n" +
		"  ok:\n    needs: [lint, test]\n    if: always()\n    runs-on: x\n    steps: [{uses: re-actors/alls-green@v1, with: {jobs: '${{ toJSON(needs) }}'}}]\n"
	for _, required := range [][]string{nil, {"ok"}} {
		h := byHand(t, map[string]string{"ci.yml": file}, 60, func(push int) []*ci.Run {
			end := "success"
			if push%3 == 0 {
				end = "failure"
			}
			return one(end, did("lint", end, 0, 5, 60, "Run npm run lint", 55), did("test", "success", 0, 5, 200, "Run npm test", 195), did("ok", end, 201, 203, 206, "Run re-actors/alls-green@v1", 3))
		})
		h.Required = required
		rep := Rank(h, prices())
		if f := find(rep, "red-on-lint"); f == nil || !strings.HasPrefix(f.Title, "33% of pushes") || !strings.HasPrefix(f.Why[0], "20 of the 20 red pushes") || rep.Red != 20 {
			t.Errorf("required %v: %d red, %+v", required, rep.Red, f)
		}
	}
}

// TestOlderFile reads today's file over runs from before a `needs` was taken out, and jobs of a workflow that nobody
// here can read. In both the times tell what waited for what.
func TestOlderFile(t *testing.T) {
	for name, file := range map[string]string{
		"needs taken out": "name: CI\non: pull_request\njobs:\n  build: {runs-on: x, steps: [{run: npm run build}]}\n  test: {runs-on: x, steps: [{run: npm test}]}\n",
		"unread workflow": "name: CI\non: pull_request\njobs:\n  ci: {uses: acme/shared/.github/workflows/ci.yml@v1}\n",
	} {
		pre := map[bool]string{true: "ci / "}[name == "unread workflow"]
		h := byHand(t, map[string]string{"ci.yml": file}, 40, func(push int) []*ci.Run {
			b := 720 + push%30
			return one("success", did(pre+"build", "success", 0, 5, b, "Run npm run build", b-5), did(pre+"test", "success", b+1, b+5, b+300, "Run npm test", 295))
		})
		rep := Rank(h, prices())
		if rep.Held != 0 || rep.Green != 40 || len(rep.Last) != 1 || rep.Last[0].Name != pre+"test" {
			t.Errorf("%s: %d held, %d green, last %v", name, rep.Held, rep.Green, rep.Last)
		}
		if ps, _ := pushes(h, nil); ps[0].Wait != 1020 || ps[0].Saved(Change{Cut: func(n *Node) float64 { return map[bool]float64{true: 700}[n.Name() == pre+"build"] }}) != 700 {
			t.Errorf("%s: a quicker build saves nothing: %+v", name, ps[0].Nodes)
		}
		if f := find(rep, "long-step"); f == nil || !strings.Contains(f.Title, "in `"+pre+"build`") {
			t.Errorf("%s: %+v", name, f)
		}
	}
	// Late for no reason, and nothing ended just before: something held it.
	h := byHand(t, map[string]string{"ci.yml": gated}, 1, func(int) []*ci.Run {
		return one("success", did("test", "success", 0, 5, 100), did("lint", "success", 900, 905, 1000))
	})
	if ps, _ := pushes(h, nil); ps[0].State != Held {
		t.Errorf("state %d", ps[0].State)
	}
}

// TestRunsThatDontCount has a run that waited for an approval, one that gave way to a second in the same moment, and
// one of a workflow too short to matter.
func TestRunsThatDontCount(t *testing.T) {
	file := map[string]string{"ci.yml": "name: CI\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: npm test}]}\n", "title.yml": "name: Title\non: pull_request\njobs:\n  title: {runs-on: x, steps: [{run: ./title}]}\n"}
	good := func() ci.Job { return did("test", "success", 0, 5, 300, "Run npm test", 295) }
	h := byHand(t, file, 60, func(push int) []*ci.Run {
		switch push % 3 {
		case 0: // somebody approved it later: that is a second attempt
			r := one("success", good())
			r[0].Attempt, r[0].Jobs[0].Attempt = 2, 2
			return r
		case 1: // opened with a label
			first := did("test", "cancelled", 0, 1, 1)
			first.Runner = ""
			second := &ci.Run{Created: start.Add(2 * time.Second), Jobs: []ci.Job{good()}}
			return append(one("cancelled", first), second)
		}
		return one("success", good())
	})
	rep := Rank(h, prices())
	if rep.Held != 20 || rep.Green != 40 || rep.Cancelled != 0 || rep.Median != 300 {
		t.Errorf("%d held, %d green, %d cancelled, median %v", rep.Held, rep.Green, rep.Cancelled, rep.Median)
	}

	h = byHand(t, file, 60, func(push int) []*ci.Run {
		title := &ci.Run{Path: "title.yml", Conclusion: map[bool]string{true: "failure"}[push%4 == 0]}
		return append(one("success", good()), title)
	})
	for _, r := range h.Runs {
		if strings.HasSuffix(r.Path, "title.yml") {
			r.Read, r.Updated = false, r.Created.Add(9*time.Second)
		}
	}
	h.Light = []string{".github/workflows/title.yml"}
	rep = Rank(h, prices())
	if notes := strings.Join(rep.Notes, " "); rep.Green != 45 || rep.Red != 15 || rep.Median != 300 || !strings.Contains(notes, "15 of the red pushes failed only in workflows too short to decide the wait, so their wait is in the figures: `Title`.") || !strings.Contains(notes, "Too short to matter for the wait, so their jobs weren't read, and the machine time leaves them out: `Title`.") {
		t.Errorf("%d green, %d red, median %v: %s", rep.Green, rep.Red, rep.Median, notes)
	}
}

// TestCodeQLCheck requires the check that GitHub adds when the scan is over. It has the name of no job.
func TestCodeQLCheck(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: npm test}]}\n"
	const scanner = "dynamic/github-code-scanning/codeql"
	h := byHand(t, map[string]string{"ci.yml": file}, 40, func(push int) []*ci.Run {
		return append(one("success", did("test", "success", 0, 5, 100, "Run npm test", 95)),
			&ci.Run{Name: "CodeQL", Event: workflow.Dynamic, Path: "codeql", Created: start.Add(3 * time.Second), Jobs: []ci.Job{did("Analyze (go)", "success", 4, 10, 700+push, "Initialize CodeQL", 30, "Perform CodeQL Analysis", 660+push), did("Analyze (actions)", "success", 4, 10, 60, "Perform CodeQL Analysis", 50)}})
	})
	for _, r := range h.Runs {
		if strings.HasSuffix(r.Path, "/codeql") {
			r.Path = scanner
		}
	}
	h.Workflows[scanner] = workflow.Scanner(scanner, "CodeQL")
	h.Required = []string{"CodeQL", "test"}
	rep := Rank(h, prices())
	if fmt.Sprint(rep.WaitsFor) != "[CodeQL test]" || rep.Median < 700 || rep.Last[0].Name != "Analyze (go)" || strings.Contains(strings.Join(rep.Notes, " "), "their time isn't seen") {
		t.Errorf("waits %v for %v, last %v; %q", rep.Median, rep.WaitsFor, rep.Last, rep.Notes)
	}
	if f := find(rep, "long-step"); f == nil || f.Step != "Perform CodeQL Analysis" || !strings.Contains(f.Fix, "still reports on the pull request") || f.File != "" {
		t.Errorf("%+v", f)
	}
}

// TestNotes says so when there is little to go by, and when what was read won't be kept.
func TestNotes(t *testing.T) {
	h := world{yaml: plain, pushes: 12, step: usual(quick)}.history(t)
	h.Trimmed = true
	if notes := strings.Join(Rank(h, prices()).Notes, " "); !strings.Contains(notes, "rest on only 12 pushes that got through at the first attempt") || !strings.Contains(notes, "a limited number of requests an hour.") || strings.Contains(notes, "is kept") {
		t.Error(notes)
	}
	h.Kept, h.Aside, h.Workflows["b.yml"] = true, []string{"a.yml", "b.yml"}, &workflow.Workflow{Path: "b.yml", Name: "Nightly"}
	if notes := strings.Join(Rank(h, prices()).Notes, " "); !strings.Contains(notes, "What was read is kept") || !strings.Contains(notes, "weren't read: `Nightly` and `a.yml`.") {
		t.Error(notes)
	}
}
