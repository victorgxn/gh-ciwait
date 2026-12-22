package analyze

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func with(m map[string]float64, more ...any) map[string]float64 {
	out := map[string]float64{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i < len(more); i += 2 {
		out[more[i].(string)] = more[i+1].(float64)
	}
	return out
}

func prices() Prices { return Prices{} }

// TestPlantedCauseComesFirst plants one problem at a time. It has to be the first finding, and the saving promised has
// to be what the same pushes gain in a world where it is fixed.
func TestPlantedCauseComesFirst(t *testing.T) {
	missed := func(w world, share float64) func(int, string, string, float64) float64 {
		return func(push int, job, step string, luck float64) float64 {
			if step == "Install dependencies" && w.chance("miss", push) < share {
				return 100 * luck
			}
			return usual(quick)(push, job, step, luck)
		}
	}
	const oneJob = "name: CI\non: pull_request\njobs:\n  ci:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v7\n      - {name: Install dependencies, run: npm ci}\n      - run: npm run lint\n      - run: npm run typecheck\n      - run: npm test\n"
	const threeJobs = "name: CI\non: pull_request\njobs:\n" +
		"  lint:\n    runs-on: x\n    steps: [{uses: actions/checkout@v7}, {name: Install dependencies, run: npm ci}, {run: npm run lint}]\n" +
		"  types:\n    runs-on: x\n    steps: [{uses: actions/checkout@v7}, {name: Install dependencies, run: npm ci}, {run: npm run typecheck}]\n" +
		"  test:\n    runs-on: x\n    steps: [{uses: actions/checkout@v7}, {name: Install dependencies, run: npm ci}, {run: npm test}]\n"
	checks := with(quick, "Run npm run lint", 60., "Run npm run typecheck", 50., "Run npm test", 90.)
	const shards = "name: CI\non: pull_request\njobs:\n  e2e:\n    strategy: {matrix: {shard: [1, 2, 3]}}\n    runs-on: ubuntu-latest\n    steps: [{uses: actions/checkout@v7}, {name: E2E, run: 'npx playwright test --shard=${{ matrix.shard }}/3'}]\n"
	parts := map[string][]string{"e2e": {"e2e (1)", "e2e (2)", "e2e (3)"}}
	waitsForLint := strings.Replace(plain, "  test:\n", "  test:\n    needs: lint\n", 1)
	noPush := strings.Replace(plain, "  push: {branches: [main]}\n", "", 1)

	for _, c := range []struct {
		id        string
		is, fixed world
		within    float64 // of the real gain
		says      string
	}{
		{id: "cache-miss", is: world{yaml: plain, step: missed(world{}, .3)}, fixed: world{yaml: plain, step: usual(quick)}, within: .15,
			says: "`Install dependencies` is slow in"},
		{id: "cache-miss", is: world{yaml: noPush, step: missed(world{}, .3)}, fixed: world{yaml: noPush, step: usual(quick)}, within: .15,
			says: "No workflow with a cache runs on `main`"},
		{id: "one-by-one", is: world{yaml: oneJob, step: usual(checks)}, fixed: world{yaml: threeJobs, step: usual(checks)}, within: .15,
			says: "runs 3 checks one after another"},
		{id: "needless-wait", is: world{yaml: waitsForLint, step: usual(quick)}, fixed: world{yaml: plain, step: usual(quick)}, within: .1,
			says: "`test` waits for `lint` and uses nothing from it"},
		{id: "queue", is: world{yaml: plain, step: usual(quick), wait: func(push int, _ string, luck float64) float64 {
			if push%5 < 2 {
				return 150 * luck
			}
			return 4 * luck
		}}, fixed: world{yaml: plain, step: usual(quick)}, within: .1, says: "1 in 10 waits over"},
		{id: "uneven-shards", is: world{yaml: shards, legs: parts, step: usual(map[string]float64{"e2e (1)/E2E": 60, "e2e (2)/E2E": 80, "e2e (3)/E2E": 220})},
			fixed: world{yaml: shards, legs: parts, step: usual(map[string]float64{"E2E": 120})}, within: .15, says: "The 3 parts of `e2e` are uneven"},
		{id: "split-tests", is: world{yaml: plain, step: usual(with(quick, "Run npm test", 400.))}, fixed: world{yaml: plain, step: usual(with(quick, "Run npm test", 200.))}, within: .1,
			says: "`Run npm test` takes 6m"},
		{id: "slower", is: world{yaml: plain, step: func(push int, job, step string, luck float64) float64 {
			if step == "Run npm test" && push >= 70 {
				return 110 * luck
			}
			return usual(quick)(push, job, step, luck)
		}}, fixed: world{yaml: plain, step: usual(quick)}, within: .15, says: "got 1m"},
	} {
		t.Run(c.id, func(t *testing.T) {
			for seed := range uint64(5) {
				c.is.seed, c.is.pushes, c.fixed.seed, c.fixed.pushes = seed, 120, seed, 120
				h := c.is.history(t)
				rep := Rank(h, prices())
				if len(rep.Findings) == 0 || rep.Findings[0].ID != c.id || !rep.Findings[0].Strong {
					t.Fatalf("seed %d: want %s first, got %s", seed, c.id, titles(rep))
				}
				f := rep.Findings[0]
				if text := f.Title + " " + strings.Join(f.Why, " "); !strings.Contains(text, c.says) {
					t.Errorf("want %q in: %s", c.says, text)
				}
				was, n := waited(h, f.Since)
				now, _ := waited(c.fixed.history(t), f.Since)
				promised, real := f.Weekly/(rep.PerWeek/float64(n)), was-now
				if (c.id == "slower") == f.Since.IsZero() {
					t.Errorf("seed %d: counted since %v", seed, f.Since)
				}
				if math.Abs(promised-real) > c.within*real {
					t.Errorf("seed %d: promised %.0f s a push, really %.0f", seed, promised/float64(n), real/float64(n))
				}
				if c.id != "queue" && (f.File != ".github/workflows/ci.yml" || f.Line == 0) {
					t.Errorf("points to %s:%d", f.File, f.Line)
				}

				// Fixed two thirds of the way in, it isn't advised again, or only for what is left of it.
				c.is.pushes, c.fixed.pushes = 240, 240
				fixed := start.Add(160 * 90 * time.Minute)
				rep = Rank(c.is.until(t, 160, c.fixed), prices())
				if now := find(rep, c.id); now != nil && now.Strong && (now.Saves > .6*f.Saves || since(rep, now).Sub(fixed).Abs() > 5*time.Hour) {
					t.Errorf("seed %d: fixed, and advised again: %+v", seed, now)
				}
				if x := rep.Changed; c.id != "cache-miss" && c.id != "slower" && c.id != "needless-wait" && (x == nil || x.At.Sub(fixed).Abs() > 24*time.Hour || c.id != "queue" && x.Before < rep.Median+15) {
					t.Errorf("seed %d: %+v, and then %.0f", seed, x, rep.Median)
				}
			}
		})
	}
}

func titles(rep *Report) string {
	var out []string
	for _, f := range rep.Findings {
		out = append(out, fmt.Sprintf("%s (%v, %.0f s): %s", f.ID, f.Strong, f.order, f.Title))
	}
	return "\n  " + strings.Join(out, "\n  ")
}

// TestHealthyRepositoryIsLeftAlone checks that a CI of a minute has nothing worth acting on.
func TestHealthyRepositoryIsLeftAlone(t *testing.T) {
	bad := 0
	for seed := range uint64(40) {
		rep := Rank(world{yaml: plain, seed: seed, pushes: 100, step: usual(quick)}.history(t), prices())
		for _, f := range rep.Findings {
			if f.Strong {
				bad++
				t.Logf("seed %d: %s", seed, f.Title)
			}
		}
	}
	if bad > 0 {
		t.Errorf("%d findings in 40 healthy histories", bad)
	}
}

func TestReliability(t *testing.T) {
	flaky := world{yaml: plain, pushes: 100, step: usual(quick), fail: func(push int, job string, attempt int) string {
		if push%10 == 3 && job == "test" && attempt == 1 {
			return "Run npm test"
		}
		return ""
	}}
	rep := Rank(flaky.history(t), prices())
	f := find(rep, "flaky")
	if f == nil || !strings.Contains(f.Why[0], "10 of 100 pushes") || f.Step != "Run npm test" || rep.Red != 10 || rep.Green != 90 {
		t.Errorf("flaky: %+v, %d red, %d green", f, rep.Red, rep.Green)
	}

	lint := world{yaml: plain, pushes: 100, step: usual(quick), fail: func(push int, job string, attempt int) string {
		switch {
		case attempt > 1:
			return "stop"
		case push%8 == 1 && job == "lint":
			return "Run npm run lint"
		case push%20 == 7 && job == "test":
			return "Run npm test"
		}
		return ""
	}}
	rep = Rank(lint.history(t), prices())
	if f = find(rep, "red-on-lint"); f == nil || !strings.HasPrefix(f.Title, "13% of pushes") || f.Step != "Run npm run lint" || !strings.Contains(f.Why[0], "13 of the 18 red pushes") {
		t.Errorf("lint: %+v", f)
	}
	if find(rep, "flaky") != nil {
		t.Error("a failure nobody ran again isn't flaky")
	}
}

func find(rep *Report, id string) *Finding {
	for i := range rep.Findings {
		if rep.Findings[i].ID == id {
			return &rep.Findings[i]
		}
	}
	return nil
}

func TestMoney(t *testing.T) {
	w := world{yaml: strings.Replace(plain, `concurrency: {group: "${{ github.ref }}", cancel-in-progress: true}`, "", 1), pushes: 100, every: 45 * time.Second,
		step: usual(with(quick, "Run npm test", 150.)), branch: func(push int) string { return fmt.Sprint("feat/", push/4) }}
	h := w.history(t)
	f := find(Rank(h, prices()), "superseded")
	if f == nil || !strings.Contains(f.Why[0], "75 of 100 pushes") || f.Minutes <= 0 || f.Dollars <= 0 {
		t.Fatalf("superseded: %+v", f)
	}
	// Three of every four pushes run on for about 170 - 45 seconds in the test job after the next one arrives.
	if want := 75 * 127 / 60. * h.PerWeek / 100 * month; math.Abs(f.Minutes-want) > .1*want {
		t.Errorf("superseded frees %.0f minutes a month, want about %.0f", f.Minutes, want)
	}

	w = world{yaml: plain, pushes: 60, step: usual(quick), twice: func(push int) bool { return push%3 == 0 }}
	rep := Rank(w.history(t), prices())
	if f = find(rep, "runs-twice"); f == nil || !strings.Contains(f.Why[0], "20 of 60 pushes") || f.Line != 4 || math.Abs(f.Minutes-rep.Minutes/3) > .1*rep.Minutes {
		t.Errorf("runs twice: %+v of %.0f minutes", f, rep.Minutes)
	}

	hang := strings.ReplaceAll(plain, "    timeout-minutes: 10\n", "")
	w = world{yaml: hang, pushes: 60, step: func(push int, job, step string, luck float64) float64 {
		if push%25 == 5 && step == "Run npm test" {
			return 21600
		}
		return usual(quick)(push, job, step, luck)
	}, fail: func(push int, job string, attempt int) string {
		if attempt > 1 {
			return "stop"
		}
		if push%25 == 5 && job == "test" {
			return "Run npm test"
		}
		return ""
	}, every: 10 * time.Hour}
	if f = find(Rank(w.history(t), prices()), "no-timeout"); f == nil || !strings.Contains(f.Why[0], "3 runs took up to 6h") || !strings.Contains(f.Fix, "timeout-minutes: 10") {
		t.Errorf("hangs: %+v", f)
	}
	w.yaml = plain
	if f = find(Rank(w.history(t), prices()), "no-timeout"); f != nil {
		t.Error("a job with a limit was told to set one")
	}

	const tiny = "name: CI\non: pull_request\njobs:\n  a: {runs-on: x, steps: [{run: ./a}]}\n  b: {runs-on: x, steps: [{run: ./b}]}\n  c: {runs-on: x, steps: [{run: ./c}]}\n  test: {runs-on: x, steps: [{run: npm test}]}\n"
	w = world{yaml: tiny, pushes: 60, step: usual(quick)}
	if f = find(Rank(w.history(t), prices()), "tiny-jobs"); f == nil || !strings.HasPrefix(f.Title, "3 short jobs") || f.Minutes <= 0 {
		t.Errorf("tiny jobs: %+v", f)
	}
	w.public = true
	if f = find(Rank(w.history(t), Prices{Public: true}), "tiny-jobs"); f != nil {
		t.Error("nobody pays for the minutes of a public repository")
	}
}

func TestReplay(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 300 {
		p := random(rng)
		if s := p.Saved(Change{}); s != 0 {
			t.Fatalf("changing nothing saves %v", s)
		}
		_, parts := p.Path()
		sum := 0.0
		for k, s := range parts {
			if sum += s; s < -1e-9 {
				t.Errorf("%s takes %v", k, s)
			}
		}
		if math.Abs(sum-p.Wait) > 1e-6 {
			t.Errorf("the parts add up to %v, the wait is %v", sum, p.Wait)
		}
		all := Change{Cut: func(*Node) float64 { return math.Inf(1) }, Wait: func(*Node) float64 { return math.Inf(1) }}
		less, more, prev := rng.IntN(len(p.Nodes)), 0.0, 0.0
		for _, cut := range []float64{0, 5, 20, 80, 1e9} {
			more = p.Saved(Change{Cut: func(n *Node) float64 {
				if n == &p.Nodes[less] {
					return cut
				}
				return 0
			}})
			if more < prev || more > cut {
				t.Errorf("cutting %v s off one job saves %v, and a smaller cut %v", cut, more, prev)
			}
			prev = more
		}
		if top := p.Saved(all); top < prev || top > p.Wait {
			t.Errorf("cutting everything saves %v of %v, one job alone %v", top, p.Wait, prev)
		}
		if s := p.Saved(Change{Free: func(_, _ *Node) bool { return true }}); s < 0 || s > p.Wait {
			t.Errorf("starting everything at once saves %v of %v", s, p.Wait)
		}
	}
}

// random makes a push of a few jobs with needs, the way link leaves them.
func random(rng *rand.Rand) *Push {
	p := &Push{}
	for i := range 2 + rng.IntN(8) {
		n := Node{Waited: rng.IntN(4) > 0 || i == 0}
		for k := range i {
			if rng.IntN(4) == 0 {
				n.Needs = append(n.Needs, k)
			}
		}
		n.Queued = p.ready(&n) + float64(rng.IntN(5))
		n.Start = n.Queued + float64(rng.IntN(60))
		n.End = n.Start + float64(rng.IntN(300))
		p.Nodes = append(p.Nodes, n)
		if n.Waited {
			p.Wait = max(p.Wait, n.End)
		}
	}
	return p
}
