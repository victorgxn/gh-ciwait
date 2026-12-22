package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/githubtest"
)

// TestMain keeps the credentials and settings of whoever runs the tests out of them.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gh-ciwait")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_HOST", "GH_REPO"} {
		_ = os.Unsetenv(name)
	}
	_ = os.Setenv("GH_CONFIG_DIR", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// start returns a program that talks to a small GitHub, some days after its last run.
func start(t *testing.T, s *githubtest.Server) (run func(args ...string) (code int, out, err string), cache string) {
	t.Helper()
	cache = filepath.Join(t.TempDir(), "gh-ciwait")
	rest, gql := s.Start(t)
	last := 0
	for _, r := range s.Runs {
		last = max(last, r.Minute)
	}
	now := func() time.Time { return githubtest.Epoch.Add(time.Duration(last)*time.Minute + time.Hour) }
	return func(args ...string) (int, string, string) {
		var out, err bytes.Buffer
		a := &App{Out: &out, Err: &err, Now: now, CacheDir: func() (string, error) { return cache, nil },
			Client: func(_ string, workers int) (*github.Client, error) {
				return &github.Client{REST: rest, GraphQL: gql, Workers: workers, Now: now}, nil
			}}
		code := a.Run(context.Background(), args)
		return code, out.String(), err.String()
	}, cache
}

func TestRank(t *testing.T) {
	s := &githubtest.Server{Runs: githubtest.Every(90, 120, 0), Jobs: 3}
	run, _ := start(t, s)
	code, out, errs := run("acme/shop")
	if code != 0 || errs != "" {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{"How long a push to acme/shop waits for CI\n100 pushes, ", "Half of the pushes wait over 5m 00s for every job to end", "100 of 100 went green", "Machine time\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q isn't in:\n%s", want, out)
		}
	}
	asked := s.Requests()
	if _, again, _ := run("-R", "acme/shop", "--markdown"); !strings.HasPrefix(again, "## How long") || s.Count("/jobs") != 100 {
		t.Errorf("a second report should come from the cache; %d jobs requests in all:\n%s", s.Count("/jobs"), again)
	}
	if n := s.Requests() - asked; n > 14 {
		t.Errorf("%d requests with everything in the cache", n)
	}
	code, out, _ = run("--json", "acme/shop", "--pushes", "40", "--no-cache") // flags on either side
	var got struct {
		Schema  int
		Command string
		Result  struct{ Pushes, Green int }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Command != "rank" || got.Result.Pushes != 40 || got.Result.Green != 40 {
		t.Errorf("exit %d, %v: %+v", code, err, got)
	}
	if s.Count("/jobs") != 140 {
		t.Error("--no-cache used the cache")
	}
}

func TestCompareAndTrend(t *testing.T) {
	runs := githubtest.Every(90, 120, 0)
	for i := range runs {
		if runs[i].Took = 290 + i*7%20; i >= 60 {
			runs[i].Took -= 120
		}
	}
	merged := githubtest.Epoch.Add(60*90*time.Minute - 10*time.Minute).Format(time.RFC3339)
	s := &githubtest.Server{Runs: runs, Jobs: 2, Pulls: map[int]string{7: `{"title":"Split the tests","merged_at":"` + merged + `"}`, 8: `{"title":"Not yet","merged_at":null}`}}
	run, _ := start(t, s)
	code, out, errs := run("compare", "acme/shop", "--pr", "7")
	if code != 0 || !strings.Contains(out, "Faster by 2m 00s") || !strings.Contains(out, "#7, `Split the tests`, merged on Dec 5") {
		t.Errorf("exit %d: %s\n%s", code, errs, out)
	}
	if code, out, _ = run("compare", "acme/shop", "--at", "2026-12-08T09:00Z"); code != 0 || !strings.Contains(out, "No difference that these pushes can show.") {
		t.Errorf("nothing changed on Dec 8, exit %d:\n%s", code, out)
	}
	if code, out, errs = run("compare", "acme/shop", "--pr", "7", "--job", "nope"); code != 1 || out != "" || !strings.Contains(errs, "no job called \"nope\"") {
		t.Errorf("exit %d: %s %s", code, out, errs)
	}
	for pr, want := range map[string]string{"8": "isn't merged", "9": "has no pull request #9"} {
		if code, _, errs = run("compare", "acme/shop", "--pr", pr); code != 1 || !strings.Contains(errs, want) {
			t.Errorf("--pr %s: exit %d: %s", pr, code, errs)
		}
	}
	code, out, errs = run("trend", "acme/shop")
	if code != 0 || !strings.Contains(out, "The whole wait got 2m 00s faster around Dec 5: 5m 00s before, 3m 00s since.") || !strings.Contains(out, "Faster\n  - `test (0)`: 2m 00s faster") {
		t.Errorf("exit %d: %s\n%s", code, errs, out)
	}
}

// TestOwnPushes has a pull request that made CI four minutes faster. Its own pushes were that fast before the merge, so
// they don't count as what CI was like then.
func TestOwnPushes(t *testing.T) {
	runs := githubtest.Every(90, 80, 0)
	for i := range runs {
		if runs[i].Took, runs[i].Branch = 600+i%7, fmt.Sprint("feat/", i); i >= 40 {
			runs[i].Took -= 240
		} else if i >= 15 && i%4 != 0 {
			runs[i].Took, runs[i].Branch = 360, "faster"
		}
	}
	merged := githubtest.Epoch.Add(40*90*time.Minute - time.Minute).Format(time.RFC3339)
	s := &githubtest.Server{Runs: runs, Jobs: 1, Pulls: map[int]string{7: `{"title":"Cache it","merged_at":"` + merged + `","head":{"ref":"faster","repo":{"full_name":"acme/shop"}}}`}}
	run, _ := start(t, s)
	code, out, errs := run("compare", "acme/shop", "--pr", "7")
	if code != 0 || !strings.Contains(out, "Faster by 4m 00s") || !strings.Contains(out, "before  21 pushes  10m 03s") {
		t.Errorf("exit %d: %s%s", code, errs, out)
	}
}

// TestSameNames has two workflows whose jobs go by the same name. `trend` tells them apart, and `compare` takes the
// name it gives.
func TestSameNames(t *testing.T) {
	file := func(name string) string {
		return "name: " + name + "\non: pull_request\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps: [{run: make}]\n"
	}
	var runs []githubtest.Run
	for i := range 80 {
		r := githubtest.Run{Workflow: 1, Minute: i * 90, Took: 300 + i%5, Event: "pull_request", SHA: fmt.Sprintf("%040d", i), Branch: fmt.Sprint("feat/", i)}
		runs = append(runs, r)
		if r.Workflow, r.Took = 2, 200+i%5; i >= 40 {
			r.Took = 500 + i%5
		}
		runs = append(runs, r)
	}
	run, _ := start(t, &githubtest.Server{Runs: runs, Jobs: 1, Names: map[int]string{1: "test", 2: "test"}, Files: map[string]string{"ci.yml": file("Web"), "labels.yml": file("API")}})
	if code, out, errs := run("acme/shop"); code != 0 || !strings.Contains(out, "`API / test`  50%") || !strings.Contains(out, "`Web / test`  50%") {
		t.Errorf("exit %d: %s%s", code, errs, out)
	}
	if code, out, errs := run("trend", "acme/shop"); code != 0 || !strings.Contains(out, "`API / test`: 5m 00s slower") || strings.Contains(out, "`Web") {
		t.Errorf("exit %d: %s%s", code, errs, out)
	}
	at := githubtest.Epoch.Add(40*90*time.Minute - time.Minute).Format(time.RFC3339)
	for job, want := range map[string]string{"API / test": "Slower by 5m 00s", "Web / test": "No difference"} {
		if code, out, errs := run("compare", "acme/shop", "--at", at, "--job", job); code != 0 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d: %s%s", job, code, errs, out)
		}
	}
	if code, _, errs := run("compare", "acme/shop", "--at", at, "--job", "nope"); code != 1 || !strings.Contains(errs, "there are: `API / test` and `Web / test`") {
		t.Errorf("exit %d: %s", code, errs)
	}
}

// TestFewRequestsLeft gives no report on a handful of pushes only because the hour's requests are nearly gone.
func TestFewRequestsLeft(t *testing.T) {
	for left, want := range map[int]int{515: 1, 560: 0} {
		run, _ := start(t, &githubtest.Server{Runs: githubtest.Every(90, 60, 0), Jobs: 1, Left: left})
		code, out, errs := run("acme/shop", "--no-cache")
		if code != want || code == 1 && (out != "" || !strings.Contains(errs, "more requests this hour, and your other tools may need them. It resets at ")) || strings.Contains(errs+out, "saved") || strings.Contains(errs+out, "is kept") {
			t.Errorf("%d left: exit %d: %s%s", left, code, errs, out)
		}
	}
	run, _ := start(t, &githubtest.Server{Runs: githubtest.Every(90, 8, 0), Jobs: 1, Left: 560}) // a new repository: that is all there is
	if code, out, errs := run("acme/shop"); code != 0 || !strings.Contains(out, "8 pushes, ") {
		t.Errorf("exit %d: %s%s", code, errs, out)
	}
}

func TestArguments(t *testing.T) {
	run, _ := start(t, &githubtest.Server{Runs: githubtest.Every(90, 10, 0), Jobs: 1})
	for _, c := range []struct {
		args string
		code int
		says string
	}{
		{"--help", 0, "USAGE"}, {"help", 0, "USAGE"}, {"-h", 0, "USAGE"}, {"--version", 0, "gh-ciwait "}, {"version", 0, "gh-ciwait "}, {"trend --help", 0, "USAGE"},
		{"--nope", 2, "no such option: --nope"}, {"--pushes", 2, "flag needs an argument"}, {"--pushes x acme/shop", 2, "invalid value"},
		{"acme/shop acme/other", 2, "one repository at a time"}, {"-R acme/shop acme/other", 2, "one repository at a time"}, {"shop", 2, `"shop" is neither a command (rank, trend, compare, cache) nor OWNER/REPO`},
		{"a/b/c/d", 2, "is not OWNER/REPO"}, {"-R ../../x", 2, "is not OWNER/REPO"}, {"-R ../x", 2, "is not OWNER/REPO"}, {"acme/shop?x=1", 2, "is not OWNER/REPO"}, {"acme/shop --pushes 0", 2, "from 1 to 1000"}, {"acme/shop --pushes 5000", 2, "from 1 to 1000"}, {"acme/shop --workers 99", 2, "from 1 to 30"},
		{"acme/shop --json --markdown", 2, "don't go together"}, {"acme/shop --required a --all-checks", 2, "don't go together"},
		{"acme/shop --pr 3", 2, "--pr only works with `gh ciwait compare`"}, {"acme/shop --clear", 2, "--clear only works with `gh ciwait cache`"},
		{"compare acme/shop", 2, "--pr N or --at WHEN"}, {"compare acme/shop --pr 1 --at 3d", 2, "--pr N or --at WHEN"}, {"compare acme/shop --at 2099-01-01", 2, "has to be in the past"},
		{"acme/shop --since yesterday", 2, "is not a date"}, {"acme/shop --price x", 2, "LABEL=USD"}, {"acme/shop --price x=-1", 2, "LABEL=USD"}, {"acme/shop --price x=NaN", 2, "LABEL=USD"}, {"acme/shop --price x=Inf", 2, "LABEL=USD"},
		{"acme/none", 1, "can't read acme/none"}, {"acme/shop --workflow nope", 1, "no workflow called nope"}, {"acme/shop --event merge_group", 1, "no workflow in acme/shop runs on merge_group"}, {"acme/shop --event schedule", 2, "--event takes one of these: pull_request, "},
		{"acme/shop --since 2h --until x", 2, "no such option: --until"}, {"acme/shop --pushes 5 --since 30d --top 1 --price ubuntu-latest=$0.5", 0, "5 pushes"},
	} {
		code, out, errs := run(strings.Fields(c.args)...)
		if text := out + errs; code != c.code || !strings.Contains(text, c.says) {
			t.Errorf("gh ciwait %s: exit %d, want %d and %q:\n%.400s", c.args, code, c.code, c.says, text)
		}
		if code != 0 && out != "" {
			t.Errorf("gh ciwait %s: a failure wrote to standard output: %s", c.args, out)
		}
		if code == 0 && errs != "" {
			t.Errorf("gh ciwait %s: %s", c.args, errs)
		}
	}
}

// TestWhichRepository reads the folder's git remotes when no repository is named.
func TestWhichRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	run, _ := start(t, &githubtest.Server{Runs: githubtest.Every(90, 10, 0), Jobs: 1})
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "gh auth login") {
		t.Errorf("signed out: exit %d: %s", code, errs)
	}
	t.Setenv("GH_TOKEN", "x")
	if code, _, errs := run(); code != 2 || !strings.Contains(errs, "name one, as in `gh ciwait OWNER/REPO`") {
		t.Errorf("not a clone: exit %d: %s", code, errs)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:someone/shop.git"}, {"remote", "add", "upstream", "https://github.com/acme/shop"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %s", args, out)
		}
	}
	if code, out, errs := run(); code != 0 || !strings.Contains(out, "How long a push to acme/shop waits") {
		t.Errorf("a fork's clone is about the original: exit %d: %s%s", code, errs, out)
	}
}

func TestWhen(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	a := &App{Now: func() time.Time { return now }}
	for s, want := range map[string]time.Time{"12h": now.Add(-12 * time.Hour), "30d": now.AddDate(0, 0, -30), "6w": now.AddDate(0, 0, -42), "2026-11-30T14:00Z": time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC),
		"2026-11-30T14:00:05+01:00": time.Date(2026, 11, 30, 13, 0, 5, 0, time.UTC), "2026-11-30": time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local), "2026-11-30 08:15": time.Date(2026, 11, 30, 8, 15, 0, 0, time.Local)} {
		if got, err := a.when(s); err != nil || !got.Equal(want) {
			t.Errorf("%s is %v, want %v (%v)", s, got, want, err)
		}
	}
	for _, s := range []string{"", "d", "30", "30m", "99999d", "2026-13-01", "30/11/2026"} {
		if got, err := a.when(s); err == nil {
			t.Errorf("%q is %v", s, got)
		}
	}
}

func TestCacheCommand(t *testing.T) {
	run, dir := start(t, &githubtest.Server{Runs: githubtest.Every(90, 30, 0), Jobs: 2})
	if code, out, _ := run("cache"); code != 0 || !strings.Contains(out, dir) || !strings.Contains(out, "0 repositories") {
		t.Errorf("before anything is read, exit %d: %s", code, out)
	}
	if code, _, errs := run("acme/shop"); code != 0 {
		t.Fatal(errs)
	}
	if code, out, _ := run("cache"); code != 0 || !strings.Contains(out, "1 repository, 0.0 MB") {
		t.Errorf("exit %d: %s", code, out)
	}
	// Somebody pointed the cache at a folder with other things in it: those stay.
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := run("cache", "--clear"); code != 0 || !strings.Contains(out, "Deleted") {
		t.Errorf("exit %d: %s%s", code, out, errs)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 1 || left[0] != other {
		t.Errorf("left: %q", left)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run("cache", "--clear"); code != 0 {
		t.Errorf("clearing nothing: exit %d: %s", code, errs)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("an empty cache folder was left behind")
	}
}

func TestStopped(t *testing.T) {
	for args, want := range map[string]string{"acme/shop": "Stopped. What was read is saved, so the same command picks up from there.\n", "acme/shop --no-cache": "Stopped.\n"} {
		ctx, stop := context.WithCancel(context.Background())
		s := &githubtest.Server{Runs: githubtest.Every(90, 40, 0), Jobs: 1}
		s.Fail = func(n int, _ string) (int, map[string]string) {
			if n == 30 {
				stop()
			}
			return 0, nil
		}
		rest, gql := s.Start(t)
		var out, errs bytes.Buffer
		a := &App{Out: &out, Err: &errs, Now: time.Now, CacheDir: func() (string, error) { return t.TempDir(), nil },
			Client: func(string, int) (*github.Client, error) {
				return &github.Client{REST: rest, GraphQL: gql, Workers: 2}, nil
			}}
		if code := a.Run(ctx, strings.Fields(args)); code != 130 || out.Len() > 0 || errs.String() != want {
			t.Errorf("%s: exit %d: %s%s", args, code, out.String(), errs.String())
		}
	}
}

// TestNoFolder goes on without a cache where none can be written.
func TestNoFolder(t *testing.T) {
	s := &githubtest.Server{Runs: githubtest.Every(90, 30, 0), Jobs: 1}
	rest, gql := s.Start(t)
	var out, errs bytes.Buffer
	a := &App{Out: &out, Err: &errs, Now: time.Now, CacheDir: func() (string, error) { return "", fmt.Errorf("$HOME is not defined") },
		Client: func(string, int) (*github.Client, error) {
			return &github.Client{REST: rest, GraphQL: gql, Workers: 4}, nil
		}}
	if code := a.Run(context.Background(), []string{"acme/shop"}); code != 0 || !strings.Contains(errs.String(), "Going without a cache") || !strings.Contains(out.String(), "30 pushes") {
		t.Errorf("exit %d: %s%s", code, errs.String(), out.String())
	}
}
