package analyze

import (
	"fmt"
	"strings"
	"testing"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// TestMissesOverTime has a cache that somebody mended a while ago, and one that most runs miss.
func TestMissesOverTime(t *testing.T) {
	w := world{yaml: plain, pushes: 100}
	slow := func(misses func(push int) bool) *Finding {
		w.step = func(push int, job, step string, luck float64) float64 {
			if step == "Install dependencies" && misses(push) {
				return 100 * luck
			}
			return usual(quick)(push, job, step, luck)
		}
		return find(Rank(w.history(t), prices()), "cache-miss")
	}
	for _, mended := range []int{40, 70} {
		if f := slow(func(push int) bool { return push < mended }); f != nil {
			t.Errorf("mended at push %d: %+v", mended, f)
		}
	}
	if f := slow(func(push int) bool { return push < 98 && push%10 < 3 }); f == nil {
		t.Error("two quick runs in a row aren't a repair")
	}
	if f := slow(func(push int) bool { return push%10 < 7 }); f == nil || !strings.HasPrefix(f.Why[0], "140 of 200 runs take about 1m 4") || !strings.HasSuffix(f.Why[0], ", and the rest 12s. It is so in `lint` and `test`.") {
		t.Errorf("most runs miss: %+v", f)
	}
}

// TestSuites splits matrix jobs into the suites they are parts of.
func TestSuites(t *testing.T) {
	for _, c := range []struct {
		names string
		want  string
	}{
		{"e2e (1)|e2e (2)|e2e (3)", "3"},
		{"e2e (chromium, 1)|e2e (chromium, 2)|e2e (webkit, 1)|e2e (webkit, 2)", "2 2"},
		{"test (22, 0, 4)|test (22, 1, 4)|test (22, 2, 4)|test (22, 3, 4)", "4"},
		{"test (22, 1/2)|test (22, 2/2)|test (24, 1/2)|test (24, 2/2)", "2 2"},
		{"unit (api)|unit (web)|unit (worker)", "3"},
		{"test (ubuntu, api)|test (windows, api)", ""}, // who knows
		{"test (22)|test (24)", "2"},                   // versions, but then no shard word brought it here
		{"api tests|web tests", ""},
		{"shard 1|shard 2|shard 3", "3"},
	} {
		names, sizes := strings.Split(c.names, "|"), map[string]int{}
		of := suites(names)
		var got []string
		for _, n := range names {
			if of[n] != "" {
				sizes[of[n]]++
			}
		}
		for _, s := range sorted(sizes) {
			got = append(got, fmt.Sprint(sizes[s]))
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q, want %q: %v", c.names, got, c.want, of)
		}
	}
}

// TestEvenShardsOnTwoSystems has a slow system whose parts are as even as those of the quick one.
func TestEvenShardsOnTwoSystems(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  e2e:\n    strategy: {matrix: {browser: [chromium, webkit], shard: [1, 2, 3]}}\n    runs-on: ubuntu-latest\n    steps: [{uses: actions/checkout@v7}, {name: E2E, run: 'npx playwright test --project=${{ matrix.browser }} --shard=${{ matrix.shard }}/3'}]\n"
	var legs []string
	for i := range 6 {
		legs = append(legs, fmt.Sprintf("e2e (%s, %d)", []string{"chromium", "webkit"}[i/3], i%3+1))
	}
	slowest := ""
	w := world{yaml: file, pushes: 100, legs: map[string][]string{"e2e": legs}, step: func(_ int, job, step string, luck float64) float64 {
		switch {
		case step != "E2E":
			return 3 * luck
		case job == slowest:
			return 420 * luck
		case strings.Contains(job, "webkit"):
			return 220 * luck
		}
		return 120 * luck
	}}
	rep := Rank(w.history(t), prices())
	if f := find(rep, "split-tests"); find(rep, "uneven-shards") != nil || f == nil || !strings.HasSuffix(f.Title, "in each of 3 parts") || f.Fix != "Split the suite into 6 parts instead of 3." {
		t.Errorf("even: %+v, %s", f, titles(rep))
	}
	slowest = legs[4]
	if f := find(Rank(w.history(t), prices()), "uneven-shards"); f == nil || f.Title != "The 3 parts of `e2e` are uneven" {
		t.Errorf("one part takes twice as long: %+v", f)
	}
}

// TestNeedsWithAReason has jobs that wait for others without using what they made, and are right to.
func TestNeedsWithAReason(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test:\n    runs-on: x\n    outputs: {changed: 'yes'}\n    steps: [{uses: actions/checkout@v7}, {run: npm test}]\n  last:\n    needs: [test]\n    runs-on: x\n    "
	run := func(rest, step string, required ...string) *Finding {
		h := world{yaml: file + rest + "\n", pushes: 60, step: usual(map[string]float64{"Run npm test": 300, step: 200})}.history(t)
		h.Required = required
		return find(Rank(h, prices()), "needless-wait")
	}
	for rest, step := range map[string]string{
		"steps: [{uses: actions/checkout@v7}, {uses: docker/build-push-action@v7, with: {push: true}}]":       "Run docker/build-push-action@v7",
		"steps: [{uses: docker/build-push-action@v7, with: {outputs: 'type=image,push=true'}}]":               "Run docker/build-push-action@v7",
		"steps: [{uses: goreleaser/goreleaser-action@v7, with: {args: release --clean}}]":                     "Run goreleaser/goreleaser-action@v7",
		"steps: [{name: Image, run: 'docker build -t ghcr.io/acme/shop . && docker push ghcr.io/acme/shop'}]": "Image",
		"steps: [{name: Build and publish, run: ./publish.sh}]":                                               "Build and publish",
		"steps: [{name: Build, run: npm run build}, {run: npm run deploy:preview}]":                           "Build",
		"permissions: {packages: write}\n    steps: [{name: Build, run: make}]":                               "Build",
		"environment: preview\n    steps: [{name: Build, run: npm run build}]":                                "Build",
		"if: needs.test.outputs.changed == 'yes'\n    steps: [{name: Build, run: npm run build}]":             "Build",
		"if: needs['test'].outputs.changed == 'yes'\n    steps: [{name: Build, run: npm run build}]":          "Build",
		"steps: [{name: Build, run: npm run build, env: {SEEN: '${{ toJSON( needs ) }}'}}]":                   "Build",
	} {
		if f := run(rest, step); f != nil {
			t.Errorf("%s: %+v", rest, f)
		}
	}
	for _, rest := range []string{"steps: [{name: Build, run: npm run build}]", "steps: [{name: Build, run: cargo build --release}]", "steps: [{name: Build, uses: docker/build-push-action@v7, with: {push: false}}]"} {
		if f := run(rest, "Build"); f == nil || f.Line != 9 {
			t.Errorf("%s: it does wait for nothing: %+v", rest, f)
		}
	}
	// The one required check is a job that does nothing, and doesn't start when the tests fail. That is its use.
	for _, step := range []string{"{name: All tests passed, run: 'exit 0'}", "{name: Tests passed, run: echo ok}", "{run: 'echo \"All tests passed\"'}", "{name: Build succeeded, run: 'true'}"} {
		if f := run("steps: ["+step+"]", "", "last"); f != nil {
			t.Errorf("%s: %+v", step, f)
		}
	}
	// And a check that does something, but starts only once the tests passed, which nobody requires.
	if f := run("steps: [{name: Build, run: npm run build}]", "Build", "last"); f != nil {
		t.Errorf("a merge could go ahead with failing tests: %+v", f)
	}
	if f := run("steps: [{name: Build, run: npm run build}]", "Build", "last", "test"); f == nil {
		t.Error("both are required, so the order adds nothing")
	}
}

// TestCalledWorkflow points each fix to the file it belongs in.
func TestCalledWorkflow(t *testing.T) {
	files := map[string]string{"ci.yml": "name: CI\non: pull_request\njobs:\n  lint:\n    runs-on: x\n    steps: [{run: npm run lint}]\n\n\n\n\n\n\n  tests:\n    needs: [lint]\n    uses: ./.github/workflows/tests.yml\n",
		"tests.yml": "name: Tests\non: workflow_call\njobs:\n  unit:\n    runs-on: x\n    steps: [{uses: actions/setup-node@v7, with: {cache: npm}}, {run: npm ci}, {run: npm test}]\n"}
	h := byHand(t, files, 100, func(push int) []*ci.Run {
		install := 12
		if (push*37+11)%100 < 30 {
			install = 90
		}
		return one("success", did("lint", "success", 0, 5, 120, "Run npm run lint", 115),
			did("tests / unit", "success", 121, 126, 427+install, "Run actions/setup-node@v7", 1, "Run npm ci", install, "Run npm test", 300))
	})
	rep := Rank(h, prices())
	for id, want := range map[string]string{"needless-wait": "ci.yml:14", "cache-miss": "ci.yml:1", "split-tests": "tests.yml:6"} {
		if f := find(rep, id); f == nil || fmt.Sprintf("%s:%d", f.File, f.Line) != ".github/workflows/"+want {
			t.Errorf("%s: %+v", id, f)
		}
	}
}

func TestCached(t *testing.T) {
	for step, want := range map[string]bool{
		"uses: actions/setup-node@v7":                                       false,
		"{uses: actions/setup-node@v7, with: {cache: npm}}":                 true,
		"{uses: actions/setup-node@v7, with: {cache: ''}}":                  false,
		"uses: actions/setup-go@v6":                                         true,
		"{uses: actions/setup-go@v6, with: {cache: false}}":                 false,
		"uses: astral-sh/setup-uv@v7":                                       true,
		"{uses: astral-sh/setup-uv@v7, with: {enable-cache: false}}":        false,
		"uses: pnpm/action-setup@v5":                                        false,
		"{uses: pnpm/action-setup@v5, with: {cache: true}}":                 true,
		"uses: ruby/setup-ruby@v1":                                          false,
		"{uses: ruby/setup-ruby@v1, with: {bundler-cache: true}}":           true,
		"uses: gradle/actions/setup-gradle@v5":                              true,
		"uses: actions/cache@v5":                                            true,
		"uses: Swatinem/rust-cache@v2":                                      true,
		"{uses: docker/build-push-action@v7, with: {cache-from: type=gha}}": true,
		"uses: docker/build-push-action@v7":                                 false,
		"uses: ./.github/actions/setup":                                     true, // it may well
		"uses: acme/setup-everything@v1":                                    true,
		"uses: actions/checkout@v7":                                         false,
		"run: npm ci":                                                       false,
	} {
		w, err := workflow.Parse("ci.yml", []byte("on: pull_request\njobs:\n  a:\n    runs-on: x\n    steps:\n      - "+step+"\n"), nil)
		if err != nil {
			t.Fatal(step, err)
		}
		if got := cached(&w.Jobs[0]); got != want {
			t.Errorf("%s: %v", step, got)
		}
	}
	for step, want := range map[string]string{"{uses: actions/setup-node@v7}": "no-cache", "{uses: actions/setup-node@v7, with: {cache: npm}}": "long-step"} {
		w := world{yaml: "name: CI\non: pull_request\njobs:\n  test:\n    runs-on: x\n    steps: [" + step + ", {run: npm ci}, {run: npm test}]\n", pushes: 60, step: usual(map[string]float64{"Run npm ci": 90, "Run npm test": 40})}
		if f := Rank(w.history(t), prices()).Findings[0]; f.ID != want || f.Step != "Run npm ci" {
			t.Errorf("%s: %+v", step, f)
		}
	}
}

// TestPreparationStaysFirst has steps that prepare or build something for the tests, whatever words they are called by.
// The tests can't start beside them.
func TestPreparationStaysFirst(t *testing.T) {
	for steps, took := range map[string]map[string]float64{
		"{name: Database, run: 'RAILS_ENV=test bin/rails db:setup'}, {name: Specs, run: bundle exec rspec}":           {"Database": 60, "Specs": 120},
		"{name: Services, run: docker compose -f docker-compose.test.yml up -d --wait}, {name: Tests, run: npm test}": {"Services": 60, "Tests": 120},
		"{name: Generate types, run: npx prisma generate}, {name: Typecheck, run: npx tsc --noEmit}":                  {"Generate types": 60, "Typecheck": 60},
		"{name: Build tests, run: cargo test --no-run}, {name: Tests, run: cargo test}":                               {"Build tests": 200, "Tests": 60},
		"{run: npx tsc}, {name: Tests, run: npm test}":                                                                {"Run npx tsc": 60, "Tests": 60}, // it may write what it compiled
		"{name: Build and test, run: 'npm run build && npm test'}, {name: E2E, run: npx playwright test}":             {"Build and test": 100, "E2E": 100},
	} {
		w := world{yaml: "name: CI\non: pull_request\njobs:\n  test:\n    runs-on: x\n    steps: [" + steps + "]\n", pushes: 60, step: usual(took)}
		if f := find(Rank(w.history(t), prices()), "one-by-one"); f != nil {
			t.Errorf("%s: %+v", steps, f)
		}
	}
}

// TestSplittingThatPays doesn't suggest a second machine that would spend its time on getting ready.
func TestSplittingThatPays(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  bench:\n    runs-on: x\n    steps: [{name: Build benchmarks, run: cargo codspeed build}, {name: Run benchmarks, run: cargo codspeed run}]\n"
	for build, want := range map[float64]string{30: "split-tests", 200: "long-step"} {
		rep := Rank(world{yaml: file, pushes: 60, step: usual(map[string]float64{"Build benchmarks": build, "Run benchmarks": 120})}.history(t), prices())
		for _, f := range rep.Findings {
			if f.Step == "Run benchmarks" && (f.ID != want || want == "long-step" && !strings.HasPrefix(f.Fix, "The rest of the job takes longer, 3m")) {
				t.Errorf("after a build of %v s: %+v", build, f)
			}
		}
		if len(rep.Findings) == 0 {
			t.Errorf("after a build of %v s: nothing", build)
		}
	}
}

// TestLimits has two runs in a hundred that reached a limit of an hour.
func TestLimits(t *testing.T) {
	for limit, want := range map[string]bool{"": true, "timeout-minutes: 60": false, "timeout-minutes: '${{ fromJSON(vars.LIMIT) }}'": false} {
		file := "name: CI\non: pull_request\njobs:\n  test:\n    runs-on: x\n    " + limit + "\n    steps: [{run: npm test}]\n"
		h := byHand(t, map[string]string{"ci.yml": file}, 100, func(push int) []*ci.Run {
			if push%50 == 7 {
				return one("cancelled", did("test", "cancelled", 0, 5, 3605, "Run npm test", 3600))
			}
			return one("success", did("test", "success", 0, 5, 300+push%20, "Run npm test", 295+push%20))
		})
		f := find(Rank(h, prices()), "no-timeout")
		if (f != nil) != want || want && !strings.HasPrefix(f.Why[0], "2 runs took up to 1h 00m and had to be stopped; it usually takes 5m") {
			t.Errorf("%q: %+v", limit, f)
		}
	}
}

// TestSupersededPushes cancels nothing on the default branch, where each commit deserves its result.
func TestSupersededPushes(t *testing.T) {
	for branch, want := range map[string]bool{"main": false, "feat/a": true} {
		h := byHand(t, map[string]string{"ci.yml": "name: CI\non: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps: [{run: npm test}]\n"}, 100, func(push int) []*ci.Run {
			r := one("success", did("test", "success", 0, 5, 900, "Run npm test", 895))
			r[0].Event, r[0].Branch = "push", branch
			return r
		})
		for i, r := range h.Runs[1:] {
			h.Next[h.Runs[i].SHA] = r.Created.Add(-175 * 60e9) // five minutes after the one before
		}
		f := find(Rank(h, prices()), "superseded")
		if (f != nil) != want || want && !strings.Contains(f.Patch, "group: ${{ github.workflow }}-${{ github.ref == 'refs/heads/main' && github.run_id || github.ref }}\n") {
			t.Errorf("%s: %+v", branch, f)
		}
	}
}

// TestOwnMacs doesn't take somebody's own machines, which their runner program labels macOS, for GitHub's.
func TestOwnMacs(t *testing.T) {
	for label, want := range map[string]string{"macOS": "Jobs wait for a free `macOS` runner", "macos-26": "Jobs wait for a free macOS machine"} {
		h := byHand(t, map[string]string{"ci.yml": "name: CI\non: pull_request\njobs:\n  test:\n    runs-on: " + label + "\n    steps: [{run: xcodebuild test}]\n"}, 60, func(push int) []*ci.Run {
			wait := 5 + push%4*100
			j := did("test", "success", 0, wait, wait+200, "Run xcodebuild test", 200)
			j.Labels = []string{label}
			return one("success", j)
		})
		if f := find(Rank(h, prices()), "queue"); f == nil || f.Title != want || !strings.Contains(strings.Join(f.Why, " "), "A push starts about 1 job there and uses 4 machine minutes, 100% of it in `test`.") {
			t.Errorf("%s: %+v", label, f)
		}
	}
}

// TestShortJobsInOrder leaves alone the short jobs that come before or after others.
func TestShortJobsInOrder(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  a: {runs-on: ubuntu-latest, steps: [{run: ./a}]}\n  b: {needs: a, runs-on: ubuntu-latest, steps: [{run: ./b}]}\n  c: {needs: test, runs-on: ubuntu-latest, steps: [{run: ./c}]}\n  d: {%sruns-on: ubuntu-latest, steps: [{run: ./d}]}\n  e: {%sruns-on: ubuntu-latest, steps: [{run: ./e}]}\n  f: {%sruns-on: ubuntu-latest, steps: [{run: ./f}]}\n  test: {runs-on: ubuntu-latest, steps: [{run: npm test}]}\n"
	for needs, want := range map[string]bool{"": true, "needs: a, ": false} {
		h := world{yaml: fmt.Sprintf(file, needs, needs, needs), pushes: 60, step: usual(quick)}.history(t)
		if f := find(Rank(h, prices()), "tiny-jobs"); (f != nil) != want || want && !strings.HasPrefix(f.Title, "3 short jobs") {
			t.Errorf("%q: %+v", needs, f)
		}
	}
}
