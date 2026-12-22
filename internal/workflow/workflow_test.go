package workflow

import (
	"slices"
	"testing"
)

const main = `
name: CI
on:
  push:
    branches: [main, 'release/*', '!release/old']
  pull_request:
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true
jobs:
  changes:
    runs-on: ubuntu-latest
    outputs:
      code: ${{ steps.f.outputs.code }}
    steps:
      - uses: actions/checkout@v7
      - id: f
        uses: dorny/paths-filter@v3
  lint:
    runs-on: ubuntu-latest
    timeout-minutes: 10
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789 # v7
      - run: npm ci
      - run: npm run lint
  test:
    name: Test ${{ matrix.os }} (${{ matrix.shard }})
    needs: [changes, lint]
    if: needs.changes.outputs.code == 'true'
    strategy:
      matrix:
        os: [ubuntu-latest, macos-latest]
        shard: [1, 2]
    runs-on: ${{ matrix.os }}
    steps:
      - uses: actions/checkout@v7
      - name: Install dependencies
        run: |
          corepack enable
          pnpm install --frozen-lockfile
      - name: Post results of the unit tests
        run: ./scripts/post.sh
      - run: pnpm test
  unit:
    strategy:
      matrix:
        node: [20, 22]
    runs-on: ubuntu-latest
    steps:
      - run: npm test
  shared:
    needs: lint
    uses: ./.github/workflows/shared.yml
  remote:
    uses: acme/ci/.github/workflows/scan.yml@v1
  done:
    needs: [test, shared]
    if: always()
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ needs.test.result }}
`

const shared = `
on: workflow_call
jobs:
  build:
    name: Build it
    runs-on: ubuntu-latest
    steps:
      - run: make build
      - uses: actions/upload-artifact@v5
  e2e:
    needs: build
    environment: staging
    runs-on: ubuntu-latest
    steps:
      - uses: actions/download-artifact@v5
      - run: npx playwright test
`

func parse(t *testing.T) *Workflow {
	t.Helper()
	w, err := Parse(".github/workflows/ci.yml", []byte(main), func(uses string) ([]byte, bool) {
		return []byte(shared), uses == "./.github/workflows/shared.yml"
	})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestJobsAreFoundByTheNameGitHubShows(t *testing.T) {
	w := parse(t)
	for shown, id := range map[string]string{
		"lint": "lint", "Test macos-latest (2)": "test", "unit (20)": "unit", "shared / Build it": "shared/build",
		"shared / e2e": "shared/e2e", "remote / anything / here": "remote", "done": "done",
	} {
		if j := w.Job(shown); j == nil || j.ID != id {
			t.Errorf("%q: got %+v, want %s", shown, j, id)
		}
	}
	if j := w.Job("something else"); j != nil {
		t.Errorf("an unknown job matched %s", j.ID)
	}
}

func TestNeeds(t *testing.T) {
	w := parse(t)
	for shown, want := range map[string][]string{
		"Test ubuntu-latest (1)": {"changes", "lint"},
		"shared / Build it":      {"lint"},         // the caller's needs
		"shared / e2e":           {"shared/build"}, // its own
		"done":                   {"test", "shared/build", "shared/e2e"},
	} {
		got := slices.Clone(w.Job(shown).Needs)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s needs %v, want %v", shown, got, want)
		}
	}
	test := w.Job("Test ubuntu-latest (1)")
	if !test.Reads["changes"] || test.Reads["lint"] {
		t.Errorf("test reads changes' output and nothing of lint's: %v", test.Reads)
	}
	if e := w.Job("shared / e2e"); !e.Gated || !e.Artifacts.Down || e.File != ".github/workflows/shared.yml" {
		t.Errorf("e2e: %+v", e)
	}
	if l := w.Job("lint"); !l.Limited || l.Line != 19 || l.Gated {
		t.Errorf("lint: timeout %v, line %d", l.Limited, l.Line)
	}
	if !w.Job("remote / x").Unread {
		t.Error("a workflow that can't be read must say so")
	}
}

func TestSteps(t *testing.T) {
	w := parse(t)
	test, lint := w.Job("Test ubuntu-latest (1)"), w.Job("lint")
	for _, c := range []struct {
		job   *Job
		shown string
		kind  Kind
		def   bool
	}{
		{test, "Install dependencies", Setup, true},
		{test, "Post results of the unit tests", Work, true}, // the repository's own step, not clean-up
		{test, "Run pnpm test", Test, true},
		{test, "Post Run actions/checkout@v7", Post, true},
		{test, "Set up job", Setup, false},
		{test, "Complete job", Post, false},
		{lint, "Run actions/checkout@ffffffffffffffffffffffffffffffffffffffff", Setup, true}, // an older pin
		{lint, "Run npm ci", Setup, true},
		{lint, "Run npm run lint", Lint, true},
		{nil, "Run yarn install --immutable", Setup, false},
	} {
		def, kind := c.job.Step(c.shown)
		if kind != c.kind || (def != nil) != c.def {
			t.Errorf("%q: %v (defined: %v), want %v (%v)", c.shown, kind, def != nil, c.kind, c.def)
		}
	}
	if a, b := StepKey("Post Run actions/cache@v4"), StepKey("Post Run actions/cache@0123abc"); a != b || a != "Post Run actions/cache" {
		t.Errorf("an action's version changes its key: %q %q", a, b)
	}
}

func TestTriggers(t *testing.T) {
	w := parse(t)
	if !w.Events["pull_request"] || !w.Concurrency || !w.CancelInProgress || w.PushLine != 4 {
		t.Errorf("events %v, concurrency %v %v, push at line %d", w.Events, w.Concurrency, w.CancelInProgress, w.PushLine)
	}
	for branch, want := range map[string]bool{"main": true, "release/1": true, "release/old": false, "release/a/b": false, "feat/x": false} {
		if got := w.Push(branch); got != want {
			t.Errorf("push to %s: %v, want %v", branch, got, want)
		}
	}
	const job = "\njobs:\n  a:\n    runs-on: x\n    steps: [{run: make}]\n"
	for _, c := range []struct {
		on       string
		pr, push bool
	}{
		{"on: [push, pull_request]", true, true},
		{"on: {pull_request: {types: [closed]}}", false, false},
		{"on: {pull_request: {types: [opened, synchronize]}}", true, false},
		{"on: {pull_request_target: {types: [labeled]}, push: {tags: ['v*']}}", false, false},
		{"on: {push: {branches-ignore: ['feat/**']}}", false, false},
		{"on: {push: {branches: ['feat/**', 'v[0-9]+']}}", false, true},
		{"on: workflow_dispatch", false, false},
	} {
		w, err := Parse("x.yml", []byte(c.on+job), nil)
		if err != nil {
			t.Fatal(c.on, err)
		}
		if pr := w.Events["pull_request"] || w.Events["pull_request_target"]; pr != c.pr || w.Push("feat/a/b") != c.push {
			t.Errorf("%s: pull request %v, push to feat/a/b %v; want %v, %v", c.on, pr, w.Push("feat/a/b"), c.pr, c.push)
		}
	}
	w, _ = Parse("x.yml", []byte("on: {push: {branches: ['v[0-9]+']}}"+job), nil)
	if !w.Push("v12") || w.Push("vx") {
		t.Error("v[0-9]+ matches v12 and not vx")
	}
}

func TestKinds(t *testing.T) {
	for shown, want := range map[string]Kind{
		"Run npm ci": Setup, "Run npm install": Setup, "Run yarn": Setup, "Run yarn --immutable": Setup, "Run pnpm i": Setup,
		"Run pnpm --filter web install": Setup, "Run bun i": Setup, "Run uv sync --all-extras": Setup, "Run poetry install": Setup,
		"Run cargo fetch": Setup, "Run sudo apt-get update": Setup, "Run corepack enable": Setup, "Run go mod download": Setup,
		"Run pip install -r requirements.txt": Setup, "Run bundle install --jobs 4": Setup, "Run composer install": Setup,
		"Run npx playwright install --with-deps": Setup, "Bootstrap": Setup, "Set up Python 3.12": Setup, "Restore cache": Setup,
		"Run pnpm/action-setup@v4": Setup, "Run actions/cache/restore@v4": Setup, "Run Swatinem/rust-cache@v2": Setup,
		"Run docker/login-action@v3": Setup, "Run ./.github/actions/setup@abc": Setup,
		"Install and run e2e tests": Test, "Test cache eviction": Test, "Run test:restore": Test, "Run login e2e tests": Test,
		"Run go test ./...": Test, "Run pytest -n auto": Test, "Run yarn test": Test, "Run npm ci && npm test": Test,
		"Run cypress-io/github-action@v6": Test, "Run cargo nextest run": Test,
		"Run npm run lint": Lint, "Typecheck": Lint, "Run cargo clippy --all": Lint, "Check formatting": Lint, "Run ruff check .": Lint,
		"Run golangci/golangci-lint-action@v8": Lint, "Run pnpm tsc --noEmit": Lint,
		"Build": Build, "Run make build": Build, "Run docker/build-push-action@v6": Build, "Run cargo build --release": Build,
		"Upload test results": Work, "Run actions/upload-artifact@v5": Work, "Run codecov/codecov-action@v5": Work, "Run ./deploy.sh": Work,
		"Generate coverage reports": Work, "Generate types": Build, "Run npx prisma generate": Build,
		"Post Run actions/checkout@v7": Post, "Download and verify release": Setup,
		// Names from public repositories. What a step makes or gets ready for the tests isn't a test.
		"Test build": Test, "Build and Test": Test, "Run Rate Limiter Load Tests": Test, "🚀 Run Playwright tests against local studio build": Test,
		"agent setup tests": Test, "Install and test": Test, "Smoke / Query people": Test, "Server / Run Tests (shard 1/4)": Test, "Fuzz": Test,
		"Pre-pull Test Container Images": Setup, "Create the test database": Setup, "Server / Create Test DB": Setup, "Server / Reset Test DB in background": Setup,
		"Load database schema": Setup, "Seed test data": Setup, "Create test users": Setup, "Test setup": Setup, "Load Tests": Test, "🐳 Pre-pull testcontainer images": Setup,
		"Build benchmarks": Build, "Build tests": Build, "🏗️ Build test dependencies": Build, "Generate DB test matrix": Build, "Build client test dependencies": Build,
		"Build icons for package tests": Build, "Compile integration tests": Build, "Build ESLint plugin": Build, "Build test image": Build,
		"Run cargo test --no-run": Build, "Run docker build -t app-test .": Build, "Run docker build --target test .": Test, "Run pnpm build --filter e2e": Build,
		"Run RAILS_ENV=test bin/rails db:setup": Setup, "Run bin/rails db:test:prepare": Setup, "Run php artisan migrate --env=testing": Setup, "Run pnpm db:push --env test": Setup,
		"Run docker compose -f docker-compose.test.yml up -d": Setup, "Run docker compose -f test.yml up --exit-code-from app": Test, "Run docker compose exec app npm test": Test,
		"Run npm run test:setup": Setup, "Run make test-deps": Setup, "Run npm run test:build": Test, "Run npm run build:test": Build, "Run pnpm generate:types": Build,
		"Run npx tsc": Build, "Run pnpm tsc --build": Build, "Run npx tsc --noEmit": Lint, "Run cargo check": Lint, "Run cargo hack check --feature-powerset": Lint,
		"Run npx nx run-many --target=lint": Lint, "Run npx nx run-many --target=build --projects=ui-test": Build, "Run npx turbo run build --filter=web^...": Build,
		"English locale lint (core)": Lint, "Run zizmorcore/zizmor-action@v0.9.2": Lint, "Run github/codeql-action/init@v4": Setup, "Run github/codeql-action/autobuild@v4": Build, "Run github/codeql-action/analyze@v4": Lint,
		"Resolve the smoked image": Work, "Fail if tests failed": Work, "Compute test shards": Work, "Find changed tests": Work, "Create an issue for the failed fuzz run": Work, "Record build start": Work,
	} {
		if got := KindOf(shown); got != want {
			t.Errorf("%q is %v, want %v", shown, got, want)
		}
	}
	for _, c := range []struct {
		name, uses, run string
		want            Kind
		makes           bool
	}{
		{"Database", "", "RAILS_ENV=test bin/rails db:setup", Setup, false},
		{"DB", "", "NODE_ENV=test npx prisma migrate deploy", Setup, false},
		{"English locale lint", "", "bundle exec ruby script/i18n_lint.rb", Lint, false},
		{"", "", "bundle exec rspec", Test, false},
		{"Everything", "", "npm run build\nnpm test", Test, true},
		{"Build and test", "", "make", Test, true},
		{"Test package", "", "npm run build", Build, false}, // it only builds, whatever it is called
		{"Test", "", "cargo build && cargo test", Test, true},
		{"Typecheck", "", "npx tsc", Lint, false},
		{"Compile", "", "npx tsc -p tsconfig.build.json", Build, false},
		{"Read the version", "", "version=$(cat v)\ntest -n \"$version\"", Work, false},
		{"Gate", "", "if [ \"${{ needs.e2e-tests.result }}\" != success ]; then\n  exit 1\nfi", Work, false},
		{"Body", "", "cat > body.md <<'EOF'\nnpm test\nEOF\ngh pr create --body-file body.md", Work, false},
		{"Script", "", "python - <<PY\nprint('npm test')\nPY\nnpm run lint", Lint, false},
		{"Save the report", "actions/cache/save@v5", "", Work, false},
		{"Scan", "acme/unknown@v1", "", Work, false},
		{"Compile", "acme/unknown@v1", "", Build, false},
	} {
		if got, makes := classify(c.name, c.uses, c.run); got != c.want || makes != c.makes {
			t.Errorf("%+v is %v (builds too: %v)", c, got, makes)
		}
	}
}

// TestStepsAtTheSameTime reads the keys that make steps overlap.
func TestStepsAtTheSameTime(t *testing.T) {
	const file = `
on: pull_request
x-setup: &setup
  uses: actions/checkout@v7
jobs:
  Checks:
    runs-on: ubuntu-latest
    steps:
      - *setup
      - name: Database
        id: db
        background: true
        run: docker compose up db
      # Both only read.
      - parallel:
          - run: pnpm lint
            env: {CI: 1}

          - name: Types
            run: |
              pnpm tsc

              pnpm tsc -p test
          # The next group is slower.
      - name: Slow ones
        parallel:
          - uses: acme/scan@v2
            with:
              level: 3
              deep: true
      - wait: db
      - wait-all:
      - {name: Stop it, cancel: db}
      - run: pnpm test
  next:
    runs-on: ubuntu-latest
    steps: [{run: make}]
`
	w, err := Parse("ci.yml", []byte(file), nil)
	if err != nil {
		t.Fatal(err)
	}
	j := w.Job("Checks")
	if j == nil {
		t.Fatal("no job")
	}
	type row struct {
		shown            string
		line             int
		kind             Kind
		beside, idle, ok bool
	}
	want := []row{
		{"Run actions/checkout@v7", 9, Setup, false, false, true},
		{"Database", 10, Setup, true, false, true},
		{"Run pnpm lint", 16, Lint, true, false, true},
		{"Types", 19, Lint, true, false, true},
		{Group, 15, Work, false, true, true},
		{"Run acme/scan@v2", 27, Work, true, false, true},
		{"Slow ones", 25, Work, false, true, true},
		{"", 31, Work, false, true, true},
		{"", 32, Work, false, true, true},
		{"Stop it", 33, Work, false, true, true},
		{"Run pnpm test", 34, Test, false, false, true},
	}
	if len(j.Steps) != len(want) {
		t.Fatalf("%d steps, want %d: %+v", len(j.Steps), len(want), j.Steps)
	}
	for i, x := range want {
		s := j.Steps[i]
		if !s.shown.MatchString(x.shown) || s.Line != x.line || s.Kind != x.kind || s.Background != x.beside || s.Idle != x.idle || (s.Source != "") != x.ok || s.Stops != (x.shown == "Stop it") {
			t.Errorf("step %d: %+v, want %+v", i, s, x)
		}
	}
	if got, want := j.Steps[3].Source, "- name: Types\n  run: |\n    pnpm tsc\n\n    pnpm tsc -p test"; got != want {
		t.Errorf("source: %q, want %q", got, want)
	}
	if got, want := j.Steps[2].Source, "- run: pnpm lint\n  env: {CI: 1}"; got != want {
		t.Errorf("source: %q, want %q", got, want)
	}
	if j.Steps[5].With["level"] != "3" || j.Steps[5].With["deep"] != "true" {
		t.Errorf("inputs: %v", j.Steps[5].With)
	}
	if s := j.Steps; s[1].ID != "db" || !slices.Equal(s[7].For, []string{"db"}) || s[8].For != nil || !slices.Equal(s[9].For, []string{"db"}) || !slices.Equal(s[4].For, []string{"line 16", "line 19"}) || s[3].ID != "line 19" {
		t.Errorf("ids: %q %q %q %q %q", s[1].ID, s[4].For, s[7].For, s[8].For, s[9].For)
	}
	if n := w.Job("next"); n == nil || len(n.Steps) != 1 || n.Steps[0].Source != "" {
		t.Errorf("the next job: %+v", n)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(main))
	f.Add([]byte(shared))
	f.Add([]byte("on: push\njobs: {a: {uses: ./x.yml, needs: a, strategy: {matrix: ${{ x }}}}}"))
	f.Fuzz(func(t *testing.T, src []byte) {
		w, err := Parse("f.yml", src, func(string) ([]byte, bool) { return src, true })
		if err != nil {
			return
		}
		w.Push("main")
		for i := range w.Jobs {
			w.Jobs[i].Step("Post Run x/y@v1")
		}
		w.Job("a / b (c)")
	})
}
