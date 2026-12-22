package analyze

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// listed makes a job as the API lists it, with steps given as start, end and name.
func listed(seconds int, rows ...any) *ci.Job {
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	j := &ci.Job{Name: "e2e", Attempt: 1, Conclusion: "success", Created: at(-5), Start: at(0), End: at(seconds), Runner: "x"}
	for i := 0; i < len(rows); i += 3 {
		j.Steps = append(j.Steps, ci.Step{Name: rows[i+2].(string), Conclusion: "success", Start: at(rows[i].(int)), End: at(rows[i+1].(int))})
	}
	return j
}

// TestStepsThatOverlap has two jobs of supabase/supabase as GitHub listed them in December 2026.
func TestStepsThatOverlap(t *testing.T) {
	const file = `
on: pull_request
jobs:
  e2e:
    runs-on: x
    steps:
      - {name: Install dependencies, run: pnpm install}
      - {name: Install Playwright Browsers, id: browsers, background: true, run: pnpm exec playwright install chromium}
      - uses: docker/login-action@v4
      - {name: Start supabase, id: supabase, background: true, run: pnpm exec supabase start}
      - {name: Build studio, run: pnpm run build:studio}
      - {name: Wait for supabase and Playwright browsers, wait: [supabase, browsers]}
      - {name: Run Playwright tests, run: pnpm e2e}
  typecheck:
    runs-on: x
    steps:
      - {name: Install deps, run: pnpm install}
      - parallel:
          - {name: Run TypeScript type check, run: pnpm run typecheck}
          - {name: Run Lint, run: pnpm run lint}
  served:
    runs-on: x
    steps:
      - {name: Start server, id: server, background: true, run: npm start}
      - {name: Wait for it, run: npx wait-on tcp:3000}
      - {name: Run tests, run: npm run e2e}
      - {name: Stop server, cancel: server}
`
	w, err := workflow.Parse("ci.yml", []byte(file), nil)
	if err != nil {
		t.Fatal(err)
	}
	e2e := listed(301, 1, 4, "Set up job", 25, 29, "Install dependencies", 29, 46, "Install Playwright Browsers", 30, 33, "Run docker/login-action@v4",
		33, 52, "Start supabase", 33, 63, "Build studio", 63, 63, "Wait for supabase and Playwright browsers", 63, 291, "Run Playwright tests")
	types := listed(40, 1, 2, "Set up job", 24, 28, "Install deps", 28, 35, "Run TypeScript type check", 28, 32, "Run Lint", 28, 35, "Parallel group", 35, 35, "Complete job")
	server := listed(100, 0, 10, "Install", 10, 97, "Start server", 10, 20, "Wait for it", 20, 95, "Run tests", 95, 97, "Stop server", 97, 98, "Post Install")
	type want struct{ seconds, most float64 }
	for _, c := range []struct {
		name string
		job  *ci.Job
		def  *workflow.Job
		want map[string]want
	}{
		{"with the file", e2e, w.Job("e2e"), map[string]want{"Install dependencies": {4, 4}, "Install Playwright Browsers": {1, 0}, "Run docker/login-action": {3, 3},
			"Start supabase": {0, 0}, "Build studio": {30, 11}, "Run Playwright tests": {228, 228}}},
		{"parallel", types, w.Job("typecheck"), map[string]want{"Install deps": {4, 4}, "Run TypeScript type check": {7, 3}, "Run Lint": {0, 0}}},
		{"parallel without the file", types, nil, map[string]want{"Install deps": {4, 4}, "Run TypeScript type check": {3, 3}, "Run Lint": {4, 0}}},
		{"steps before the job", listed(204, -13, -7, "Set up job", -7, 38, "Run Swatinem/rust-cache@v2", 38, 201, "Run tests"), nil,
			map[string]want{"Set up job": {0, 0}, "Run Swatinem/rust-cache": {38, 38}, "Run tests": {163, 163}}},
		{"a server for the tests", server, w.Job("served"), map[string]want{"Install": {10, 10}, "Start server": {2, 0}, "Wait for it": {10, 10}, "Run tests": {75, 75}, "Post Install": {1, 1}}},
		// Nothing says here that the server is stopped, and not waited for. Then the tests are said to save too little.
		{"a server without the file", server, nil, map[string]want{"Install": {10, 10}, "Start server": {0, 0}, "Run tests": {75, 1}, "Stop server": {2, 1}, "Post Install": {1, 1}}},
	} {
		got := map[string]want{}
		for _, s := range steps(c.job, c.def) {
			got[s.Key] = want{s.Seconds, s.Most}
		}
		for k, x := range c.want {
			if got[k] != x {
				t.Errorf("%s: %s has %v, want %v", c.name, k, got[k], x)
			}
		}
		if _, listed := got[workflow.Group]; listed {
			t.Errorf("%s: the group counts as a step", c.name)
		}
	}
}

// program is a job's steps in order. run plays it, with one step that takes no time.
type program []struct {
	kind string // step, beside, server, wait (for all but the server), one (wait for the last one started), or stop (the server)
	took int
}

func (p program) run(skip int) (at []span, total float64) {
	now := 0.0
	var open []int
	for i, s := range p {
		of := []string{"nothing"}
		took := float64(s.took)
		if i == skip {
			took = 0
		}
		from := now
		switch s.kind {
		case "beside":
			open = append(open, i)
			at = append(at, span{from: from, to: from + took, beside: true, id: fmt.Sprint(i)})
			continue
		case "server":
			at = append(at, span{from: from, to: math.Inf(1), beside: true, id: "server"})
			continue
		case "wait":
			for _, k := range open {
				now = max(now, at[k].to)
			}
			for _, k := range open {
				of = append(of, at[k].id)
			}
			open = nil
		case "one":
			if len(open) > 0 {
				k := open[len(open)-1]
				now, of, open = max(now, at[k].to), []string{at[k].id}, open[:len(open)-1]
			}
		case "stop":
			of = []string{"server"}
			now += took
			for k := range at {
				if math.IsInf(at[k].to, 1) {
					at[k].to = now
				}
			}
		default:
			now += took
		}
		at = append(at, span{from: from, to: now, idle: s.kind != "step", stops: s.kind == "stop", of: of})
	}
	for _, k := range open {
		now = max(now, at[k].to)
	}
	for k := range at { // GitHub stops it when the job ends
		at[k].to = min(at[k].to, now)
	}
	return at, now
}

// TestReplayOfAJob plays random jobs with and without each of their steps. What Most says a step would save has to be
// what it saves, and the seconds have to add up to the job.
func TestReplayOfAJob(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	overlaps := 0
	for range 3000 {
		var p program
		server := false
		for range 2 + rng.IntN(9) {
			kind := []string{"step", "step", "step", "beside", "beside", "wait", "one", "server"}[rng.IntN(8)]
			if kind == "server" && server {
				kind = "step"
			}
			server = server || kind == "server"
			p = append(p, struct {
				kind string
				took int
			}{kind, 1 + rng.IntN(60)})
		}
		if server {
			p = append(p, struct {
				kind string
				took int
			}{"stop", 1})
		}
		at, total := p.run(-1)
		if now := without(-1, slices.Clone(at), total); math.Abs(now-total) > 1e-9 {
			t.Fatalf("%v: the replay of what happened ends at %v, not %v", p, now, total)
		}
		out := make([]Step, len(at))
		divide(out, slices.Clone(at), total)
		sum := 0.0
		for i, s := range p {
			sum += out[i].Seconds
			if out[i].Beside {
				overlaps++
			}
			if s.kind != "step" && s.kind != "beside" {
				continue
			}
			_, less := p.run(i)
			if math.Abs(out[i].Most-(total-less)) > 1e-9 {
				t.Fatalf("%v: without step %d the job ends %v sooner, not %v\n%v", p, i, total-less, out[i].Most, at)
			}
		}
		if least := total; sum > total+1e-9 || sum < least-1-1e-9 || !server && sum < least-1e-9 { // stopping the server took a second
			t.Fatalf("%v: the steps add up to %v of %v\n%v", p, sum, total, at)
		}
	}
	if overlaps < 1000 {
		t.Errorf("only %d steps ran beside others", overlaps)
	}
}

// TestParallelPatch puts the patch in the file. It has to be valid, keep the steps as they were, and save what the
// finding promises.
func TestParallelPatch(t *testing.T) {
	const before = "name: CI\non: pull_request\njobs:\n  ci:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v7\n      - name: Install dependencies\n        run: npm ci\n\n"
	const checks = "      # Style first.\n      - run: npm run lint\n\n      # Types catch more.\n      - name: Types\n        env:\n          CI: \"1\"\n        run: |\n          npm run typecheck\n\n          npm run typecheck:tests\n      - run: npm test\n"
	const after = "      - {name: Tell, run: ./tell}\n"
	took := usual(with(quick, "Run npm run lint", 60., "Types", 50., "Run npm test", 90.))
	is := world{yaml: before + checks + after, pushes: 80, step: took}
	h := is.history(t)
	f := find(Rank(h, prices()), "one-by-one")
	if f == nil {
		t.Fatal("three checks in a row went unnoticed")
	}
	const patch = "- parallel:\n    - run: npm run lint\n    - name: Types\n      env:\n        CI: \"1\"\n      run: |\n        npm run typecheck\n\n        npm run typecheck:tests\n    - run: npm test"
	if f.Patch != patch || f.Line != 12 || f.Minutes <= 0 {
		t.Fatalf("line %d, %.0f minutes, patch:\n%s", f.Line, f.Minutes, f.Patch)
	}
	fixed := is
	fixed.yaml = before + "      " + strings.ReplaceAll(patch, "\n", "\n      ") + "\n" + after
	now := fixed.history(t)
	if def := now.Workflows[".github/workflows/ci.yml"].Jobs[0]; len(def.Steps) != 7 || !def.Steps[2].Background || def.Steps[3].Run != "npm run typecheck\n\nnpm run typecheck:tests\n" || !def.Steps[5].Idle {
		t.Fatalf("the patched file reads %+v", def.Steps)
	}
	was, n := waited(h, start)
	is2, _ := waited(now, start)
	promised, real := f.Weekly/(h.PerWeek/80), was-is2
	if math.Abs(promised-real) > .02*real {
		t.Errorf("promised %.0f s a push, really %.0f", promised/float64(n), real/float64(n))
	}
	rep := Rank(now, prices())
	if f := find(rep, "one-by-one"); f != nil {
		t.Errorf("checks that already run together: %s", f.Title)
	}
	if f := find(Rank(is.until(t, 80, fixed), prices()), "one-by-one"); f != nil {
		t.Errorf("the file has the patch, and no push came since: %s", f.Title)
	}
	sum := 0.0
	for _, p := range rep.Parts {
		sum += p.Share
	}
	if sum < .98 || sum > 1.0001 {
		t.Errorf("the parts of the wait add up to %.0f%%", 100*sum)
	}

	// With a build in between, the tests may need it. And an Enterprise Server doesn't know `parallel` yet.
	is.yaml = strings.Replace(is.yaml, "      - run: npm test\n", "      - run: npm run build\n      - run: npm test\n", 1)
	if f = find(Rank(is.history(t), prices()), "one-by-one"); f == nil || f.Patch != "" || !strings.Contains(f.Fix, "`background: true`") {
		t.Errorf("a build in between: %+v", f)
	}
	h.URL = "https://github.acme.example/acme/shop"
	if f = find(Rank(h, prices()), "one-by-one"); f == nil || f.Patch != "" || strings.Contains(f.Fix, "parallel") || f.Minutes >= 0 {
		t.Errorf("Enterprise Server: %+v", f)
	}
}
