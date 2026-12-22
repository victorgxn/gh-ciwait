package analyze

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// TestSlowLeg has a matrix where Windows takes three times as long and holds every push up.
func TestSlowLeg(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test:\n    strategy: {matrix: {os: [ubuntu-latest, macos-latest, windows-latest]}}\n    runs-on: ${{ matrix.os }}\n    steps: [{uses: actions/checkout@v7}, {name: Compile, run: make}]\n"
	names := []string{"test (ubuntu-latest)", "test (macos-latest)", "test (windows-latest)"}
	took := usual(map[string]float64{"Compile": 60, names[2] + "/Compile": 200})
	is := world{yaml: file, pushes: 100, step: took, legs: map[string][]string{"test": names}, fail: func(push int, job string, attempt int) string {
		switch {
		case attempt > 1:
			return "stop"
		case push%50 == 7 && job == names[2], push%25 == 3:
			return "Compile"
		}
		return ""
	}}
	h := is.history(t)
	f := find(Rank(h, prices()), "slow-leg")
	if f == nil || !strings.HasPrefix(f.Title, "`test (windows-latest)` is much slower") || !f.Strong || !strings.Contains(strings.Join(f.Why, " "), "the only one of the matrix to fail in 2 of 100 pushes") {
		t.Fatalf("%+v", f)
	}
	h.Required = names
	if f = find(Rank(h, prices()), "slow-leg"); f == nil || !strings.Contains(f.Fix, "take it off that list too") {
		t.Errorf("a required check: %+v", f)
	}
	fixed := is
	fixed.legs = map[string][]string{"test": names[:2]}
	was, n := waited(h, start)
	now, m := waited(fixed.history(t), start)
	if promised, real := f.Saves*f.Touches, was/float64(n)-now/float64(m); math.Abs(promised-real) > .05*real {
		t.Errorf("promised %.0f s a push, really %.0f", promised, real)
	}
}

// TestOneBadDay has more than a week of quick starts and 24 hours, midnight included, when a bot pushed so much that no
// machine was to be had. The rest of the report has to be about the other pushes.
func TestOneBadDay(t *testing.T) {
	bot := func(push int) bool { return push >= 80 && push < 96 }
	w := world{yaml: plain, pushes: 150, step: usual(with(quick, "Run npm test", 300.)), wait: func(push int, _ string, luck float64) float64 {
		if bot(push) {
			return 900 * luck
		}
		return 4 * luck
	}, skips: func(push int, job string) bool { return bot(push) && job == "test" }}
	rep := Rank(w.history(t), prices())
	if len(rep.Bursts) != 1 || find(rep, "queue") != nil {
		t.Fatalf("one bad day: %+v, %s", rep.Bursts, titles(rep))
	}
	if b := rep.Bursts[0]; b.From.Sub(start).Round(time.Hour) != 120*time.Hour || b.To.Sub(b.From) < 22*time.Hour || b.To.Sub(b.From) > 24*time.Hour || b.Share < .9 || b.Pushes != 16 || b.Median < 850 {
		t.Errorf("one bad day: %+v", b)
	}
	if f := find(rep, "split-tests"); rep.P90 > 450 || f == nil || f.Touches < 1 || math.Abs(f.Weekly-f.Saves*rep.PerWeek) > 1 {
		t.Errorf("1 in 10 waits %.0f s, %+v", rep.P90, f)
	}
	w.wait = func(push int, _ string, luck float64) float64 { // every fifth push, all along
		if push%5 == 0 {
			return 400 * luck
		}
		return 4 * luck
	}
	rep = Rank(w.history(t), prices())
	if f := find(rep, "queue"); f == nil || rep.Bursts != nil || !strings.Contains(strings.Join(f.Why, " "), "A push starts about 2 jobs there and uses 6 machine minutes") {
		t.Errorf("every day: %+v, %s, %+v", rep.Bursts, titles(rep), f)
	}
	w.labels = []string{"self-hosted", "big"}
	if f := find(Rank(w.history(t), prices()), "queue"); f == nil || !strings.Contains(f.Title, "`self-hosted, big`") || strings.Contains(strings.Join(f.Why, " "), "Free plan") {
		t.Errorf("own machines: %+v", f)
	}
}

func TestFullCache(t *testing.T) {
	w := world{yaml: plain, pushes: 100}
	w.step = func(push int, job, step string, luck float64) float64 {
		if step == "Install dependencies" && w.chance("miss", push) < .3 {
			return 100 * luck
		}
		return usual(quick)(push, job, step, luck)
	}
	h := w.history(t)
	h.CacheBytes = 98 << 30 / 10
	if f := find(Rank(h, prices()), "cache-miss"); f == nil || !strings.Contains(strings.Join(f.Why, " "), "holds 9.8 GB of caches") || !strings.Contains(f.Fix, "Make room") {
		t.Errorf("full: %+v", f)
	}
	h.CacheBytes = 3 << 30
	if f := find(Rank(h, prices()), "cache-miss"); f == nil || strings.Contains(strings.Join(f.Why, " "), "GB") {
		t.Errorf("a third full: %+v", f)
	}
}

func TestPrices(t *testing.T) {
	for labels, want := range map[string]float64{"ubuntu-latest": .006, "ubuntu-24.04": .006, "ubuntu-24.04-arm": .005, "ubuntu-slim": .002, "windows-latest": .010, "windows-2025": .010, "Windows-2022": .010, "windows-11-arm": .010,
		"macos-latest": .062, "macos-15": .062, "macos-15-intel": .062, "macos-latest-large": .077, "macos-15-xlarge": .102, "ubuntu-latest-8-cores": .022, "ubuntu-24.04-16core": .042, "acme-linux-64cpu": .162,
		"windows-latest-8-cores": .042, "ubuntu-24.04-arm-8-cores": .014, "windows-arm64-4-cores": .014, "linux-farm-8-cores": .022, "linux-gpu-4-cores": .052, "big,ubuntu-latest": .006, "own-box": .004} {
		if got, ok := (Prices{Own: map[string]float64{"own-box": .004}}).Minute(strings.Split(labels, ",")); !ok || got != want {
			t.Errorf("%s costs %v (%v), want %v", labels, got, ok, want)
		}
	}
	for _, labels := range []string{"self-hosted", "self-hosted,linux,8-cores", "blacksmith-8vcpu-ubuntu-2404", "depot-ubuntu-24.04-8", "warp-ubuntu-latest-x64-16x", "gpu", "ubuntu-7-cores", "", "8-cores", "linux-gpu", "linux-arm-96-cores"} {
		if got, ok := (Prices{}).Minute(strings.Split(labels, ",")); ok {
			t.Errorf("%q: nobody but its owner knows the price, and it says %v", labels, got)
		}
	}
	if got, ok := (Prices{Public: true}).Minute([]string{"macos-latest"}); !ok || got != 0 {
		t.Error("a standard runner costs a public repository", got)
	}
	if _, ok := (Prices{Public: true}).Minute([]string{"macos-latest-xlarge"}); !ok {
		t.Error("larger runners cost public repositories too")
	}
}

// TestHowPushesEnd builds one push of each kind.
func TestHowPushesEnd(t *testing.T) {
	const file, light, label = ".github/workflows/ci.yml", ".github/workflows/light.yml", ".github/workflows/label.yml"
	parse := func(p, name string) *workflow.Workflow {
		w, err := workflow.Parse(p, []byte("name: "+name+"\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: make test}]}\n  extra: {runs-on: x, steps: [{run: make extra}]}\n  all: {needs: test, runs-on: x, steps: [{run: ./all}]}\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	h := &github.History{Repo: "acme/shop", URL: "https://github.com/acme/shop", DefaultBranch: "main", Workflows: map[string]*workflow.Workflow{file: parse(file, "CI"), light: parse(light, "Light"), label: parse(label, "Label")}}
	job := func(name string, created, from, to int, result string) ci.Job {
		at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
		return ci.Job{Name: name, Attempt: 1, Conclusion: result, Created: at(created), Start: at(from), End: at(to), Runner: "r", Labels: []string{"ubuntu-latest"}}
	}
	id := int64(0)
	run := func(sha, path, result string, after int, jobs ...ci.Job) *ci.Run {
		id++
		r := &ci.Run{ID: id, Path: path, SHA: sha, Branch: "b", Attempt: 1, Status: "completed", Conclusion: result, Created: start.Add(time.Duration(after) * time.Second), Updated: start.Add(time.Duration(after+90) * time.Second), Jobs: jobs, Read: path != light}
		h.Runs = append(h.Runs, r)
		return r
	}
	green := []ci.Job{job("test", 1, 5, 100, "success"), job("extra", 1, 5, 200, "success"), job("all", 101, 105, 110, "success")}
	run("green", file, "success", 0, green...)
	run("light", file, "success", 0, green[:1]...)
	run("light", light, "success", 60) // ends at 150, and nothing else of it is known
	run("red", file, "failure", 0, job("test", 1, 5, 50, "failure"))
	run("cancelled", file, "cancelled", 0, job("test", 1, 5, 50, "cancelled"))
	run("approval", file, "action_required", 0)
	run("queued", file, "success", 0, job("test", 700, 705, 800, "success")) // by a concurrency group
	run("never", file, "failure", 0)
	run("skipped", file, "skipped", 0)
	run("later", file, "success", 0, green[:1]...)
	run("later", label, "failure", 3600, job("test", 3601, 3605, 3700, "failure")) // somebody added a label an hour later
	again := run("rerun", file, "success", 0, job("test", 1, 5, 50, "failure"), job("test", 300, 305, 400, "success"))
	again.Attempt, again.Jobs[1].Attempt = 2, 2
	run("open", file, "success", 0, green...)
	run("tolerated", file, "success", 0, job("test", 1, 5, 100, "success"), job("extra", 1, 5, 120, "failure")) // `continue-on-error`
	run("marred", file, "success", 0, green...)
	run("marred", light, "failure", 0)
	h.Unfinished = []*ci.Run{{ID: 99, Path: light, SHA: "open", Created: start}, {ID: 100, Path: file, SHA: "running", Created: start}}

	ps, unfinished := pushes(h, nil)
	got := map[string]string{}
	for _, p := range ps {
		got[p.SHA] = fmt.Sprintf("%d %.0f", p.State, p.Wait)
	}
	for sha, want := range map[string]string{"green": "0 200", "light": "0 150", "red": "2 50", "cancelled": "1 50", "approval": "4 0", "queued": "4 800", "never": "3 0", "skipped": "0 0", "later": "0 100", "rerun": "2 50", "tolerated": "0 120", "marred": "0 200"} {
		if got[sha] != want {
			t.Errorf("%s: state and wait %q, want %q", sha, got[sha], want)
		}
	}
	if len(ps) != 12 || unfinished != 2 {
		t.Errorf("%d pushes and %d unfinished", len(ps), unfinished)
	}
	if rep := Rank(h, prices()); rep.Green != 4 || rep.Red != 3 || rep.Cancelled != 1 || rep.Blank != 1 || rep.Idle != 1 || rep.Held != 2 {
		t.Errorf("%d green, %d red, %d cancelled, %d never started, %d with nothing to run, %d held", rep.Green, rep.Red, rep.Cancelled, rep.Blank, rep.Idle, rep.Held)
	}

	// Only what the branch requires counts, and only if these workflows run it.
	h.Required = []string{"all", "vercel"}
	ps, _ = pushes(h, waits(h))
	if waits(h) == nil || ps[0].Wait != 110 {
		// "all" ran in 2 of 11 pushes: too few to say that it is what a merge waits for.
		if waits(h) != nil {
			t.Errorf("waits for %v: %v", waits(h), ps[0].Wait)
		}
	}
	h.Runs, h.Unfinished = h.Runs[:1], nil
	ps, _ = pushes(h, waits(h))
	rep := Rank(h, prices())
	if ps[0].Wait != 110 || len(rep.WaitsFor) != 1 || rep.WaitsFor[0] != "all" || !strings.Contains(strings.Join(rep.Notes, " "), "their time isn't seen: `vercel`") {
		t.Errorf("wait %v for %v; %v", ps[0].Wait, rep.WaitsFor, rep.Notes)
	}
}

func TestWords(t *testing.T) {
	for s, want := range map[float64]string{0: "0s", 59.4: "59s", 60: "1m 00s", 3599: "59m 59s", 3600: "1h 00m", 9000: "2h 30m", -75: "1m 15s"} {
		if got := Dur(s); got != want {
			t.Errorf("Dur(%v) = %s, want %s", s, got, want)
		}
	}
	for s, want := range map[float64]string{30: "30s", 600: "10 minutes", 5000: "83 minutes", 9000: "2.5 hours", 90000: "25 hours"} {
		if got := Long(s); got != want {
			t.Errorf("Long(%v) = %s, want %s", s, got, want)
		}
	}
	for s, want := range map[float64]string{0: "0%", .004: "<1%", .126: "13%", .996: "99%", 1: "100%"} {
		if got := Percent(s); got != want {
			t.Errorf("Percent(%v) = %s, want %s", s, got, want)
		}
	}
	for want, names := range map[string][]string{"": nil, "`a`": {"a"}, "`a` and `b'`": {"a", "b`"}, "`a`, `b` and 2 more": {"a", "b", "c", "d"}, "`a`, `b` and `c`": {"a", "b", "c"}} {
		if got := list(names, 2); got != want {
			t.Errorf("list(%q) = %s, want %s", names, got, want)
		}
	}
}

func TestPlainYAML(t *testing.T) {
	for s, want := range map[string]string{"main": "main", "release/2.x": "release/2.x", "1.10": `"1.10"`, "a,b": `"a,b"`} {
		if got := plainYAML(s); got != want {
			t.Errorf("%s: %s", s, got)
		}
	}
}

// TestAdvice checks that the first suggestion fits the step.
func TestAdvice(t *testing.T) {
	v := &view{h: &github.History{URL: "https://github.com/acme/shop", DefaultBranch: "main"}}
	for run, want := range map[string]string{"npx playwright install chromium": "`background: true` on it", "docker build .": "cache-from", "npx turbo run build": "remote cache", "cargo build": "sccache", "npx eslint .": "--cache", "npx vitest": "--shard=${{ matrix.shard }}/2",
		"cargo nextest run": "It takes `--partition slice:", "cargo test": "cargo-nextest", "pytest": "pytest-split", "go test ./...": "go list", "bundle exec rspec": "parallel_tests", "npx cypress run": "SPLIT_INDEX1",
		"mix test": "--partitions 2", "python manage.py test": "half of the apps", "./test": "half of the test files", "sudo apt-get install -y ffmpeg": "runner image", "npm ci": "`cache` option", "./odd": "Look inside it"} {
		w, err := workflow.Parse("x.yml", []byte("on: pull_request\njobs:\n  a:\n    runs-on: x\n    steps:\n      - run: "+run+"\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		def := &w.Jobs[0]
		s := &Step{Key: "Run " + run, Kind: def.Steps[0].Kind, Def: &def.Steps[0]}
		if got := v.advice(s, &group{def: def}); !strings.Contains(got, want) {
			t.Errorf("%s: %s", run, got)
		}
	}
	// It doesn't suggest what the job does already.
	for step, want := range map[string]string{"uses: Swatinem/rust-cache@v2": "It is a cache itself", "uses: actions/cache/restore@v5": "It is a cache itself", "run: cargo build": "workspace's own crates",
		"uses: docker/build-push-action@v7": "at the end of the Dockerfile", "uses: ./.github/actions/sonarqube-scan": "seldom has to end"} {
		w, err := workflow.Parse("x.yml", []byte("on: pull_request\njobs:\n  a:\n    runs-on: x\n    steps:\n      - uses: Swatinem/rust-cache@v2\n      - {uses: docker/bake-action@v7, with: {set: '*.cache-from=type=gha'}}\n      - "+step+"\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		def := &w.Jobs[0]
		s := &Step{Key: step, Kind: def.Steps[2].Kind, Def: &def.Steps[2]}
		if got := v.advice(s, &group{def: def}); !strings.Contains(got, want) {
			t.Errorf("%s, in a job with caches: %s", step, got)
		}
	}
}

// TestSlowSystem runs the checks one after another on two systems. The figures are those of the slow one, which
// decides the wait, and the machines of each system are a queue of their own.
func TestSlowSystem(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test:\n    strategy: {matrix: {os: [ubuntu-latest, macos-latest]}}\n    runs-on: ${{ matrix.os }}\n    steps: [{uses: actions/checkout@v7}, {run: npm run lint}, {run: npm test}]\n"
	mac := "test (macos-latest)"
	w := world{yaml: file, pushes: 100, legs: map[string][]string{"test": {"test (ubuntu-latest)", mac}},
		step: usual(map[string]float64{"Run npm run lint": 20, "Run npm test": 30, mac + "/Run npm run lint": 100, mac + "/Run npm test": 150}),
		wait: func(push int, job string, luck float64) float64 {
			if job == mac && push%4 == 0 {
				return 300 * luck
			}
			return 4 * luck
		}, runner: func(job string) string { return strings.TrimSuffix(strings.TrimPrefix(job, "test ("), ")") }}
	rep := Rank(w.history(t), prices())
	if f := find(rep, "one-by-one"); f == nil || !strings.HasPrefix(f.Why[0], "In `"+mac+"`, `Run npm run lint` and `Run npm test` take 4m") || f.Saves < 90 || f.Saves > 110 {
		t.Errorf("%+v", f)
	}
	if f := find(rep, "queue"); f == nil || f.Title != "Jobs wait for a free macOS machine" || !strings.Contains(strings.Join(f.Why, " "), "at most 5 macOS jobs at once") {
		t.Errorf("%+v, %s", f, titles(rep))
	}
}

// TestTwoQueues has jobs wait for both kinds of GitHub's machines. The titles tell the two apart.
func TestTwoQueues(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test:\n    strategy: {matrix: {os: [%s]}}\n    runs-on: ${{ matrix.os }}\n    steps: [{run: npm test}]\n"
	for systems, want := range map[string]string{"ubuntu-latest": "machine", "ubuntu-latest, macos-latest": "Linux machine", "windows-latest, macos-latest": "Windows machine", "ubuntu-latest, windows-latest, macos-latest": "Linux or Windows machine"} {
		h := byHand(t, map[string]string{"ci.yml": fmt.Sprintf(file, systems)}, 80, func(push int) []*ci.Run {
			var jobs []ci.Job
			for i, s := range strings.Split(systems, ", ") {
				from := 5
				if push%2 == i%2 {
					from = 200 + push
				}
				j := did("test ("+s+")", "success", 0, from, from+300, "Run npm test", 300)
				j.Labels = []string{s}
				jobs = append(jobs, j)
			}
			return one("success", jobs...)
		})
		var got []string
		for _, f := range Rank(h, prices()).Findings {
			if f.ID == "queue" && !strings.Contains(f.Title, "macOS") {
				got = append(got, f.Title)
			}
		}
		if len(got) != 1 || got[0] != "Jobs wait for a free "+want {
			t.Errorf("%s: %q", systems, got)
		}
	}
}
