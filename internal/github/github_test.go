package github

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/githubtest"
)

var t0 = githubtest.Epoch

func start(t *testing.T, f *githubtest.Server) (*Client, *[]time.Duration) {
	t.Helper()
	rest, gql := f.Start(t)
	var mu sync.Mutex
	slept, now := &[]time.Duration{}, time.Now()
	return &Client{REST: rest, GraphQL: gql, Workers: 4,
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		sleep: func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			*slept, now = append(*slept, d), now.Add(d)
			return ctx.Err()
		}}, slept
}

func pushesEvery(n, labelRuns int) []githubtest.Run { return githubtest.Every(10, n, labelRuns) }

func opts() Options {
	return Options{Repo: "acme/shop", Pushes: 60}
}

func TestWindowIsCompleteForEveryWorkflow(t *testing.T) {
	f := &githubtest.Server{Runs: pushesEvery(200, 3)} // 100 label runs reach back 33 pushes; 100 CI runs reach back 100
	c, _ := start(t, f)
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	per := map[string]int{}
	for _, r := range h.Runs {
		per[r.SHA]++
	}
	if len(per) != 60 {
		t.Errorf("%d pushes, want 60", len(per))
	}
	for sha, n := range per {
		if n != 4 {
			t.Errorf("%s has %d of its 4 runs", sha, n)
		}
	}
	if h.Runs[len(h.Runs)-1].SHA != "sha199" || h.Runs[0].SHA != "sha140" {
		t.Errorf("want the newest pushes, oldest first: %s to %s", h.Runs[0].SHA, h.Runs[len(h.Runs)-1].SHA)
	}
	if !slices.Equal(h.Light, []string{".github/workflows/labels.yml"}) || !slices.Equal(h.Unread, []string{".github/workflows/broken.yml"}) {
		t.Errorf("light %v, unread %v", h.Light, h.Unread)
	}
	for _, r := range h.Runs {
		if ciRun := r.Path == ".github/workflows/ci.yml"; r.Read != ciRun || ciRun && len(r.Jobs) != 130 {
			t.Fatalf("run %d of %s: read %v with %d jobs", r.ID, r.Path, r.Read, len(r.Jobs))
		}
	}
	if f.Count("/workflows/3/runs") != 0 {
		t.Error("a workflow that doesn't run on pull requests was listed")
	}
}

// TestBusyRepositoryIsSampled asks for 60 pushes of a repository that gets 100 in an afternoon.
func TestBusyRepositoryIsSampled(t *testing.T) {
	const days, perDay = 14, 200
	var runs []githubtest.Run
	index := map[string]int{}
	for i := range days * perDay {
		sum := sha256.Sum256([]byte(fmt.Sprint(i))) // a commit's name says nothing about when it was made
		sha, minute := fmt.Sprintf("%x", sum[:6]), i*24*60/perDay
		index[sha] = i
		branch := fmt.Sprintf("feat/%d", i/2)
		state := ""
		if i%4 == 0 {
			state = "action_required"
		}
		runs = append(runs, githubtest.Run{Workflow: 1, Minute: minute, Took: 300, Event: "pull_request", SHA: sha, Branch: branch, Conclusion: state},
			githubtest.Run{Workflow: 2, Minute: minute, Took: 5, Event: "pull_request_target", SHA: sha, Branch: branch})
		if i%10 == 1 {
			runs = append(runs, githubtest.Run{Workflow: 1, Minute: minute, Took: 280, Event: "push", SHA: sha, Branch: branch})
		}
	}
	f := &githubtest.Server{Runs: runs}
	c, _ := start(t, f)
	end := t0.Add(days * 24 * time.Hour)
	c.Now = func() time.Time { return end }
	o := opts()
	o.Spread = 7 * 24 * time.Hour
	h, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	// Reading it again takes little: what ran for a commit a day ago is kept, like the jobs.
	kept := o
	if kept.Cache, err = OpenCache(t.TempDir(), "github.com", o.Repo); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kept.Cache.Close() }()
	var asked [2]int64
	for i := range asked {
		before := c.sent.Load()
		again, err := c.Load(context.Background(), kept)
		if err != nil {
			t.Fatal(err)
		}
		asked[i] = c.sent.Load() - before
		if len(again.Runs) != len(h.Runs) || again.PerWeek != h.PerWeek || again.Runs[7].SHA != h.Runs[7].SHA || len(again.Runs[7].Jobs) != len(h.Runs[7].Jobs) || len(again.Pushed) != len(h.Pushed) {
			t.Errorf("round %d differs: %d runs and %d", i, len(again.Runs), len(h.Runs))
		}
	}
	if asked[0] < 150 || asked[1] > 50 {
		t.Errorf("%d requests, and then %d", asked[0], asked[1])
	}
	perSHA, perDayRead := map[string]int{}, map[int]int{}
	for _, r := range h.Runs {
		if perSHA[r.SHA]++; perSHA[r.SHA] == 1 {
			perDayRead[r.Created.YearDay()]++
		}
		if r.Conclusion == "action_required" {
			t.Errorf("%s never began and was picked", r.SHA)
		}
	}
	if !h.Sampled || len(perSHA) < 56 || len(perSHA) > 64 || len(perDayRead) != 7 {
		t.Fatalf("sampled %v: %d pushes over days %v", h.Sampled, len(perSHA), perDayRead)
	}
	for sha, n := range perSHA {
		if n != 2 {
			t.Errorf("%s has %d of its 2 runs", sha, n)
		}
	}
	for day, n := range perDayRead {
		if want := 9; day != end.YearDay() && (n < want-1 || n > want+1) { // today isn't over
			t.Errorf("day %d has %d pushes; they should be even: %v", day, n, perDayRead)
		}
	}
	if h.PerWeek < 1000 || h.PerWeek > 1100 { // three of four began: 150 a day
		t.Errorf("%.0f pushes a week, want 1050", h.PerWeek)
	}
	for sha, r := range h.Pushed {
		if index[sha]%10 != 1 || len(r) != 1 || r[0].Event != "push" {
			t.Errorf("pushed: %s %v", sha, r)
		}
	}
	for _, r := range h.Runs {
		if first := index[r.SHA]%2 == 0; first == h.Next[r.SHA].IsZero() {
			t.Errorf("push %d is the first of two on its Branch: %v, and the next is at %v", index[r.SHA], first, h.Next[r.SHA])
		}
	}
	end = end.Add(5 * time.Minute) // run it again a little later: the same pushes, but for today's
	again, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	changed := 0
	for _, r := range again.Runs {
		if perSHA[r.SHA] == 0 {
			changed++
		}
	}
	if changed > 4 {
		t.Errorf("%d of %d runs belong to other pushes five minutes later", changed, len(again.Runs))
	}

	o.Budget = 30
	if h, err = c.Load(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	perDayRead = map[int]int{}
	for _, r := range h.Runs {
		if r.Path == ".github/workflows/ci.yml" {
			perDayRead[r.Created.YearDay()]++
		}
	}
	if !h.Trimmed || len(perDayRead) != 7 {
		t.Errorf("a sample cut to a budget should still cover the week: %v", perDayRead)
	}

	o.Budget, o.Since = 0, end.Add(-12*24*time.Hour) // asked for a stretch: cover all of it
	if h, err = c.Load(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !h.Sampled || h.To.Sub(h.From) < 11*24*time.Hour {
		t.Errorf("--since 12d covers %v", h.To.Sub(h.From))
	}
}

func TestUnfinishedRunsAreLeftOutNotWaitedFor(t *testing.T) {
	runs := pushesEvery(20, 0)
	runs[3].Status = "queued"
	c, _ := start(t, &githubtest.Server{Runs: runs})
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Unfinished) != 1 || h.Unfinished[0].SHA != "sha003" || len(h.Runs) != 19 {
		t.Errorf("%d unfinished, %d finished", len(h.Unfinished), len(h.Runs))
	}
}

func TestRequiredChecks(t *testing.T) {
	f := &githubtest.Server{Runs: pushesEvery(20, 1), Classic: `"test (1)"`,
		Rules: `{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"test (2)"},{"context":"test (1)"}]}},{"type":"deletion"}`}
	c, _ := start(t, f)
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Required, []string{"test (1)", "test (2)"}) || !slices.Equal(h.Aside, []string{".github/workflows/labels.yml"}) || h.Name(h.Aside[0]) != "Labels" || h.Name("gone.yml") != "gone.yml" {
		t.Errorf("required %v, aside %v", h.Required, h.Aside)
	}
}

func TestPushRunsOfTheSameCommitAreFound(t *testing.T) {
	runs := pushesEvery(12, 0)
	for i := range runs {
		runs[i].Branch = "feat/a"
	}
	runs = append(runs, githubtest.Run{Workflow: 1, Minute: 50, Took: 280, Event: "push", SHA: "sha005", Branch: "feat/a"},
		githubtest.Run{Workflow: 1, Minute: 51, Took: 280, Event: "push", SHA: "elsewhere", Branch: "main"})
	c, _ := start(t, &githubtest.Server{Runs: runs})
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Pushed) != 1 || len(h.Pushed["sha005"]) != 1 {
		t.Errorf("pushed: %v", h.Pushed)
	}
}

func TestSlowDownAndFaultsAreRetried(t *testing.T) {
	f := &githubtest.Server{Runs: pushesEvery(30, 0)}
	hit := map[string]bool{}
	f.Fail = func(n int, path string) (int, map[string]string) {
		if strings.HasSuffix(path, "/jobs") && !hit[path] {
			switch {
			case strings.HasSuffix(path, "/7/jobs"):
				hit[path] = true
				return 429, map[string]string{"Retry-After": "20"}
			case strings.HasSuffix(path, "/9/jobs"):
				hit[path] = true
				return 502, nil
			}
		}
		return 0, nil
	}
	c, slept := start(t, f)
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range h.Runs {
		if !r.Read || len(r.Jobs) != 130 {
			t.Errorf("run %d not read", r.ID)
		}
	}
	if !slices.ContainsFunc(*slept, func(d time.Duration) bool { return d > 19*time.Second && d <= 20*time.Second }) {
		t.Errorf("Retry-After: 20 not honoured: %v", *slept)
	}
}

func TestHourlyLimitStopsAndTheNextRunPicksUp(t *testing.T) {
	dir := t.TempDir()
	cache, err := OpenCache(dir, "github.com", "acme/shop")
	if err != nil {
		t.Fatal(err)
	}
	f := &githubtest.Server{Runs: pushesEvery(40, 0)}
	var lifted atomic.Bool
	f.Fail = func(n int, path string) (int, map[string]string) {
		if !lifted.Load() && n > 40 {
			return 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(time.Now().Add(40 * time.Minute).Unix())}
		}
		return 0, nil
	}
	c, _ := start(t, f)
	o := opts()
	o.Cache = cache
	var limit *LimitError
	if _, err = c.Load(context.Background(), o); !errors.As(err, &limit) || !strings.Contains(err.Error(), "resets at") {
		t.Fatalf("want a limit error, got %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	saved := len(cache.have)
	if saved < 10 {
		t.Fatalf("only %d runs saved before the limit", saved)
	}

	// A crash can cut the last line short; the rest must survive it, and so must what comes after.
	name := filepath.Join(dir, "github.com", "acme__shop", cacheName)
	file, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"run":40,"attempt":1,"jobs":[{"id":`); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	lifted.Store(true)
	for i, want := range []int{40 - saved, 0} {
		if o.Cache, err = OpenCache(dir, "github.com", "acme/shop"); err != nil {
			t.Fatal(err)
		}
		before := f.Count("/jobs?")
		h, err := c.Load(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		if got := (f.Count("/jobs?") - before) / 2; got != want {
			t.Errorf("load %d fetched %d runs, want %d", i+2, got, want)
		}
		if len(h.Runs) != 40 || !h.Runs[39].Read || len(h.Runs[39].Jobs) != 130 {
			t.Errorf("load %d is incomplete", i+2)
		}
		_ = o.Cache.Close()
	}
	if info, _ := os.Stat(name); info.Mode().Perm() != 0o600 && os.PathSeparator == '/' {
		t.Errorf("the cache holds private data and is %v", info.Mode())
	}
}

func TestCacheShrinks(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCache(dir, "github.com", "a/b")
	if err != nil {
		t.Fatal(err)
	}
	for i := range cacheMost + 1 {
		if err := c.put(&ci.Run{ID: int64(i + 1), Attempt: 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Close()
	for range 2 {
		if c, err = OpenCache(dir, "github.com", "a/b"); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.get(&ci.Run{ID: cacheMost + 1, Attempt: 1}); len(c.have) != cacheMost/2 || !ok {
			t.Errorf("%d runs kept, newest kept: %v", len(c.have), ok)
		}
		_ = c.Close()
	}
}

func TestBudgetKeepsTheNewestWholePushes(t *testing.T) {
	c, _ := start(t, &githubtest.Server{Runs: pushesEvery(50, 1)})
	o := opts()
	o.Budget = 15
	h, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	per := map[string]int{}
	for _, r := range h.Runs {
		per[r.SHA]++
	}
	if !h.Trimmed || len(per) != 15 || per["sha049"] != 2 || per["sha035"] != 2 {
		t.Errorf("trimmed %v, %d pushes: %v", h.Trimmed, len(per), per)
	}
}

func TestAllowanceLeavesSomeForOthers(t *testing.T) {
	f := &githubtest.Server{Runs: pushesEvery(60, 0), Left: 540} // 500 are for the account's other tools
	c, _ := start(t, f)
	h, err := c.Load(context.Background(), opts())
	if err == nil {
		t.Errorf("%d pushes read out of 40 requests, two for each: too few for a report", len(h.Runs))
	}
	var limit *LimitError
	if !errors.As(err, &limit) || !strings.Contains(err.Error(), "your other tools may need them") {
		t.Errorf("540 Left: %v", err)
	}

	f = &githubtest.Server{Runs: pushesEvery(60, 0), Left: 570}
	c, _ = start(t, f)
	if h, err = c.Load(context.Background(), opts()); err != nil {
		t.Fatal(err)
	}
	if !h.Trimmed || len(h.Runs) < 20 || len(h.Runs) > 35 || h.Runs[len(h.Runs)-1].SHA != "sha059" {
		t.Errorf("570 Left: %d runs, trimmed %v", len(h.Runs), h.Trimmed)
	}
	for _, r := range h.Runs {
		if !r.Read {
			t.Errorf("run %d wasn't read and is in the history", r.ID)
		}
	}
	if n := f.Requests(); n > 75 {
		t.Errorf("%d requests sent out of the 70 that could be", n)
	}
}

func TestPushesAWeek(t *testing.T) {
	c, _ := start(t, &githubtest.Server{Runs: pushesEvery(60, 1)}) // ten hours of pushes, and twice as many over the week
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	if h.PerWeek != 120 {
		t.Errorf("%v pushes a week, want 120", h.PerWeek)
	}
}

func TestWorkflowsThatOnlyRunOnPush(t *testing.T) {
	runs := pushesEvery(30, 0)
	for i := range runs {
		runs[i].Event = "push"
		if i%3 == 0 {
			runs[i].Branch = "main"
		}
	}
	const file = "name: CI\non: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps: [{run: make test}]\n"
	f := &githubtest.Server{Runs: runs, Files: map[string]string{"ci.yml": file, "labels.yml": strings.Replace(file, "on: push", "on: {push: {branches: [main]}}", 1)}}
	c, _ := start(t, f)
	h, err := c.Load(context.Background(), opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Runs) != 20 || f.Count("/workflows/2/runs") != 0 {
		t.Errorf("%d runs, want the 20 on branches other than main; a workflow only for main was listed %d times", len(h.Runs), f.Count("/workflows/2/runs"))
	}
	o := opts()
	o.Events = []string{"push"}
	if h, err = c.Load(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(h.Runs) != 30 || h.Direct {
		t.Errorf("asked for pushes, main included: %d runs, want 30", len(h.Runs))
	}

	// A team without pull requests waits for what runs on its main branch.
	f = &githubtest.Server{Runs: runs, Files: map[string]string{"ci.yml": strings.Replace(file, "on: push", "on: {push: {branches: [main]}}", 1)}}
	c, _ = start(t, f)
	if h, err = c.Load(context.Background(), opts()); err != nil {
		t.Fatal(err)
	}
	if len(h.Runs) != 30 || !h.Direct {
		t.Errorf("only main has CI: %d runs, direct %v", len(h.Runs), h.Direct)
	}
}

func TestClearCachesLeavesTheRest(t *testing.T) {
	dir := t.TempDir()
	for _, repo := range []string{"a/b", "a/c"} {
		c, err := OpenCache(dir, "github.com", repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.put(&ci.Run{ID: 1, Attempt: 1}, nil); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	mine := filepath.Join(dir, "github.com", "a__c", "mine.jsonl")
	if err := os.WriteFile(mine, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files, size, err := Caches(dir); err != nil || len(files) != 2 || size == 0 {
		t.Errorf("%q, %d bytes, %v", files, size, err)
	}
	if err := ClearCaches(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("a file that isn't a cache was deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "github.com", "a__b")); err == nil {
		t.Error("an empty folder was left behind")
	}
}

// TestWithoutGraphQL reads the workflow files one by one when GraphQL's own allowance is used up.
func TestWithoutGraphQL(t *testing.T) {
	for _, off := range []bool{false, true} {
		f := &githubtest.Server{Runs: pushesEvery(30, 1), Jobs: 1, NoGraph: off}
		c, _ := start(t, f)
		h, err := c.Load(context.Background(), opts())
		if err != nil {
			t.Fatal(err)
		}
		if n := f.Count("/contents/"); len(h.Workflows) != 3 || !slices.Equal(h.Unread, []string{".github/workflows/broken.yml"}) || len(h.Runs) != 60 || (n == 5) != off || n > 5 {
			t.Errorf("GraphQL off: %v: %d workflows, unread %v, %d runs, %d files asked for", off, len(h.Workflows), h.Unread, len(h.Runs), n)
		}
	}
	c, _ := start(t, &githubtest.Server{Files: map[string]string{}, NoGraph: true})
	if _, err := c.Load(context.Background(), opts()); !errors.Is(err, ErrNoRuns) {
		t.Errorf("no workflows at all: %v", err)
	}
}

// TestListingsWithHoles has a GitHub that forgets some runs when it lists them, as its search does now and then: those of
// each second push, or all of an afternoon's. A push without its slower workflow would look as if it had waited less.
func TestListingsWithHoles(t *testing.T) {
	files := map[string]string{"ci.yml": githubtest.CI, "labels.yml": strings.Replace(githubtest.Labels, "pull_request_target: {types: [opened, synchronize, labeled]}", "pull_request", 1)}
	runs := pushesEvery(200, 1)
	for i := range runs {
		runs[i].Event = "pull_request"
	}
	for name, missing := range map[string]func(githubtest.Run) bool{
		"each second": func(r githubtest.Run) bool { return r.Minute%20 == 0 },
		"a stretch":   func(r githubtest.Run) bool { return r.Minute > 1700 },
	} {
		for _, workflow := range []int{1, 2} {
			for _, busy := range []bool{false, true} {
				for _, off := range []bool{false, true} {
					f := &githubtest.Server{Files: files, Runs: runs, Jobs: 1, NoGraph: off, Skips: func(r githubtest.Run) bool { return r.Workflow == workflow && missing(r) }}
					c, _ := start(t, f)
					o := opts()
					if busy {
						o.Spread, o.Until = 30*time.Hour, t0.Add(1999*time.Minute)
					}
					h, err := c.Load(context.Background(), o)
					if err != nil {
						t.Fatal(err)
					}
					of, half := map[string]int{}, 0
					for _, r := range h.Runs {
						of[r.SHA]++
					}
					for _, n := range of {
						if n != 2 {
							half++
						}
					}
					if h.Sampled != busy || len(of) < 25 || (half > 0) != off {
						t.Errorf("%s of workflow %d, busy %v, GraphQL off %v: sampled %v, %d of %d pushes without one of their runs", name, workflow, busy, off, h.Sampled, half, len(of))
					}
				}
			}
		}
	}
}

// TestCachesInOddFolders has a folder whose name would mean something else in a pattern, and one that isn't there.
func TestCachesInOddFolders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "[odd] {a,b}") // no asterisk: Windows takes none in a name
	if files, _, err := Caches(dir); err != nil || len(files) != 0 {
		t.Errorf("nothing there yet: %q, %v", files, err)
	}
	c, err := OpenCache(dir, "ghe.example.com:8443", "A/B")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.put(&ci.Run{ID: 1, Attempt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if files, size, err := Caches(dir); err != nil || size == 0 || len(files) != 1 || files[0] != filepath.Join(dir, "ghe.example.com_8443", "a__b", cacheName) {
		t.Errorf("%q, %d bytes, %v", files, size, err)
	}
	if err := ClearCaches(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the folder was left behind")
	}
}

// TestTwoAtOnce has two programs that read the same repository and save to the same file.
func TestTwoAtOnce(t *testing.T) {
	dir := t.TempDir()
	var both sync.WaitGroup
	for w := range 2 {
		c, err := OpenCache(dir, "github.com", "a/b")
		if err != nil {
			t.Fatal(err)
		}
		both.Add(1)
		go func() {
			defer both.Done()
			defer func() { _ = c.Close() }()
			for i := range 100 {
				if err := c.put(&ci.Run{ID: int64(w*1000 + i + 1), Attempt: 1}, []ci.Job{{Name: strings.Repeat("x", 50*i)}}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	both.Wait()
	c, err := OpenCache(dir, "github.com", "a/b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if len(c.have) != 200 {
		t.Errorf("%d of 200 runs can be read again", len(c.have))
	}
}

// paths makes n pushes a day for some days. A path filter starts the first workflow for some of them, the second for
// the others, and both for the rest.
func paths(perDay, days int, which func(push int) (web, api bool)) (runs []githubtest.Run, kind map[string]string) {
	kind = map[string]string{}
	for i := range perDay * days {
		sum := sha256.Sum256([]byte(fmt.Sprint(i)))
		sha := fmt.Sprintf("%x", sum[:6])
		web, api := which(i)
		for w, starts := range []bool{web, api} {
			if starts {
				runs = append(runs, githubtest.Run{Workflow: w + 1, Minute: i * 24 * 60 / perDay, Took: 300 + 900*w, Event: "pull_request", SHA: sha, Branch: fmt.Sprint("feat/", i)})
				kind[sha] += []string{"web", "api"}[w]
			}
		}
	}
	return
}

// TestPathFilters samples a busy monorepo where no workflow starts for every push. Each push has to have the same
// chance, whatever it touches.
func TestPathFilters(t *testing.T) {
	const perDay, days = 200, 10
	runs, kind := paths(perDay, days, func(i int) (web, api bool) {
		dice := i * 37 % 100
		return dice < 60, dice >= 45 // 45 in 100 only web, 15 both, 40 only api
	})
	file := func(name string) string {
		return "name: " + name + "\non: {pull_request: {paths: ['" + name + "/**']}}\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps: [{run: make}]\n"
	}
	f := &githubtest.Server{Runs: runs, Jobs: 1, Files: map[string]string{"ci.yml": file("web"), "labels.yml": file("api")}}
	c, _ := start(t, f)
	c.Now = func() time.Time { return t0.Add(days * 24 * time.Hour) }
	h, err := c.Load(context.Background(), Options{Repo: "acme/shop", Pushes: 200, Spread: 7 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	got, seen := map[string]int{}, map[string]bool{}
	for _, r := range h.Runs {
		if !seen[r.SHA] {
			seen[r.SHA] = true
			got[kind[r.SHA]]++
		}
	}
	if !h.Sampled || len(seen) < 170 || len(seen) > 230 {
		t.Fatalf("sampled %v: %d pushes", h.Sampled, len(seen))
	}
	for k, want := range map[string]float64{"web": .45, "webapi": .15, "api": .40} {
		if share := float64(got[k]) / float64(len(seen)); share < want-.08 || share > want+.08 {
			t.Errorf("%s is %.0f%% of the sample and %.0f%% of the pushes: %v", k, 100*share, 100*want, got)
		}
	}
	if h.PerWeek < .9*7*perDay || h.PerWeek > 1.1*7*perDay {
		t.Errorf("%.0f pushes a week, want %d", h.PerWeek, 7*perDay)
	}
}

// TestOldestPushes reads the first pushes after a moment long gone, on repositories that get a few a day and on one
// that gets hundreds.
func TestOldestPushes(t *testing.T) {
	for _, perDay := range []int{2, 10, 300} {
		const days = 80
		runs, _ := paths(perDay, days, func(int) (bool, bool) { return true, false })
		at := map[string]int{}
		for i, r := range runs {
			at[r.SHA] = i
		}
		f := &githubtest.Server{Runs: runs, Jobs: 1}
		c, _ := start(t, f)
		c.Now = func() time.Time { return t0.Add(days * 24 * time.Hour) }
		from := 20 * perDay
		h, err := c.Load(context.Background(), Options{Repo: "acme/shop", Pushes: 40, Since: t0.Add(20 * 24 * time.Hour), Oldest: true})
		if err != nil {
			t.Fatal(err)
		}
		first, last := at[h.Runs[0].SHA], at[h.Runs[len(h.Runs)-1].SHA]
		if len(h.Runs) != 40 || h.Sampled || first != from || last != from+39 {
			t.Errorf("%d a day: %d pushes, from %d to %d, sampled %v; want 40 from %d", perDay, len(h.Runs), first, last, h.Sampled, from)
		}
	}
}

// TestGitHubsOwnScan reads the runs of CodeQL's default setup. They have an event and a kind of path of their own, and
// belong to the push whose commit they scan.
func TestGitHubsOwnScan(t *testing.T) {
	runs := pushesEvery(40, 0)
	for i := range 40 {
		runs = append(runs, githubtest.Run{Workflow: 4, Minute: i * 10, Took: 600, Event: "dynamic", SHA: runs[i].SHA, Branch: fmt.Sprintf("refs/pull/%d/head", i)},
			githubtest.Run{Workflow: 4, Minute: i*10 + 5, Took: 600, Event: "dynamic", SHA: fmt.Sprint("main", i), Branch: "main"})
	}
	for _, c := range []struct {
		required string
		scans    int
		aside    []string
	}{{"", 40, nil}, {`"CodeQL","test (1)"`, 40, []string{".github/workflows/labels.yml"}}, {`"test (1)"`, 0, []string{".github/workflows/labels.yml", "dynamic/github-code-scanning/codeql"}}} {
		cl, _ := start(t, &githubtest.Server{Runs: runs, Jobs: 2, Classic: c.required})
		h, err := cl.Load(context.Background(), opts())
		if err != nil {
			t.Fatal(err)
		}
		scans, shas := 0, map[string]bool{}
		for _, r := range h.Runs {
			if shas[r.SHA] = true; r.Event == "dynamic" {
				if scans++; !r.Read || len(r.Jobs) != 2 || h.Name(r.Path) != "CodeQL" {
					t.Errorf("run %d of %s: read %v, %d jobs", r.ID, h.Name(r.Path), r.Read, len(r.Jobs))
				}
			}
		}
		if scans != c.scans || len(shas) != 40 || !slices.Equal(h.Aside, c.aside) {
			t.Errorf("required [%s]: %d scans over %d pushes, aside %v", c.required, scans, len(shas), h.Aside)
		}
	}
}

// TestSidesOfAComparison joins two stretches of history, as `compare` does.
func TestSidesOfAComparison(t *testing.T) {
	run := func(id int, path, sha, repo, branch string, read bool) *ci.Run {
		r := &ci.Run{ID: int64(id), Path: path, SHA: sha, Branch: branch, Read: read, Created: t0.Add(time.Duration(id) * time.Hour)}
		if r.HeadRepo.FullName = repo; read {
			r.Jobs = []ci.Job{{Name: "docs"}}
		}
		return r
	}
	before := &History{Pushed: map[string][]*ci.Run{}, Next: map[string]time.Time{}, Light: []string{"docs.yml"}, Runs: []*ci.Run{
		run(1, "ci.yml", "a", "acme/shop", "feat/x", true), run(2, "docs.yml", "a", "acme/shop", "feat/x", false),
		run(3, "ci.yml", "b", "acme/shop", "faster", true), run(4, "queue.yml", "b", "acme/shop", "gh-readonly-queue/main/pr-7", true),
		run(5, "ci.yml", "c", "someone/shop", "faster", true)}, Unfinished: []*ci.Run{run(6, "ci.yml", "b", "acme/shop", "faster", false)}}
	before.Without("Acme/shop", "faster")
	if len(before.Runs) != 3 || len(before.Unfinished) != 0 || before.Runs[2].SHA != "c" || !before.To.Equal(before.Runs[2].Created) {
		t.Errorf("a branch's own pushes, and what the queue ran for them, should go, and those of a fork's branch stay: %v", before.Runs)
	}
	after := &History{Runs: []*ci.Run{run(7, "docs.yml", "d", "acme/shop", "y", true), run(8, "ci.yml", "d", "acme/shop", "y", true)}, To: t0.Add(8 * time.Hour), Next: map[string]time.Time{"d": t0}}
	before.Append(after)
	for _, r := range before.Runs {
		if docs := r.Path == "docs.yml"; r.Read == docs || docs != (r.Jobs == nil) {
			t.Errorf("run %d of %s: read %v, %d jobs; a workflow that one side left unread should be so on both", r.ID, r.Path, r.Read, len(r.Jobs))
		}
	}
	if len(before.Runs) != 5 || !before.To.Equal(after.To) || before.Next["d"].IsZero() || !slices.Equal(before.Light, []string{"docs.yml"}) {
		t.Errorf("%+v", before)
	}
}

func TestErrorsSayWhatToDo(t *testing.T) {
	c, _ := start(t, &githubtest.Server{})
	o := opts()
	o.Repo = "acme/other"
	if _, err := c.Load(context.Background(), o); err == nil || !strings.Contains(err.Error(), "can't read acme/other") {
		t.Errorf("unknown repository: %v", err)
	}
	if _, err := c.Load(context.Background(), opts()); !errors.Is(err, ErrNoRuns) {
		t.Errorf("no Runs: %v", err)
	}
	o = opts()
	o.Workflows = []string{"Deploy"}
	if _, err := c.Load(context.Background(), o); err == nil || !strings.Contains(err.Error(), "these do: CI, Labels") {
		t.Errorf("unknown workflow: %v", err)
	}
	c, _ = start(t, &githubtest.Server{Files: map[string]string{"nightly.yml": githubtest.Nightly}})
	if _, err := c.Load(context.Background(), opts()); !errors.Is(err, ErrNoRuns) {
		t.Errorf("nothing runs on pull requests: %v", err)
	}
	for code, want := range map[int]string{403: "Allow it in your browser: https://github.com/orgs/acme/sso", 401: "gh auth login"} {
		c, _ = start(t, &githubtest.Server{Fail: func(int, string) (int, map[string]string) {
			return code, map[string]string{"X-GitHub-SSO": "required; url=https://github.com/orgs/acme/sso"}
		}})
		if _, err := c.Load(context.Background(), opts()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("status %d: %v", code, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Load(ctx, opts()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}
