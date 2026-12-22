package workflow

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestHolds asks which workflow reports a required check, before any of its runs is read.
func TestHolds(t *testing.T) {
	const file = `
name: CI
on: pull_request
jobs:
  lint: {runs-on: x, steps: [{run: make}]}
  unit:
    name: Unit ${{ matrix.name }}
    strategy: {matrix: {name: [linux, mac]}}
    runs-on: x
    steps: [{run: make}]
  named:
    name: ${{ matrix.title }}
    strategy:
      matrix:
        include:
          - title: Browser tests
          - title: "API: tests"
    runs-on: x
    steps: [{run: make}]
  made:
    name: ${{ matrix.name }} on ${{ matrix.os }}
    needs: lint
    strategy: {matrix: "${{ fromJSON(needs.lint.outputs.all) }}"}
    runs-on: x
    steps: [{run: make}]
  call:
    uses: ./.github/workflows/called.yml
`
	const called = "on: workflow_call\njobs:\n  e2e: {runs-on: x, steps: [{run: make}]}\n"
	w, err := Parse("ci.yml", []byte(file), func(string) ([]byte, bool) { return []byte(called), true })
	if err != nil {
		t.Fatal(err)
	}
	any, err := Parse("any.yml", []byte("on: pull_request\njobs:\n  a:\n    name: ${{ matrix.name }}\n    strategy: {matrix: '${{ fromJSON(vars.ALL) }}'}\n    runs-on: x\n    steps: [{run: make}]\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := Parse("scan.yml", []byte("on: pull_request\njobs:\n  analyze:\n    runs-on: x\n    steps: [{uses: github/codeql-action/init@v4}, {uses: github/codeql-action/analyze@v4}]\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	own := Scanner("dynamic/github-code-scanning/codeql", "CodeQL")
	for _, c := range []struct {
		w     *Workflow
		check string
		want  string
	}{
		{w, "lint", "true true"}, {w, "Unit linux", "true true"}, {w, "call / e2e", "true true"}, {w, "Browser tests", "true true"}, {w, "API: tests", "true true"},
		{w, "smoke on mac", "true true"},
		{w, "vercel", "true false"}, {w, "CodeQL", "true false"}, // a job called only by its matrix could have any name
		{any, "vercel", "true false"},
		{scan, "CodeQL", "true true"}, {scan, "analyze", "true true"}, {scan, "vercel", "false false"},
		{own, "CodeQL", "true true"}, {own, "Analyze (go)", "true true"}, {own, "test", "false false"},
	} {
		if holds, sure := c.w.Holds(c.check); fmt.Sprint(holds, sure) != c.want {
			t.Errorf("%s reports %q: %v, sure: %v; want %s", c.w.Path, c.check, holds, sure, c.want)
		}
	}
}

// TestScanner knows GitHub's own workflows by their paths.
func TestScanner(t *testing.T) {
	for path, want := range map[string]bool{"dynamic/github-code-scanning/codeql": true, "dynamic/github-code-quality/codeql": true, "dynamic/dependabot/dependabot-updates": false, "dynamic/pages/pages-build-deployment": false, ".github/workflows/codeql.yml": false} {
		w := Scanner(path, "CodeQL")
		if (w != nil) != want || want && (w.Path != path || !w.Events[Dynamic] || w.Push("main") || w.Job("Analyze (go)") != nil) {
			t.Errorf("%s: %+v", path, w)
		}
	}
}

// TestReads finds every way for a job to use what a needed one made.
func TestReads(t *testing.T) {
	for line, want := range map[string]string{
		"if: needs.build.outputs.ok == 'true'":        "build",
		"if: needs['build-all'].outputs.ok":           "build-all",
		`if: needs [ "build" ].result == 'success'`:   "build",
		"if: needs . Build . result":                  "build",
		"run: echo '${{ toJSON(needs) }}'":            "all",
		"if: contains(needs.*.result, 'failure')":     "all",
		"if: ${{ !contains( needs.*.result, 'x' ) }}": "all",
		"needs: [build]":                              "",
		"run: make # it needs a database":             "",
		"# needs.build.outputs.ok":                    "",
		"run: ./scripts/needs-build":                  "all", // a word like this costs a suggestion, not a wrong one
		"run: make":                                   "",
	} {
		some, all := reads(line)
		got := make([]string, 0, 1)
		for n := range some {
			got = append(got, n)
		}
		if all {
			got = append(got, "all")
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s: reads %q, want %q", line, s, want)
		}
	}
}

func TestWrites(t *testing.T) {
	for permissions, want := range map[string]bool{"": false, "permissions: write-all": true, "permissions: read-all": false, "permissions: {}": false, "permissions: {contents: write}": true, "permissions: {contents: read, packages: write}": true, "permissions: {pull-requests: write, checks: write}": false} {
		w, err := Parse("ci.yml", []byte("on: pull_request\njobs:\n  a:\n    "+permissions+"\n    runs-on: x\n    steps: [{run: make}]\n"), nil)
		if err != nil {
			t.Fatal(permissions, err)
		}
		if got := w.Jobs[0].Writes; got != want {
			t.Errorf("%q: %v", permissions, got)
		}
	}
}

// TestCalls gives the jobs of a called workflow what their caller sets, and says in which file each thing is.
func TestCalls(t *testing.T) {
	const caller = `on: pull_request
jobs:
  build:
    runs-on: x
    outputs: {tag: x}
    steps: [{run: make}]
  ship:
    needs: [build]
    permissions: {packages: write}
    concurrency: ship
    uses: ./.github/workflows/ship.yml
    with: {tag: "${{ needs.build.outputs.tag }}"}
  after:
    needs: ship
    runs-on: x
    timeout-minutes: ${{ fromJSON(vars.LIMIT) }}
    steps: [{run: make}]
`
	const called = "on: workflow_call\njobs:\n  image:\n    runs-on: x\n    steps: [{run: make}]\n  sign:\n    needs: image\n    runs-on: x\n    steps: [{run: make}]\n"
	w, err := Parse(".github/workflows/ci.yml", []byte(caller), func(string) ([]byte, bool) { return []byte(called), true })
	if err != nil {
		t.Fatal(err)
	}
	image, sign, after := w.Job("ship / image"), w.Job("ship / sign"), w.Job("after")
	if !slices.Equal(image.Needs, []string{"build"}) || !image.Reads["build"] || image.NeedsFile != ".github/workflows/ci.yml" || image.NeedsLine != 8 || image.File != ".github/workflows/ship.yml" || !image.Writes || !image.Gated {
		t.Errorf("image: %+v", image)
	}
	if !slices.Equal(sign.Needs, []string{"ship/image"}) || len(sign.Reads) != 0 || sign.NeedsFile != ".github/workflows/ship.yml" || sign.NeedsLine != 7 {
		t.Errorf("sign: %+v", sign)
	}
	if slices.Sort(after.Needs); !slices.Equal(after.Needs, []string{"ship/image", "ship/sign"}) || !after.Limited {
		t.Errorf("after: %+v", after)
	}

	// A caller's matrix runs all of the called workflow once for each value.
	const parts = "on: pull_request\njobs:\n  e2e:\n    strategy:\n      matrix:\n        shard: [1, 2]\n    uses: ./.github/workflows/e2e.yml\n    with: {shard: '${{ matrix.shard }}'}\n"
	for inner, want := range map[string]string{
		"":                                       "true true .github/workflows/ci.yml:5",
		"strategy: {matrix: {os: [linux, mac]}}": "true true .github/workflows/ci.yml:5",
		"strategy: {matrix: {partition: [1, 2]}}":    "true true .github/workflows/e2e.yml:4",
		"strategy: {fail-fast: false}":               "true true .github/workflows/ci.yml:5",
		"strategy: {matrix: '${{ inputs.shards }}'}": "true true .github/workflows/e2e.yml:4",
	} {
		w, err := Parse(".github/workflows/ci.yml", []byte(parts), func(string) ([]byte, bool) {
			return []byte("on: workflow_call\njobs:\n  run:\n    " + inner + "\n    runs-on: x\n    steps: [{run: make}]\n"), true
		})
		if err != nil {
			t.Fatal(err)
		}
		if j := &w.Jobs[0]; fmt.Sprintf("%v %v %s:%d", j.Matrix, j.Sharded, j.MatrixFile, j.MatrixLine) != want {
			t.Errorf("%q: matrix %v, sharded %v, at %s:%d; want %s", inner, j.Matrix, j.Sharded, j.MatrixFile, j.MatrixLine, want)
		}
	}
	w, err = Parse("ci.yml", []byte(strings.Replace(parts, "[1, 2]", "[linux, mac]", 1)), func(string) ([]byte, bool) { return []byte(called), true })
	if j := w.Job("e2e (mac) / sign"); err != nil || j == nil || !j.Matrix {
		t.Errorf("a matrix of systems: %+v, %v", j, err)
	}

	// Two that call each other, and one that calls itself.
	const loop = "on: [pull_request, workflow_call]\njobs:\n  again: {uses: ./.github/workflows/b.yml}\n"
	if w, err = Parse(".github/workflows/a.yml", []byte(loop), func(string) ([]byte, bool) { return []byte(loop), true }); err != nil || len(w.Jobs) != 1 || !w.Jobs[0].Unread {
		t.Errorf("a circle of calls: %+v, %v", w, err)
	}
}

// TestOlder tells the runs of a job from before it got its matrix by their names.
func TestOlder(t *testing.T) {
	w, err := Parse("ci.yml", []byte("on: pull_request\njobs:\n  a:\n    strategy: {matrix: {shard: [1, 2]}}\n    uses: ./b.yml\n  b:\n    name: Unit ${{ matrix.n }}\n    strategy: {matrix: {n: [1, 2]}}\n    runs-on: x\n    steps: [{run: make}]\n  c: {runs-on: x, strategy: {fail-fast: false}, steps: [{run: make}]}\n"),
		func(string) ([]byte, bool) {
			return []byte("on: workflow_call\njobs:\n  in:\n    strategy: {matrix: {os: [x, y]}}\n    runs-on: x\n    steps: [{run: make}]\n"), true
		})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"a (1) / in (x)": false, "a / in (x)": true, "a (1) / in": true, "a / in": true, "Unit 1": false, "c": false} {
		if j := w.Job(name); j == nil || j.Older(name) != want {
			t.Errorf("%q: %+v, want %v", name, j, want)
		}
	}
}

// TestOddFiles reads files that parsers stumble over. None may take the program down.
func TestOddFiles(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  lint:\n    runs-on: x\n    steps: [{run: npm run lint}]\n  test:\n    needs: lint\n    if: needs.lint.outputs.changed\n    runs-on: x\n    steps:\n      - run: npm test\n"
	for name, src := range map[string]string{"Windows": strings.ReplaceAll(file, "\n", "\r\n"), "old Mac": strings.ReplaceAll(file, "\n", "\r"), "odd breaks in a comment": strings.Replace(file, "name", "# a\u2028#b\u2028#c\u0085#d\nname", 1)} {
		w, err := Parse("ci.yml", []byte(src), nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if j := w.Job("test"); j == nil || len(j.Steps) != 1 || j.Steps[0].Kind != Test || !slices.Equal(j.Needs, []string{"lint"}) {
			t.Errorf("%s: %+v", name, j)
		}
	}
	for _, src := range []string{"", "jobs:", "jobs: [", "on: push", "jobs: {a: 1}", "\x00", "jobs:\n -:\n--:\n<<:\n? :'-:", "a: &a [*a]\njobs: *a", "on: push\njobs:\n  a: {runs-on: x, steps: {run: x}}", strings.Repeat("[", 10000)} {
		if w, err := Parse("ci.yml", []byte(src), nil); err == nil && len(w.Jobs) == 0 {
			t.Errorf("%.40q: no jobs and no error", src)
		}
	}
}
