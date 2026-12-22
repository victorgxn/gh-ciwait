// Package cli is the command line of gh ciwait.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/cli/go-gh/v2/pkg/repository"
	"github.com/cli/go-gh/v2/pkg/term"

	"github.com/victorgxn/gh-ciwait/internal/analyze"
	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/report"
)

const help = `Find out what keeps your pull requests waiting for CI, and what to fix first.

USAGE
  gh ciwait [OWNER/REPO] [flags]            what to fix first
  gh ciwait trend [OWNER/REPO] [flags]      which jobs got slower or faster, and when
  gh ciwait compare [OWNER/REPO] --pr N     did a merged pull request make CI faster?
  gh ciwait cache [--clear]                 where the runs already read are kept

  Without OWNER/REPO it takes the repository of the current folder. It only reads.

FLAGS
  -R, --repo OWNER/REPO     another way to name the repository; HOST/OWNER/REPO for Enterprise Server
      --pushes N            how many pushes to read (100; trend 200; compare 60 on each side)
      --since WHEN          nothing older: a date (2026-11-30) or an age (12h, 30d, 6w)
      --workflow NAME       only this workflow, by name or file; repeat for more
      --required CHECK      a check to wait for, instead of the ones the branch requires; repeat for more
      --all-checks          wait for every job, whatever the branch requires
      --event NAME          runs of another event: push, merge_group, pull_request or pull_request_target
      --price LABEL=USD     what a minute on a runner costs, if it isn't GitHub's list price; repeat for more

      --pr N                compare: the merged pull request to judge
      --at WHEN             compare: or a moment, as a date, a time (2026-11-30T14:00Z) or an age
      --job NAME            compare: one job instead of the whole wait

      --top N               how many findings to show in full (3)
      --markdown            write Markdown, for an issue or a job summary
      --json                write JSON, for scripts and agents
      --no-cache            read everything from GitHub again and save nothing
      --workers N           requests at a time (6)
      --version, --help

EXAMPLES
  gh ciwait
  gh ciwait cli/cli --since 30d
  gh ciwait compare --pr 1234
  gh ciwait --markdown >> "$GITHUB_STEP_SUMMARY"
`

// Codes the program ends with.
const (
	ok        = 0
	failed    = 1
	misused   = 2
	cancelled = 130
)

type usageError struct{ text string }

func (e usageError) Error() string { return e.text }

func misuse(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

type list []string

func (l *list) String() string     { return strings.Join(*l, ", ") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

// App is one run of the program. Now and Client are set by tests.
type App struct {
	Out, Err io.Writer
	Now      func() time.Time
	Client   func(host string, workers int) (*github.Client, error)
	CacheDir func() (string, error)

	command, repo              string
	pushes, top, workers, pr   int
	since, at                  time.Time
	workflows, required, price list
	event, job                 string
	markdown, json, noCache    bool
	allChecks, clear           bool
	kept                       bool // what is read goes to a cache
}

// Main runs the program and returns its exit code.
func Main(ctx context.Context, args []string) int {
	a := &App{Out: os.Stdout, Err: os.Stderr, Now: time.Now, Client: github.New, CacheDir: github.CacheDir}
	return a.Run(ctx, args)
}

// Run runs the program with these arguments.
func (a *App) Run(ctx context.Context, args []string) int {
	err := a.run(ctx, args)
	var use usageError
	var limit *github.LimitError
	resume := ""
	if a.kept {
		resume = " What was read is saved, so the same command picks up from there."
	}
	switch {
	case err == nil:
		return ok
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(a.Err, "Stopped."+resume)
		return cancelled
	case errors.As(err, &limit):
		fmt.Fprintln(a.Err, report.Clean(err.Error())+resume)
		return failed
	case errors.As(err, &use):
		fmt.Fprintf(a.Err, "%s\nRun `gh ciwait --help` to see the options.\n", report.Clean(err.Error()))
		return misused
	}
	fmt.Fprintln(a.Err, report.Clean(err.Error()))
	return failed
}

func (a *App) run(ctx context.Context, args []string) error {
	done, err := a.parse(args)
	if done || err != nil {
		return err
	}
	if a.command == "cache" {
		return a.cache()
	}
	prices, err := a.prices()
	if err != nil {
		return err
	}
	repo, err := a.repository()
	if err != nil {
		return err
	}
	c, err := a.Client(repo.Host, a.workers)
	if err != nil {
		return err
	}
	o := github.Options{Repo: repo.Owner + "/" + repo.Name, Pushes: a.pushes, Since: a.since, Workflows: a.workflows, Required: a.required, AllChecks: a.allChecks, Changes: a.command == "rank"}
	if a.event != "" {
		o.Events = []string{a.event}
	}
	// A busy repository brings the pushes asked for in an hour or two. Spread them out instead.
	o.Spread = map[string]time.Duration{"rank": 7, "trend": 28, "compare": 3}[a.command] * 24 * time.Hour
	say := &progress{w: a.Err, live: terminal(a.Err)}
	defer say.clear()
	c.Log, o.Progress = say.note, say.step
	if !a.noCache {
		dir, err := a.CacheDir()
		if err == nil {
			o.Cache, err = github.OpenCache(dir, repo.Host, o.Repo)
		}
		if a.kept = err == nil; !a.kept {
			say.note("Going without a cache: " + err.Error())
		}
		defer func() { _ = o.Cache.Close() }()
	}

	var result any
	var write func(io.Writer, report.Style) error
	switch a.command {
	case "rank":
		say.stage("Reading workflows and runs")
		h, err := c.Load(ctx, o)
		if err != nil {
			return err
		}
		prices.Public = !h.Private
		r := analyze.Rank(h, prices)
		result, write = r, func(w io.Writer, s report.Style) error { return report.Rank(w, r, s) }
	case "trend":
		say.stage("Reading workflows and runs")
		h, err := c.Load(ctx, o)
		if err != nil {
			return err
		}
		t := analyze.Trends(h)
		result, write = t, func(w io.Writer, s report.Style) error { return report.Trend(w, t, s) }
	case "compare":
		r, err := a.compare(ctx, c, o, say)
		if err != nil {
			return err
		}
		result, write = r, func(w io.Writer, s report.Style) error { return report.Compare(w, r, s) }
	}
	say.clear()
	if a.json {
		return report.JSON(a.Out, a.command, result)
	}
	s := report.Style{Markdown: a.markdown, Top: a.top}
	if f, isFile := a.Out.(*os.File); isFile && f == os.Stdout {
		t := term.FromEnv()
		s.Color = t.IsColorEnabled() && !a.markdown
		if w, _, err := t.Size(); err == nil && t.IsTerminalOutput() {
			s.Width = w
		}
	}
	return write(a.Out, s)
}

func (a *App) compare(ctx context.Context, c *github.Client, o github.Options, say *progress) (*analyze.Comparison, error) {
	at, change := a.at, github.PullRequest{}
	if a.pr > 0 {
		var err error
		if change, err = c.Pull(ctx, o.Repo, a.pr); err != nil {
			return nil, err
		}
		if at = change.Merged; at.IsZero() {
			return nil, fmt.Errorf("pull request #%d isn't merged, so there is no before and after yet: give --at to compare around another moment", a.pr)
		}
	}
	if !at.Before(a.Now()) {
		return nil, misuse("--at has to be in the past")
	}
	before := o
	before.Until = at
	say.stage("Reading the pushes before the change")
	h, err := c.Load(ctx, before)
	if err != nil {
		return nil, fmt.Errorf("before the change: %w", err)
	}
	if a.pr > 0 {
		h.Without(change.Head.Repo.FullName, change.Head.Branch) // its own pushes ran with the change
	}
	after := o
	after.Since, after.Oldest = at, true
	say.stage("Reading the pushes after the change")
	next, err := c.Load(ctx, after)
	if errors.Is(err, github.ErrNoRuns) {
		return nil, fmt.Errorf("no push has finished since %s: try again when a few have", at.Local().Format("Jan 2, 15:04"))
	}
	if err != nil {
		return nil, fmt.Errorf("after the change: %w", err)
	}
	h.Append(next)
	r, err := analyze.Compare(h, at, a.job)
	if r != nil {
		r.Pull, r.Title = a.pr, change.Title
	}
	return r, err
}

func (a *App) cache() error {
	dir, err := a.CacheDir()
	if err != nil {
		return err
	}
	files, size, err := github.Caches(dir)
	if err != nil {
		return err
	}
	kept := fmt.Sprintf("%d repositories, %.1f MB", len(files), float64(size)/1e6)
	if len(files) == 1 {
		kept = fmt.Sprintf("1 repository, %.1f MB", float64(size)/1e6)
	}
	if !a.clear {
		fmt.Fprintf(a.Out, "%s\n%s. `gh ciwait cache --clear` deletes it.\n", dir, kept)
		return nil
	}
	if err := github.ClearCaches(dir); err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "Deleted %s from %s\n", kept, dir)
	return nil
}

var (
	commands = []string{"rank", "trend", "compare", "cache"}
	events   = []string{"pull_request", "pull_request_target", "push", "merge_group"}
)

// parse reads the arguments. Flags may come before or after the repository, as in the rest of gh.
func (a *App) parse(args []string) (done bool, err error) {
	f := flag.NewFlagSet("gh ciwait", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var since, at, repo string
	var version, showHelp bool
	f.StringVar(&repo, "repo", "", "")
	f.StringVar(&repo, "R", "", "")
	f.IntVar(&a.pushes, "pushes", 0, "")
	f.StringVar(&since, "since", "", "")
	f.Var(&a.workflows, "workflow", "")
	f.Var(&a.required, "required", "")
	f.BoolVar(&a.allChecks, "all-checks", false, "")
	f.StringVar(&a.event, "event", "", "")
	f.Var(&a.price, "price", "")
	f.IntVar(&a.pr, "pr", 0, "")
	f.StringVar(&at, "at", "", "")
	f.StringVar(&a.job, "job", "", "")
	f.IntVar(&a.top, "top", 3, "")
	f.BoolVar(&a.markdown, "markdown", false, "")
	f.BoolVar(&a.json, "json", false, "")
	f.BoolVar(&a.noCache, "no-cache", false, "")
	f.BoolVar(&a.clear, "clear", false, "")
	f.IntVar(&a.workers, "workers", 6, "")
	f.BoolVar(&version, "version", false, "")
	f.BoolVar(&showHelp, "help", false, "")
	f.BoolVar(&showHelp, "h", false, "")

	var words []string
	for rest := args; len(rest) > 0; {
		if err := f.Parse(rest); err != nil {
			return false, misuse("%s", strings.Replace(err.Error(), "flag provided but not defined: -", "no such option: --", 1))
		}
		if rest = f.Args(); len(rest) > 0 {
			words, rest = append(words, rest[0]), rest[1:]
		}
	}
	a.command = "rank"
	if len(words) > 0 && slices.Contains(commands, words[0]) {
		a.command, words = words[0], words[1:]
	} else if len(words) > 0 && (words[0] == "help" || words[0] == "version") {
		showHelp, version = words[0] == "help", words[0] == "version"
	}
	switch {
	case showHelp:
		_, err := io.WriteString(a.Out, help)
		return true, err
	case version:
		_, err := fmt.Fprintln(a.Out, "gh-ciwait", Version())
		return true, err
	}

	set := map[string]bool{}
	f.Visit(func(x *flag.Flag) { set[x.Name] = true })
	only := func(command string, names ...string) error {
		for _, n := range names {
			if set[n] && a.command != command {
				return misuse("--%s only works with `gh ciwait %s`", n, command)
			}
		}
		return nil
	}
	if err := errors.Join(only("compare", "pr", "at", "job"), only("cache", "clear")); err != nil {
		return false, err
	}
	if len(words) > 0 {
		if repo != "" || len(words) > 1 {
			return false, misuse("one repository at a time: got %q", strings.Join(words, " "))
		}
		if !strings.Contains(words[0], "/") {
			return false, misuse("%q is neither a command (%s) nor OWNER/REPO", words[0], strings.Join(commands, ", "))
		}
		repo = words[0]
	}
	a.repo = repo
	if a.pushes == 0 && !set["pushes"] {
		a.pushes = map[string]int{"rank": 100, "trend": 200, "compare": 60}[a.command]
	}
	switch {
	case a.command != "cache" && (a.pushes < 1 || a.pushes > 1000):
		return false, misuse("--pushes goes from 1 to 1000")
	case a.workers < 1 || a.workers > 30:
		return false, misuse("--workers goes from 1 to 30; GitHub slows down accounts that ask for more")
	case a.json && a.markdown:
		return false, misuse("--json and --markdown don't go together")
	case a.allChecks && len(a.required) > 0:
		return false, misuse("--required and --all-checks don't go together")
	case a.event != "" && !slices.Contains(events, a.event):
		return false, misuse("--event takes one of these: %s. Others don't start with a push", strings.Join(events, ", "))
	case a.command == "compare" && (a.pr > 0) == (at != ""):
		return false, misuse("compare needs a change to judge: --pr N or --at WHEN")
	}
	if since != "" {
		if a.since, err = a.when(since); err != nil {
			return false, misuse("--since: %v", err)
		}
	}
	if at != "" {
		if a.at, err = a.when(at); err != nil {
			return false, misuse("--at: %v", err)
		}
	}
	return false, nil
}

var age = regexp.MustCompile(`^(\d{1,4})([hdw])$`)

// when reads a date, a time, or an age such as 30d.
func (a *App) when(s string) (time.Time, error) {
	if m := age.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
		return a.Now().Add(-time.Duration(n) * unit), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a date (2026-11-30), a time (2026-11-30T14:00Z) or an age (12h, 30d, 6w)", s)
}

func (a *App) prices() (analyze.Prices, error) {
	p := analyze.Prices{Own: map[string]float64{}}
	for _, s := range a.price {
		label, v, found := strings.Cut(s, "=")
		usd, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64)
		if !found || err != nil || !(usd >= 0 && usd < 1000) || label == "" {
			return p, misuse("--price takes LABEL=USD, such as --price my-runner=0.004; got %q", s)
		}
		p.Own[strings.ToLower(label)] = usd
	}
	return p, nil
}

func (a *App) repository() (repository.Repository, error) {
	if a.repo == "" {
		r, err := repository.Current()
		switch {
		case err == nil:
			return r, nil
		case len(auth.KnownHosts()) == 0:
			return r, errors.New("not signed in to GitHub: run `gh auth login`")
		}
		return r, misuse("this folder isn't a clone of a repository on a GitHub host that `gh` is signed in to: name one, as in `gh ciwait OWNER/REPO`")
	}
	r, err := repository.Parse(a.repo)
	if err != nil || !hostName.MatchString(r.Host) || !repoName.MatchString(r.Owner) || !repoName.MatchString(r.Name) {
		return r, misuse("%q is not OWNER/REPO", a.repo)
	}
	return r, nil
}

// These go into addresses and into the names of cache folders.
var (
	hostName = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*(:\d+)?$`)
	repoName = regexp.MustCompile(`^[\w.-]*[\w-][\w.-]*$`)
)

// Version is the release this program was built from.
func Version() string {
	if i, ok := debug.ReadBuildInfo(); ok && i.Main.Version != "" && i.Main.Version != "(devel)" {
		return i.Main.Version
	}
	return "built from source"
}

func terminal(w io.Writer) bool {
	f, isFile := w.(*os.File)
	if !isFile {
		return false
	}
	i, err := f.Stat()
	return err == nil && i.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
}

// progress keeps one line on the terminal up to date. Anywhere else it only prints what needs attention.
type progress struct {
	mu   sync.Mutex
	w    io.Writer
	live bool
	what string
}

const wipe = "\r\x1b[K"

func (p *progress) stage(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.what = s; p.live {
		fmt.Fprint(p.w, wipe+s+"…")
	}
}

func (p *progress) step(done, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live {
		fmt.Fprintf(p.w, "%s%s: jobs of run %d of %d", wipe, p.what, done, total)
	}
}

func (p *progress) note(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live {
		fmt.Fprint(p.w, wipe)
	}
	fmt.Fprintln(p.w, s)
}

func (p *progress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live {
		fmt.Fprint(p.w, wipe)
	}
}
