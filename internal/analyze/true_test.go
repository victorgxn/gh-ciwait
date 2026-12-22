package analyze

import (
	"fmt"
	"strings"
	"testing"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// again adds a second attempt to a run.
func again(result string, first, second []ci.Job) []*ci.Run {
	for i := range second {
		second[i].Attempt = 2
	}
	r := one(result, append(first, second...)...)
	r[0].Attempt = 2
	return r
}

// A skipped matrix job reports one check, "api", and never "api (1.25)": the rule would wait for ever.
func TestIfOnRequiredMatrix(t *testing.T) {
	yaml := strings.Replace(split, "  api:\n", "  api:\n    strategy: {matrix: {go: ['1.25', '1.26']}}\n", 1)
	w := world{yaml: yaml, pushes: 100, step: usual(parts), legs: map[string][]string{"api": {"api (1.25)", "api (1.26)"}}}
	h := w.history(t)
	changing(h, func(push int) []string {
		return [][]string{{"web/src/app.tsx"}, {"web/src/app.tsx", "api/main.go"}}[push%2]
	})
	h.Required = []string{"api (1.25)", "api (1.26)", "web"}
	f := find(Rank(h, prices()), "other-folder")
	if f == nil {
		t.Fatal("nothing found")
	}
	if !strings.Contains(f.Fix, "matrix") {
		t.Errorf("an `if` on a required matrix job leaves its checks pending: %s", f.Fix)
	}
}

// Skipping a job that calls a workflow reports "api", and not "api / test".
func TestIfOnRequiredCall(t *testing.T) {
	files := map[string]string{
		"ci.yml":  "name: CI\non: pull_request\njobs:\n  api: {uses: ./.github/workflows/api.yml}\n  lint: {runs-on: x, steps: [{run: npx eslint .}]}\n  web: {runs-on: x, steps: [{run: npm test, working-directory: web}]}\n",
		"api.yml": "on: workflow_call\njobs:\n  test: {runs-on: x, steps: [{run: go test ./..., working-directory: api}]}\n"}
	h := byHand(t, files, 100, func(push int) []*ci.Run {
		return one("success", did("api / test", "success", 0, 5, 400, "Run go test ./...", 395), did("lint", "success", 0, 5, 40, "Run npx eslint .", 35), did("web", "success", 0, 5, 100, "Run npm test", 95))
	})
	changing(h, func(push int) []string {
		return [][]string{{"web/src/app.tsx"}, {"web/src/app.tsx", "api/main.go"}}[push%2]
	})
	h.Required = []string{"api / test", "lint", "web"}
	f := find(Rank(h, prices()), "other-folder")
	if f == nil {
		t.Fatal("nothing found")
	}
	if !strings.Contains(f.Fix, "calls") {
		t.Errorf("an `if` on the job that calls it leaves `api / test` pending: %s", f.Fix)
	}
}

// The patch has to stop the pushes that the finding counts.
func TestDocsPatchCoversTheFiles(t *testing.T) {
	yaml, _, _ := strings.Cut(split, "  lint:\n")
	h := world{yaml: yaml, pushes: 100, step: usual(parts)}.history(t)
	changing(h, func(push int) []string {
		return [][]string{{"doc/usage.rst"}, {"api/main.go"}}[min(1, push%4)]
	})
	f := find(Rank(h, prices()), "docs-only")
	if f == nil {
		t.Fatal("nothing found")
	}
	if !strings.Contains(f.Patch, ".rst") && !strings.Contains(f.Patch, "doc/") {
		t.Errorf("%s\n%s", f.Why[0], f.Patch)
	}
}

// A workflow that runs on push has no pull_request to put a filter on: the patch would start it twice.
func TestPatchOfAPushWorkflow(t *testing.T) {
	yaml, _, _ := strings.Cut(strings.Replace(split, "on: pull_request", "on: push", 1), "  lint:\n")
	h := world{yaml: yaml, pushes: 100, step: usual(parts)}.history(t)
	for _, r := range h.Runs {
		r.Event = "push"
	}
	changing(h, func(push int) []string {
		return [][]string{{"README.md"}, {"api/main.go"}}[min(1, push%4)]
	})
	f := find(Rank(h, prices()), "docs-only")
	if f == nil {
		t.Fatal("nothing found")
	}
	if strings.Contains(f.Patch, "pull_request") {
		t.Errorf("the workflow runs on push:\n%s", f.Patch)
	}
}

// "Detect package manager" and "Test affected projects" don't tell the other jobs which files changed.
func TestAsker(t *testing.T) {
	for name, steps := range map[string]string{
		"build": "{name: Detect package manager, run: ./pm}, {run: npm run build}",
		"tests": "{name: Test affected projects, run: npx nx affected -t test}",
	} {
		w, err := workflow.Parse("ci.yml", []byte("on: pull_request\njobs:\n  "+name+": {runs-on: x, steps: ["+steps+"]}\n  last: {needs: "+name+", runs-on: x, steps: [{run: ./last}]}\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := asker(w); got != "" {
			t.Errorf("%s: %q is said to find out what changed", steps, got)
		}
	}
}

// Tests that run after a failed lint, thanks to `if: !cancelled()`, and fail too, are a failure of their own.
func TestSecondFailureIsNoEcho(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  lint: {runs-on: x, steps: [{run: npm run lint}]}\n  test: {needs: lint, if: '!cancelled()', runs-on: x, steps: [{run: npm test}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 60, func(push int) []*ci.Run {
		end := "success"
		if push%3 == 0 {
			end = "failure"
		}
		return one(end, did("lint", end, 0, 5, 60, "Run npm run lint", 55), did("test", end, 61, 65, 260, "Run npm test", 195))
	})
	if f := find(Rank(h, prices()), "red-on-lint"); f != nil {
		t.Errorf("the tests failed too: %s: %s", f.Title, f.Why[0])
	}
}

// A flaky build skips the tests, and the job that sums them up fails. Only the build flakes.
func TestGateIsNotFlaky(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  build: {runs-on: x, steps: [{run: npm run build}]}\n  test: {needs: build, runs-on: x, steps: [{run: npm test}]}\n  ok: {needs: [test], if: always(), runs-on: x, steps: [{run: ./gate}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 60, func(push int) []*ci.Run {
		good := []ci.Job{did("build", "success", 0, 5, 100, "Run npm run build", 95), did("test", "success", 101, 105, 200, "Run npm test", 95), did("ok", "success", 201, 205, 210, "Run ./gate", 5)}
		if push%10 != 3 {
			return one("success", good...)
		}
		return again("success", []ci.Job{did("build", "failure", 0, 5, 100, "Run npm run build", 95), did("test", "skipped", 101, 101, 101), did("ok", "failure", 102, 105, 110, "Run ./gate", 5)}, good)
	})
	for _, f := range Rank(h, prices()).Findings {
		if f.ID == "flaky" && f.Job != "build" {
			t.Errorf("%s: %q", f.Title, f.Why)
		}
	}
}

// Something merged broke the tests. In one of those pull requests lint flaked, and passed when it ran again.
func TestMendLooksAtTheJobThatBroke(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: npm test}]}\n  lint: {runs-on: x, steps: [{run: npm run lint}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 100, func(push int) []*ci.Run {
		jobs := func(test, lint string) []ci.Job {
			return []ci.Job{did("test", test, 0, 5, 200, "Run npm test", 195), did("lint", lint, 0, 5, 60, "Run npm run lint", 55)}
		}
		switch {
		case push == 44:
			return again("failure", jobs("failure", "failure"), jobs("failure", "success"))
		case push >= 40 && push < 48:
			return one("failure", jobs("failure", "success")...)
		}
		return one("success", jobs("success", "success")...)
	})
	f := find(Rank(h, prices()), "broken-for-all")
	if f == nil {
		t.Fatal("nothing found")
	}
	if strings.Contains(f.Fix, "the cause was a download or a service") {
		t.Errorf("`test` never passed: %s", f.Fix)
	}
}

// The scan that GitHub runs by itself may be the first run of a push. Its branch is refs/pull/N/head.
func TestBotBehindAScan(t *testing.T) {
	const scanner = "dynamic/github-code-scanning/codeql"
	for _, scan := range []bool{false, true} {
		h := byHand(t, map[string]string{"ci.yml": plain}, 100, func(push int) []*ci.Run {
			end, branch := "success", fmt.Sprint("feat/", push)
			if push >= 40 && push < 48 {
				end, branch = "failure", fmt.Sprint("dependabot/npm_and_yarn/x-", push)
			}
			tests := &ci.Run{Conclusion: end, Branch: branch, Jobs: []ci.Job{did("test", end, 0, 5, 200, "Run npm test", 195)}}
			if !scan {
				return []*ci.Run{tests}
			}
			return []*ci.Run{{Path: "codeql", Event: workflow.Dynamic, Branch: fmt.Sprintf("refs/pull/%d/head", push), Jobs: []ci.Job{did("Analyze (go)", "success", 0, 5, 60, "Perform CodeQL Analysis", 55)}}, tests}
		})
		for _, r := range h.Runs {
			if strings.HasSuffix(r.Path, "/codeql") {
				r.Path = scanner
			}
		}
		h.Workflows[scanner] = workflow.Scanner(scanner, "CodeQL")
		if f := find(Rank(h, prices()), "broken-for-all"); f != nil {
			t.Errorf("scan %v: only dependabot's pull requests failed: %s: %q", scan, f.Title, f.Why)
		}
	}
}

// One job waited ten hours for somebody to approve its environment. No machine was short that day.
func TestApprovalIsNoBurst(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test: {runs-on: ubuntu-latest, steps: [{run: npm test}]}\n  preview: {environment: preview, runs-on: ubuntu-latest, steps: [{run: ./preview}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 100, func(push int) []*ci.Run {
		wait, approve := 5, 5
		if push%5 == 0 {
			wait = 300
		}
		if push == 50 {
			approve = 36000
		}
		return one("success", did("test", "success", 0, wait, wait+300, "Run npm test", 300), did("preview", "success", 0, approve, approve+20, "Run ./preview", 20))
	})
	if rep := Rank(h, prices()); len(rep.Bursts) > 0 {
		t.Errorf("%+v", rep.Bursts)
	}
}

// pytest has no --shard, whatever browser it drives.
func TestShardHow(t *testing.T) {
	for _, text := range []string{"Run Playwright tests\n\npytest tests/e2e", "\n\npytest tests/playwright"} {
		if got := shardHow(text); !strings.Contains(got, "pytest-split") {
			t.Errorf("%q: %s", text, got)
		}
	}
}

// The end-to-end tests failed as well, and passed when they ran again.
func TestNothingElseFailed(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  test: {runs-on: x, steps: [{run: npm test}]}\n  e2e: {runs-on: x, steps: [{run: npm run e2e}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 60, func(push int) []*ci.Run {
		good := []ci.Job{did("test", "success", 0, 5, 200, "Run npm test", 195), did("e2e", "success", 0, 5, 200, "Run npm run e2e", 195)}
		if push%15 != 3 {
			return one("success", good...)
		}
		return again("success", []ci.Job{did("test", "failure", 0, 5, 20, "Set up job", 15), did("e2e", "failure", 0, 5, 200, "Run npm run e2e", 195)}, good)
	})
	if f := find(Rank(h, prices()), "lost-machine"); f != nil && strings.Contains(f.Why[0], "nothing else failed") {
		t.Errorf("`e2e` failed in all of them: %s", f.Why[0])
	}
}

// Pull requests from the main branch of forks are no pushes to the default branch.
func TestForksMain(t *testing.T) {
	h := byHand(t, map[string]string{"ci.yml": plain}, 100, func(push int) []*ci.Run {
		end := "success"
		if push >= 40 && push < 48 {
			end = "failure"
		}
		return []*ci.Run{{Conclusion: end, Branch: "main", Event: "pull_request", Jobs: []ci.Job{did("test", end, 0, 5, 200, "Run npm test", 195)}}}
	})
	for i, r := range h.Runs {
		r.HeadRepo.FullName = "someone" + string(rune('A'+i%26)) + string(rune('a'+i/26)) + "/shop"
	}
	f := find(Rank(h, prices()), "broken-for-all")
	if f == nil || !strings.Contains(f.Why[0], "8 of 8 pull requests") {
		t.Errorf("%+v", f)
	}
}

// Nothing about a build that flakes is mended by a test runner.
func TestFlakyBuild(t *testing.T) {
	const file = "name: CI\non: pull_request\njobs:\n  image: {runs-on: x, steps: [{run: docker build .}]}\n"
	h := byHand(t, map[string]string{"ci.yml": file}, 60, func(push int) []*ci.Run {
		good := []ci.Job{did("image", "success", 0, 5, 100, "Run docker build .", 95)}
		if push%10 != 3 {
			return one("success", good...)
		}
		return again("success", []ci.Job{did("image", "failure", 0, 5, 100, "Run docker build .", 95)}, good)
	})
	if f := find(Rank(h, prices()), "flaky"); f == nil || strings.Contains(f.Fix, "test runner") {
		t.Errorf("%+v", f)
	}
}

// TestPathsAlready has a workflow with a paths filter, next to which GitHub takes no paths-ignore.
func TestPathsAlready(t *testing.T) {
	yaml, _, _ := strings.Cut(strings.Replace(split, "on: pull_request", "on: {pull_request: {paths: ['**']}}", 1), "  lint:\n")
	h := world{yaml: yaml, pushes: 100, step: usual(parts)}.history(t)
	changing(h, func(push int) []string {
		return [][]string{{"README.md"}, {"api/main.go"}}[min(1, push%4)]
	})
	if f := find(Rank(h, prices()), "docs-only"); f == nil || f.Patch != "" || !strings.Contains(f.Fix, "add `'!**.md'` and `'!docs/**'` at its end") {
		t.Errorf("%+v", f)
	}
}
