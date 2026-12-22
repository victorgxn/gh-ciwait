package github

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/stats"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// Options says which part of the history to read.
type Options struct {
	Repo      string
	Events    []string      // empty for whatever starts when someone pushes to a pull request
	Pushes    int           // how many pushes to read, newest first
	Spread    time.Duration // the time they should cover: a busier repository is sampled evenly over it
	Since     time.Time     // nothing older; zero for no limit
	Until     time.Time     // nothing newer; zero for now
	Oldest    bool          // keep the oldest pushes of the window, not the newest
	Workflows []string      // names or file names; empty for every workflow a push starts
	Required  []string      // checks to wait for; empty to ask GitHub
	AllChecks bool          // don't ask: wait for every job
	Changes   bool          // also read which files each pull request changes
	Budget    int           // most runs to read the jobs of; 0 for what GitHub's hourly allowance leaves
	Cache     *Cache
	Progress  func(done, total int) // may be nil
}

// History is a repository's CI over a window that is complete for every workflow read.
type History struct {
	Repo          string
	URL           string
	DefaultBranch string
	Private       bool

	Runs       []*ci.Run // finished runs, oldest first; Read says which have their jobs
	Unfinished []*ci.Run
	Pushed     map[string][]*ci.Run          // commit -> runs that a push event started for it as well
	Workflows  map[string]*workflow.Workflow // by path
	Required   []string                      // checks the default branch requires; empty when unknown
	Strict     *bool                         // a pull request has to be up to date with it before a merge; nil when unknown
	From, To   time.Time
	PerWeek    float64              // pushes in a week, at the rate of the window or of the week before To if that is longer
	Next       map[string]time.Time // commit -> when a newer one reached the same branch
	Sampled    bool                 // the pushes are spread over the window, with others between them
	Direct     bool                 // nothing runs on pull requests, so these are pushes to branches such as the default one
	Updates    map[string]bool      // commits that bring the default branch into a pull request, and nothing else
	Changes    map[string][]string  // commit -> the files that its pull request changes; without those of which it isn't known
	CacheBytes int64                // what the repository's Actions caches take up; 0 when unknown

	Light   []string // paths of workflows too short to decide the wait: their jobs weren't read
	Aside   []string // paths of workflows with no required check: they don't hold up a merge
	Unread  []string // workflow files that couldn't be parsed
	Trimmed bool     // fewer pushes than asked for, to stay within Budget
	Kept    bool     // what was read is in a cache, so it won't be asked for again
	Gone    int      // runs deleted while reading
}

// ErrNoRuns means that nothing in the repository runs on pull requests, or that nothing has yet.
var ErrNoRuns = errors.New("no finished runs found")

type stream struct {
	id     int64
	path   string
	event  string
	skip   string // leave out the runs of this branch
	only   string // and those of branches that don't start with this
	page   int
	done   bool
	oldest time.Time
	runs   []*ci.Run
}

// takes reports whether a run is one of those that a push to a pull request starts.
func (s *stream) takes(r *ci.Run) bool {
	return (s.skip == "" || r.Branch != s.skip) && strings.HasPrefix(r.Branch, s.only)
}

// Load reads the history: the workflow files, the checks the branch requires, the runs, and the jobs of every run
// that could decide how long a push waits.
func (c *Client) Load(ctx context.Context, o Options) (*History, error) {
	var repo struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Private       bool   `json:"private"`
		URL           string `json:"html_url"`
	}
	var files map[string][]byte
	var known []listed
	var caches struct {
		Bytes int64 `json:"active_caches_size_in_bytes"`
	}
	errs := c.all(ctx,
		func(ctx context.Context) error { return c.get(ctx, "repos/"+o.Repo, &repo) },
		func(ctx context.Context) (err error) { files, err = c.files(ctx, o.Repo); return },
		func(ctx context.Context) (err error) { known, err = c.workflows(ctx, o.Repo); return },
		func(ctx context.Context) error { return c.get(ctx, "repos/"+o.Repo+"/actions/cache/usage", &caches) })
	if err := errs[0]; err != nil {
		switch status(err) {
		case http.StatusNotFound:
			return nil, fmt.Errorf("can't read %s: check the name, and that `gh auth status` shows an account with access", o.Repo)
		case http.StatusForbidden:
			return nil, fmt.Errorf("GitHub won't show %s: %s", o.Repo, refusal(err))
		case http.StatusUnauthorized:
			return nil, errors.New("GitHub doesn't accept the token that `gh` uses: run `gh auth login`")
		}
		return nil, err
	}
	if err := errs[1]; err != nil {
		return nil, fmt.Errorf("reading .github/workflows: %w", err)
	}
	if err := errs[2]; err != nil {
		return nil, err
	}
	h := &History{Repo: repo.FullName, URL: repo.URL, DefaultBranch: repo.DefaultBranch, Private: repo.Private, Kept: o.Cache != nil, CacheBytes: caches.Bytes,
		Workflows: map[string]*workflow.Workflow{}, Pushed: map[string][]*ci.Run{}, Next: map[string]time.Time{}, Updates: map[string]bool{}}
	c.parse(ctx, h, files)
	for _, w := range known {
		if s := workflow.Scanner(w.Path, w.Name); s != nil {
			h.Workflows[w.Path] = s
		}
	}

	streams, names := h.streams(known, o)
	if own := slices.ContainsFunc(streams, func(s *stream) bool { return s.event != workflow.Dynamic }); !own && len(o.Workflows) == 0 && len(o.Events) == 0 {
		// None of its workflows runs on pull requests. A team that works on its default branch waits for what runs there.
		direct := o
		direct.Events = []string{"push"}
		if s, n := h.streams(known, direct); len(s) > 0 {
			o, streams, names, h.Direct = direct, s, n, true
		}
	}
	if len(streams) == 0 {
		when := "when someone pushes to a pull request"
		if len(o.Events) > 0 {
			when = "on " + strings.Join(o.Events, " or ")
		}
		if len(names) > 0 {
			return nil, fmt.Errorf("no workflow called %s runs %s; these do: %s", strings.Join(o.Workflows, ", "), when, strings.Join(names, ", "))
		}
		return nil, fmt.Errorf("%w: no workflow in %s runs %s", ErrNoRuns, h.Repo, when)
	}

	h.Required = o.Required
	if len(h.Required) == 0 && !o.AllChecks {
		h.Required, h.Strict = c.required(ctx, h.Repo, h.DefaultBranch)
	}
	if blocks, sure := h.blocks(); len(o.Workflows) == 0 && slices.ContainsFunc(streams, func(s *stream) bool { return sure[s.path] }) {
		streams = slices.DeleteFunc(streams, func(s *stream) bool {
			if !blocks[s.path] && !slices.Contains(h.Aside, s.path) {
				h.Aside = append(h.Aside, s.path)
			}
			return !blocks[s.path]
		})
		slices.Sort(h.Aside)
	}
	if err := c.window(ctx, h, o, streams); err != nil {
		return nil, err
	}
	if len(h.Runs) == 0 {
		return nil, fmt.Errorf("%w in %s: its workflows haven't run in this window", ErrNoRuns, h.Repo)
	}
	runs := slices.Concat(h.Runs, h.Unfinished)
	errs = c.all(ctx,
		func(ctx context.Context) error { return c.complete(ctx, h, runs, streams) },
		func(ctx context.Context) error {
			if o.Changes && !h.Direct {
				h.Changes = c.changes(ctx, h.Repo, runs)
			}
			return nil
		})
	if err := errs[0]; err != nil {
		return nil, err
	}
	if h.Sampled {
		return h, c.jobs(ctx, h, o)
	}
	if err := c.rate(ctx, h, streams); err != nil {
		return nil, err
	}
	if err := c.jobs(ctx, h, o); err != nil {
		return nil, err
	}
	var limit *LimitError
	if err := c.pushed(ctx, h, streams); err != nil && !errors.As(err, &limit) { // what matters has been read
		return nil, err
	}
	return h, nil
}

// streams picks the runs to list: which workflows, started by which events. names are the workflows that these events
// start, before the user's choice among them.
func (h *History) streams(known []listed, o Options) (out []*stream, names []string) {
	for _, w := range known {
		def := h.Workflows[w.Path]
		if def == nil {
			continue
		}
		var events []string
		for _, e := range o.Events {
			if def.Events[e] {
				events = append(events, e)
			}
		}
		skip, only := "", ""
		if len(o.Events) == 0 {
			switch events = onPush(def); {
			case slices.Equal(events, []string{"push"}):
				skip = h.DefaultBranch
			case slices.Equal(events, []string{workflow.Dynamic}):
				only = "refs/pull/"
			}
		}
		if len(events) == 0 {
			continue
		}
		names = append(names, w.Name)
		if len(o.Workflows) > 0 && !slices.ContainsFunc(o.Workflows, func(s string) bool {
			return strings.EqualFold(s, w.Name) || s == w.Path || s == path.Base(w.Path)
		}) {
			continue
		}
		for _, e := range events {
			out = append(out, &stream{id: w.ID, path: w.Path, event: e, skip: skip, only: only})
		}
	}
	return
}

// Without leaves out the pushes to a branch and everything else that ran for the same commits. A pull request's own ones
// had its change before it was merged.
func (h *History) Without(repo, branch string) {
	own := map[string]bool{}
	for _, r := range slices.Concat(h.Runs, h.Unfinished) {
		if r.Branch == branch && strings.EqualFold(r.HeadRepo.FullName, repo) {
			own[r.SHA] = true
		}
	}
	drop := func(r *ci.Run) bool { return own[r.SHA] }
	h.Runs, h.Unfinished = slices.DeleteFunc(h.Runs, drop), slices.DeleteFunc(h.Unfinished, drop)
	h.settle()
}

// Append adds a later stretch of the same repository's history.
func (h *History) Append(o *History) {
	h.Runs, h.Unfinished = append(h.Runs, o.Runs...), append(h.Unfinished, o.Unfinished...)
	// A workflow that is too short to matter on one side only is left unread on both, or its jobs would look new or gone.
	h.Light = append(h.Light, o.Light...)
	slices.Sort(h.Light)
	h.Light = slices.Compact(h.Light)
	for _, r := range h.Runs {
		if slices.Contains(h.Light, r.Path) {
			r.Jobs, r.Read = nil, false
		}
	}
	for sha, r := range o.Pushed {
		h.Pushed[sha] = append(h.Pushed[sha], r...)
	}
	for sha, at := range o.Next {
		h.Next[sha] = at
	}
	h.To, h.Trimmed, h.Gone, h.Sampled = o.To, h.Trimmed || o.Trimmed, h.Gone+o.Gone, h.Sampled || o.Sampled
}

// PullRequest is what a comparison needs to know about one.
type PullRequest struct {
	Title  string    `json:"title"`
	Merged time.Time `json:"merged_at"` // zero until it is merged
	Head   struct {
		Branch string `json:"ref"`
		Repo   struct {
			FullName string `json:"full_name"`
		} `json:"repo"` // null once a fork is deleted, and so it is in the runs
	} `json:"head"`
}

// Pull reads a pull request.
func (c *Client) Pull(ctx context.Context, repo string, number int) (p PullRequest, err error) {
	err = c.get(ctx, fmt.Sprintf("repos/%s/pulls/%d", repo, number), &p)
	if status(err) == http.StatusNotFound {
		err = fmt.Errorf("%s has no pull request #%d", repo, number)
	}
	return
}

type listed struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

func (c *Client) workflows(ctx context.Context, repo string) (all []listed, err error) {
	for page := 1; page <= 10; page++ {
		var a struct {
			Workflows []listed `json:"workflows"`
		}
		if err := c.get(ctx, fmt.Sprintf("repos/%s/actions/workflows?per_page=100&page=%d", repo, page), &a); err != nil {
			return nil, err
		}
		if all = append(all, a.Workflows...); len(a.Workflows) < 100 {
			break
		}
	}
	return all, nil
}

// onPush returns the events by which a push to a pull request starts a workflow. One that only runs on `push` counts
// too, if its filter lets ordinary branches through.
func onPush(w *workflow.Workflow) (out []string) {
	for _, e := range []string{"pull_request", "pull_request_target", workflow.Dynamic} {
		if w.Events[e] {
			out = append(out, e)
		}
	}
	if len(out) == 0 && slices.ContainsFunc([]string{"fix", "feat/fix", "someone/fix/it"}, w.Push) {
		out = append(out, "push")
	}
	return
}

// files returns the workflow files on the default branch, by path.
func (c *Client) files(ctx context.Context, repo string) (map[string][]byte, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var tree struct {
		Repository struct {
			Object struct {
				Entries []struct {
					Name   string
					Object struct {
						Text        string
						IsTruncated bool
					}
				}
			}
		}
	}
	const query = `query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) {
		object(expression: "HEAD:.github/workflows") { ... on Tree { entries { name object { ... on Blob { text isTruncated } } } } } } }`
	err := c.again(ctx, func() error {
		return c.GraphQL.DoWithContext(ctx, query, map[string]any{"owner": owner, "name": name}, &tree)
	})
	if refused := new(api.GraphQLError); errors.As(err, &refused) { // GraphQL has an hourly allowance of its own, and other tools use it up
		return c.filesOneByOne(ctx, repo)
	}
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, e := range tree.Repository.Object.Entries {
		if ext := path.Ext(e.Name); (ext == ".yml" || ext == ".yaml") && !e.Object.IsTruncated {
			out[".github/workflows/"+e.Name] = []byte(e.Object.Text)
		}
	}
	return out, nil
}

// filesOneByOne does the same with a request for each file.
func (c *Client) filesOneByOne(ctx context.Context, repo string) (map[string][]byte, error) {
	var list []struct {
		Path string `json:"path"`
	}
	if err := c.get(ctx, "repos/"+repo+"/contents/.github/workflows", &list); status(err) == http.StatusNotFound {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	out, mu := map[string][]byte{}, sync.Mutex{}
	return out, c.each(ctx, len(list), func(ctx context.Context, i int) error {
		p := list[i].Path
		if ext := path.Ext(p); ext != ".yml" && ext != ".yaml" {
			return nil
		}
		b, err := c.content(ctx, repo, p, "")
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		out[p] = b
		return nil
	})
}

// content reads one file. ref may be empty for the default branch.
func (c *Client) content(ctx context.Context, repo, file, ref string) ([]byte, error) {
	var f struct {
		Content string `json:"content"`
	}
	at := "repos/" + repo + "/contents/" + (&url.URL{Path: file}).EscapedPath()
	if ref != "" {
		at += "?ref=" + url.QueryEscape(ref)
	}
	if err := c.get(ctx, at, &f); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
}

// calls matches a call to a workflow in another repository.
var calls = regexp.MustCompile(`(?m)^\s*uses:\s*["']?([\w.-]+/[\w.-]+/\.github/workflows/[^\s@"']+@[^\s"'#]+)`)

const mostRemote = 25 // files of other repositories

// parse reads the files' definitions, following calls to reusable workflows here and in other repositories.
func (c *Client) parse(ctx context.Context, h *History, files map[string][]byte) {
	remote := map[string][]byte{}
	fetch := func(ctx context.Context, uses string) []byte {
		at, ref, _ := strings.Cut(uses, "@")
		p := strings.SplitN(at, "/", 3)
		if len(p) < 3 || ref == "" {
			return nil
		}
		b, err := c.content(ctx, url.PathEscape(p[0])+"/"+url.PathEscape(p[1]), p[2], ref)
		if err != nil {
			return nil
		}
		return b
	}
	var first []string // what these files call is read at once, and what those call when it comes up
	for _, p := range slices.Sorted(maps.Keys(files)) {
		for _, m := range calls.FindAllSubmatch(files[p], -1) {
			if uses := string(m[1]); !slices.Contains(first, uses) && len(first) < mostRemote {
				first = append(first, uses)
			}
		}
	}
	got := make([][]byte, len(first))
	_ = c.each(ctx, len(first), func(ctx context.Context, i int) error {
		got[i] = fetch(ctx, first[i])
		return nil
	})
	for i, uses := range first {
		remote[uses] = got[i]
	}
	read := func(uses string) ([]byte, bool) {
		if local, ok := strings.CutPrefix(uses, "./"); ok {
			b, ok := files[path.Clean(local)]
			return b, ok
		}
		if b, ok := remote[uses]; ok || len(remote) >= mostRemote {
			return b, b != nil
		}
		remote[uses] = fetch(ctx, uses)
		return remote[uses], remote[uses] != nil
	}
	for p, src := range files {
		w, err := workflow.Parse(p, src, read)
		if err != nil {
			h.Unread = append(h.Unread, p)
			continue
		}
		h.Workflows[p] = w
	}
	slices.Sort(h.Unread)
}

// required returns the checks that must pass before a merge into branch, from rulesets and from classic protection, and
// whether a pull request must be up to date by then. The checks are readable without admin rights on most repositories;
// where they aren't, the list is empty. Classic protection doesn't show the other.
func (c *Client) required(ctx context.Context, repo, branch string) (out []string, strict *bool) {
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Strict bool `json:"strict_required_status_checks_policy"`
			Checks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	var b struct {
		Protection struct {
			Checks struct {
				Contexts []string `json:"contexts"`
			} `json:"required_status_checks"`
		} `json:"protection"`
	}
	at := url.PathEscape(branch)
	c.all(ctx, // what can't be read stays empty
		func(ctx context.Context) error {
			return c.get(ctx, "repos/"+repo+"/rules/branches/"+at+"?per_page=100", &rules)
		},
		func(ctx context.Context) error { return c.get(ctx, "repos/"+repo+"/branches/"+at, &b) })
	for _, r := range rules {
		if r.Type == "required_status_checks" {
			if strict == nil || r.Parameters.Strict {
				strict = &r.Parameters.Strict
			}
			for _, k := range r.Parameters.Checks {
				out = append(out, k.Context)
			}
		}
	}
	classic := b.Protection.Checks.Contexts
	if out = append(out, classic...); len(classic) > 0 && strict != nil && !*strict {
		strict = nil
	}
	slices.Sort(out)
	return slices.Compact(out), strict
}

const mostPages = 10 // GitHub returns at most 1,000 runs for one filtered listing

// page reads one page of a workflow's runs, newest first, and says how many there are in all.
func (c *Client) page(ctx context.Context, repo string, s *stream, created string, n int) (runs []*ci.Run, total int, err error) {
	q := url.Values{"event": {s.event}, "per_page": {"100"}, "page": {fmt.Sprint(n)}, "exclude_pull_requests": {"true"}}
	if created != "" {
		q.Set("created", created)
	}
	var page struct {
		Total int       `json:"total_count"`
		Runs  []*ci.Run `json:"workflow_runs"`
	}
	if err := c.get(ctx, fmt.Sprintf("repos/%s/actions/workflows/%d/runs?%s", repo, s.id, q.Encode()), &page); err != nil {
		return nil, 0, err
	}
	for _, r := range page.Runs {
		tidy(r, s.path)
	}
	return page.Runs, page.Total, nil
}

// tidy settles a run's path: some answers add the ref, some leave it out.
func tidy(r *ci.Run, path string) {
	if r.Path, _, _ = strings.Cut(r.Path, "@"); r.Path == "" {
		r.Path = path
	}
}

// next reads a stream's next page of runs.
func (c *Client) next(ctx context.Context, repo string, s *stream, created string) error {
	s.page++
	runs, _, err := c.page(ctx, repo, s, created, s.page)
	if err != nil {
		return err
	}
	for _, r := range runs {
		s.oldest = r.Created
		if s.takes(r) {
			s.runs = append(s.runs, r)
		}
	}
	s.done = len(runs) < 100 || s.page >= mostPages
	return nil
}

// began reports whether a run got to start: one that waits for an approval tells nothing about CI's speed.
func began(r *ci.Run) bool { return r.Conclusion != "action_required" && r.Conclusion != "skipped" }

// window lists runs until it holds the pushes asked for.
func (c *Client) window(ctx context.Context, h *History, o Options, streams []*stream) error {
	limit := o.Until
	if limit.IsZero() {
		limit = c.clock()
	}
	var pushes []push
	for span := cmp.Or(o.Spread, 72*time.Hour); ; {
		if o.Oldest {
			// The first pushes after a moment are wanted, and GitHub lists the newest first. So the reading starts at an end
			// not far from that moment, and the end moves away until there are enough before it.
			o.Until = earliest(limit, o.Since.Add(span))
			for _, s := range streams {
				s.page, s.done, s.oldest, s.runs = 0, false, time.Time{}, nil
			}
		}
		found, sampled, err := c.list(ctx, h, o, streams)
		if err != nil || sampled {
			return err
		}
		n := count(found)
		if pushes = found; !o.Oldest || n >= o.Pushes || !o.Until.Before(limit) {
			break
		}
		span = time.Duration(float64(span) * min(10, max(2, 1.5*float64(o.Pushes)/float64(max(1, n)))))
		o.Spread = 0 // from here on, reading all of it is the way to find the first ones
	}
	// Keep as many as asked for, not counting those that never began.
	for count(pushes) > o.Pushes {
		if o.Oldest {
			pushes = pushes[:len(pushes)-1]
		} else {
			pushes = pushes[1:]
		}
	}
	for _, p := range pushes {
		h.add(p.runs)
	}
	var all []*ci.Run
	for _, s := range streams {
		all = append(all, s.runs...)
	}
	h.follow(all)
	h.settle()
	return nil
}

// list reads runs back from o.Until to o.Since, or to where there are enough pushes. Workflows run at different rates,
// so each is listed back to the same moment: a push is only kept where every workflow's runs for it are known. When
// that stretch is far busier than asked for, it is sampled instead, straight into h.
func (c *Client) list(ctx context.Context, h *History, o Options, streams []*stream) (pushes []push, sampled bool, err error) {
	created := ""
	switch {
	case !o.Since.IsZero() && !o.Until.IsZero():
		created = stamp(o.Since) + ".." + stamp(o.Until)
	case !o.Since.IsZero():
		created = ">=" + stamp(o.Since)
	case !o.Until.IsZero():
		created = "<=" + stamp(o.Until)
	}
	until, spread := o.Until, o.Spread
	if until.IsZero() {
		until = c.clock()
	}
	if !o.Since.IsZero() && spread > 0 {
		spread = until.Sub(o.Since)
	}
	pending := slices.Clone(streams)
	for first := true; ; first = false {
		if err := c.each(ctx, len(pending), func(ctx context.Context, i int) error { return c.next(ctx, h.Repo, pending[i], created) }); err != nil {
			return nil, false, err
		}
		if by := busiest(streams, until); first && by != nil && float64(o.Pushes) < .7*by.rate*spread.Hours() {
			return nil, true, c.sample(ctx, h, o, streams, by, until, spread)
		}
		var floor time.Time // complete from here on
		for _, s := range streams {
			if (!s.done || s.page >= mostPages) && s.oldest.After(floor) {
				floor = s.oldest
			}
		}
		pushes = group(streams, floor)
		n := count(pushes)
		if n >= o.Pushes && !o.Oldest {
			return pushes, false, nil
		}
		// Every listing that will be needed further back is read on at once: to its end when the first pushes are wanted,
		// or else as far as the pace so far says that the rest are.
		reach := floor
		if o.Oldest {
			reach = time.Time{}
		} else if n > 0 {
			reach = until.Add(-time.Duration(1.1 * float64(until.Sub(floor)) * float64(o.Pushes) / float64(n)))
		}
		pending = pending[:0]
		for _, s := range streams {
			if !s.done && !s.oldest.Before(earliest(reach, floor)) {
				pending = append(pending, s)
			}
		}
		if len(pending) == 0 {
			return pushes, false, nil
		}
	}
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func count(ps []push) (n int) {
	for _, p := range ps {
		if slices.ContainsFunc(p.runs, began) {
			n++
		}
	}
	return
}

func (h *History) add(runs []*ci.Run) {
	for _, r := range runs {
		if r.Done() {
			h.Runs = append(h.Runs, r)
		} else {
			h.Unfinished = append(h.Unfinished, r)
		}
	}
}

func (h *History) settle() {
	slices.SortFunc(h.Runs, byTime)
	if len(h.Runs) > 0 {
		h.From, h.To = h.Runs[0].Created, h.Runs[len(h.Runs)-1].Created
	}
}

func byTime(a, b *ci.Run) int { return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.ID, b.ID)) }

// follow notes when each commit was replaced by a newer one on its branch.
func (h *History) follow(runs []*ci.Run) {
	runs = slices.Clone(runs)
	slices.SortFunc(runs, byTime)
	last := map[string]string{}
	for _, r := range runs {
		k := r.HeadRepo.FullName + "\x00" + r.Branch
		if sha := last[k]; sha != "" && sha != r.SHA {
			if _, known := h.Next[sha]; !known {
				h.Next[sha] = r.Created
			}
		}
		last[k] = r.SHA
	}
}

// cover is a few workflows that between them start for nearly every push.
type cover struct {
	streams []*stream
	rate    float64 // pushes an hour
	once    float64 // pushes for each run of theirs: below 1 when some pushes start several of them
}

// busiest finds the workflow that starts for most pushes, and those that start where path filters keep it from doing
// so, judging by the first page of each. It is nil when a page of the first holds everything there is.
func busiest(streams []*stream, until time.Time) *cover {
	// These start without waiting for an approval, so also for pushes whose tests never did. They only count when there
	// is nothing else.
	always := func(s *stream) bool { return s.event == "pull_request_target" || s.event == workflow.Dynamic }
	usable := slices.DeleteFunc(slices.Clone(streams), always)
	if len(usable) == 0 {
		usable = streams
	}
	commits := func(s *stream, since time.Time) map[string]bool {
		out := map[string]bool{}
		for _, r := range s.runs {
			if began(r) && !r.Created.Before(since) {
				out[r.SHA] = true
			}
		}
		return out
	}
	hours := func(s *stream) float64 { return max(.1, until.Sub(s.oldest).Hours()) }
	var top *stream
	most := 0.0
	for _, s := range usable {
		if n := float64(len(commits(s, time.Time{}))) / hours(s); !s.done && n > most {
			top, most = s, n
		}
	}
	if top == nil {
		return nil
	}
	all := map[string]bool{}
	for _, s := range usable {
		maps.Copy(all, commits(s, top.oldest))
	}
	out, covered, runs := &cover{}, map[string]bool{}, 0
	for next := top; next != nil && len(out.streams) < mostCover; {
		out.streams = append(out.streams, next)
		has := commits(next, top.oldest)
		runs += len(has)
		maps.Copy(covered, has)
		next = nil
		least := max(2, len(all)/33) // a few pushes aren't worth the requests
		for _, s := range usable {
			fresh := 0
			for sha := range commits(s, top.oldest) {
				if !covered[sha] {
					fresh++
				}
			}
			if fresh >= least {
				next, least = s, fresh+1
			}
		}
	}
	out.rate, out.once = float64(len(covered))/hours(top), float64(len(covered))/float64(runs)
	return out
}

const mostCover = 8

// sample picks pushes evenly over a stretch of time that holds far more of them than asked for. The newest hundred of
// a busy repository are one afternoon, and say as much about that afternoon as about its CI.
func (c *Client) sample(ctx context.Context, h *History, o Options, streams []*stream, by *cover, until time.Time, spread time.Duration) error {
	const parts, most, day = 7, 3, 24 * time.Hour
	from := until.Add(-spread)
	if o.Until.IsZero() && o.Since.IsZero() { // whole days, so that running it again picks the same pushes
		from = until.UTC().Truncate(day).Add(day - spread)
	}
	// Every part of the time, once for each workflow of the cover.
	found := make([]struct {
		runs   []*ci.Run
		commit []string // that began
		pushes float64  // about how many there were
	}, parts*len(by.streams))
	err := c.each(ctx, len(found), func(ctx context.Context, i int) error {
		s := by.streams[i%len(by.streams)]
		at := from.Add(spread * time.Duration(i/len(by.streams)) / parts)
		created := stamp(at) + ".." + stamp(at.Add(spread/parts-time.Second))
		runs, total, err := c.page(ctx, h.Repo, s, created, 1)
		if err != nil || len(runs) == 0 {
			return err
		}
		last := min(mostPages, (total+99)/100)
		for k := 1; k < min(most, last); k++ {
			more, _, err := c.page(ctx, h.Repo, s, created, 1+k*(last-1)/(min(most, last)-1))
			if err != nil {
				return err
			}
			runs = append(runs, more...)
		}
		slices.SortFunc(runs, byTime)
		p, seen := &found[i], map[string]bool{}
		p.runs = runs
		for _, r := range runs {
			if began(r) && !seen[r.SHA] && s.takes(r) {
				seen[r.SHA] = true
				p.commit = append(p.commit, r.SHA)
			}
		}
		p.pushes = float64(total) * float64(len(p.commit)) / float64(len(runs))
		slices.Sort(p.commit) // a commit's name is as good as a die, and falls the same way every time
		return nil
	})
	if err != nil {
		return err
	}
	sum := 0.0
	var listed []*ci.Run
	for _, p := range found {
		sum, listed = sum+p.pushes, append(listed, p.runs...)
	}
	h.follow(listed)
	pick := map[string][]*stream{} // commit -> the workflows it was picked from
	upTo := 0.0                    // a running total, so that the rounding of each part doesn't add up
	for i, p := range found {
		before := math.Round(upTo)
		upTo += float64(o.Pushes) / by.once * p.pushes / max(1, sum)
		for _, sha := range p.commit[:min(len(p.commit), int(math.Round(upTo)-before))] {
			pick[sha] = append(pick[sha], by.streams[i%len(by.streams)])
		}
	}

	type start struct{ path, event string }
	want, twin := map[start]*stream{}, map[string]bool{}
	for _, s := range streams {
		want[start{s.path, s.event}] = s
		twin[s.path] = true
	}
	var mu sync.Mutex
	order, tried, once := slices.Sorted(maps.Keys(pick)), 0, 0.0
	err = c.each(ctx, len(order), func(ctx context.Context, i int) error {
		sha := order[i]
		all, err := c.ran(ctx, h.Repo, sha, o.Cache)
		if err != nil {
			return err
		}
		var mine, pushed []*ci.Run
		for _, r := range all {
			if r.Created.Before(from) {
				continue // the same commit, in an older pull request or before it was reopened
			}
			if s := want[start{r.Path, r.Event}]; s != nil && s.takes(r) {
				mine = append(mine, r)
			} else if r.Event == "push" && twin[r.Path] && r.Branch != h.DefaultBranch && h.Workflows[r.Path].Push(r.Branch) { // unless today's file has put an end to it
				pushed = append(pushed, r)
			}
		}
		// A push that started several workflows of the cover had as many chances of being picked. To give every push the
		// same, it only counts for one of them, which its name decides.
		var chances []*stream
		for _, s := range by.streams {
			if slices.ContainsFunc(mine, func(r *ci.Run) bool { return r.Path == s.path && r.Event == s.event }) {
				chances = append(chances, s)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		tried += len(pick[sha])
		once += float64(len(pick[sha])) / float64(max(1, len(chances)))
		if len(chances) > 1 && !slices.Contains(pick[sha], chances[dice(sha)%uint64(len(chances))]) {
			return nil
		}
		h.add(mine)
		if len(pushed) > 0 {
			h.Pushed[sha] = pushed
		}
		return nil
	})
	h.PerWeek = sum * once / float64(max(1, tried)) * float64(7*day) / float64(earliest(until, from.Add(spread)).Sub(from))
	h.Sampled = true
	h.settle()
	return err
}

// ran lists every run of a commit. A day after the last of them ended, hardly any will be run again: then it is kept.
func (c *Client) ran(ctx context.Context, repo, sha string, cache *Cache) ([]*ci.Run, error) {
	if runs := cache.of(sha); runs != nil {
		return runs, nil
	}
	var all []*ci.Run
	old := true
	for page := 1; page <= 3; page++ {
		var a struct {
			Runs []*ci.Run `json:"workflow_runs"`
		}
		if err := c.get(ctx, fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=100&page=%d&exclude_pull_requests=true", repo, sha, page), &a); err != nil {
			return nil, err
		}
		for _, r := range a.Runs {
			tidy(r, "")
			old = old && r.Done() && c.clock().Sub(r.Updated) > 24*time.Hour
		}
		if all = append(all, a.Runs...); len(a.Runs) < 100 {
			break
		}
	}
	if old && len(all) > 0 {
		return all, cache.keep(sha, all)
	}
	return all, nil
}

func dice(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// rate works out how many pushes a week brings. A window of a few hours says little about that, so then GitHub is
// asked how often the busiest workflow ran in the week before the window's end.
func (c *Client) rate(ctx context.Context, h *History, streams []*stream) error {
	pushes, by := map[string]bool{}, map[*stream]int{}
	for _, r := range slices.Concat(h.Runs, h.Unfinished) {
		pushes[r.SHA] = true
		for _, s := range streams {
			if s.path == r.Path && s.event == r.Event {
				by[s]++
			}
		}
	}
	const week = 7 * 24 * time.Hour
	if d := h.To.Sub(h.From); d >= week {
		h.PerWeek = float64(len(pushes)) * float64(week) / float64(d)
		return nil
	}
	top := streams[0]
	for _, s := range streams {
		if by[s] > by[top] && s.skip == "" && s.only == "" {
			top = s
		}
	}
	h.PerWeek = float64(len(pushes))
	if by[top] == 0 || top.skip != "" || top.only != "" {
		return nil
	}
	q := url.Values{"event": {top.event}, "per_page": {"1"}, "exclude_pull_requests": {"true"},
		"created": {stamp(h.To.Add(-week)) + ".." + stamp(h.To)}}
	var count struct {
		Total int `json:"total_count"`
	}
	if err := c.get(ctx, fmt.Sprintf("repos/%s/actions/workflows/%d/runs?%s", h.Repo, top.id, q.Encode()), &count); err != nil {
		return err
	}
	h.PerWeek = max(h.PerWeek, float64(count.Total)*float64(len(pushes))/float64(by[top]))
	return nil
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

type push struct {
	at   time.Time
	runs []*ci.Run
}

// group collects the listed runs by commit, oldest first, leaving out commits first seen before floor.
func group(streams []*stream, floor time.Time) []push {
	by, seen := map[string]*push{}, map[int64]bool{}
	for _, s := range streams {
		for _, r := range s.runs {
			if seen[r.ID] {
				continue // pages shift while runs are being created
			}
			seen[r.ID] = true
			p := by[r.SHA]
			if p == nil {
				p = &push{at: r.Created}
				by[r.SHA] = p
			}
			if r.Created.Before(p.at) {
				p.at = r.Created
			}
			p.runs = append(p.runs, r)
		}
	}
	var out []push
	for _, p := range by {
		if !p.at.Before(floor) {
			out = append(out, *p)
		}
	}
	slices.SortFunc(out, func(a, b push) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.runs[0].SHA, b.runs[0].SHA)) })
	return out
}

// jobs reads the jobs of every run whose workflow could decide a push's wait.
func (c *Client) jobs(ctx context.Context, h *History, o Options) error {
	read := h.deciding(len(o.Workflows) > 0)
	var want []*ci.Run
	for _, r := range h.Runs {
		if !read[r.Path] {
			continue
		}
		if r.Conclusion == "skipped" || r.Conclusion == "action_required" && r.Attempt <= 1 { // every job was, or none has started: there is nothing to read
			r.Read = true
			continue
		}
		if j, ok := o.Cache.get(r); ok {
			r.Jobs, r.Read = j, true
			continue
		}
		want = append(want, r)
	}
	budget := o.Budget
	if budget == 0 {
		budget = mostRuns
		c.mu.Lock()
		if c.hour.limit > 0 {
			budget = max(1, min(budget, c.hour.spare()))
		}
		c.mu.Unlock()
	}
	if len(want) > budget {
		kept := h.trim(want, budget)
		want = slices.DeleteFunc(want, func(r *ci.Run) bool { return !kept[r.SHA] })
		if h.Trimmed = true; o.Budget == 0 && h.pushes() < fewestPushes {
			c.mu.Lock()
			defer c.mu.Unlock()
			return &LimitError{c.hour.left, c.hour.reset}
		}
	}
	// Read push by push, the newest first or a sample in no order of time: then stopping half-way leaves whole pushes
	// that still stand for the window.
	slices.SortStableFunc(want, func(a, b *ci.Run) int {
		if h.Sampled {
			return cmp.Compare(a.SHA, b.SHA)
		}
		return b.Created.Compare(a.Created)
	})
	var mu sync.Mutex
	done := 0
	err := c.each(ctx, len(want), func(ctx context.Context, i int) error {
		r := want[i]
		var all []ci.Job
		for page := 1; ; page++ {
			var a struct {
				Total int      `json:"total_count"`
				Jobs  []ci.Job `json:"jobs"`
			}
			if err := c.get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", h.Repo, r.ID, page), &a); err != nil {
				if status(err) == http.StatusNotFound {
					mu.Lock()
					h.Gone++
					mu.Unlock()
					return nil
				}
				return err
			}
			all = append(all, a.Jobs...)
			if len(a.Jobs) == 0 || len(all) >= a.Total {
				break
			}
		}
		if len(all) > 0 || c.clock().Sub(r.Updated) > 24*time.Hour { // GitHub lists no jobs for some failed runs; those of a new one may still come
			if err := o.Cache.put(r, all); err != nil {
				return err
			}
		}
		mu.Lock()
		defer mu.Unlock()
		r.Jobs, r.Read = all, true
		if done++; o.Progress != nil {
			o.Progress(done, len(want))
		}
		return nil
	})
	var limit *LimitError
	if !errors.As(err, &limit) {
		return err
	}
	// The hour's requests ran out half-way. The pushes read so far are enough to go by if there are a few.
	missing := map[string]bool{}
	for _, r := range want {
		if !r.Read {
			missing[r.SHA] = true
		}
	}
	h.Runs = slices.DeleteFunc(h.Runs, func(r *ci.Run) bool { return missing[r.SHA] })
	if h.pushes() < fewestPushes {
		return err
	}
	h.Trimmed = true
	h.settle()
	return nil
}

func (h *History) pushes() int {
	shas := map[string]bool{}
	for _, r := range h.Runs {
		shas[r.SHA] = true
	}
	return len(shas)
}

const (
	mostRuns     = 1500 // read in one go, unless told otherwise
	fewestPushes = 20   // worth a report when the requests run out
)

// deciding picks the workflows whose jobs are worth reading, from the run times alone.
func (h *History) deciding(all bool) map[string]bool {
	took, longest, last, pushes := map[string][]float64{}, map[string]float64{}, map[string]string{}, 0
	for _, r := range h.Runs {
		s := r.Updated.Sub(r.Created).Seconds()
		if r.Attempt > 1 || s > 6*3600 || r.Conclusion == "action_required" {
			continue // a rerun's end says nothing about the push's own wait; GitHub also touches some old runs
		}
		took[r.Path] = append(took[r.Path], s)
		if s >= longest[r.SHA] {
			longest[r.SHA], last[r.SHA] = s, r.Path
		}
	}
	var waits []float64
	ends := map[string]int{}
	for sha, s := range longest {
		waits = append(waits, s)
		ends[last[sha]]++
		pushes++
	}
	blocks, _ := h.blocks()
	read, usual := map[string]bool{}, stats.Median(waits)
	seen := map[string]bool{}
	for _, r := range h.Runs {
		p := r.Path
		if seen[p] {
			continue
		}
		seen[p] = true
		if all || blocks[p] || len(took[p]) == 0 || stats.Quantile(took[p], .9) >= usual/4 || float64(ends[p]) >= .03*float64(pushes) {
			read[p] = true
		} else {
			h.Light = append(h.Light, p)
		}
	}
	slices.Sort(h.Light)
	return read
}

// blocks returns the workflows that hold a required check. Those in sure do by what their files say. The others have a
// job that could be called anything, and only count for a check that no file explains.
func (h *History) blocks() (all, sure map[string]bool) {
	all, sure = map[string]bool{}, map[string]bool{}
	for _, want := range h.Required {
		var maybe []string
		known := false
		for p, w := range h.Workflows {
			switch holds, certain := w.Holds(want); {
			case certain:
				all[p], sure[p], known = true, true, true
			case holds:
				maybe = append(maybe, p)
			}
		}
		for _, p := range maybe {
			all[p] = all[p] || !known
		}
	}
	return
}

// Name is what a workflow calls itself.
func (h *History) Name(p string) string {
	if w := h.Workflows[p]; w != nil {
		return w.Name
	}
	return p
}

// trim drops pushes until reading the rest fits: the oldest ones, or some all along when they are a sample.
func (h *History) trim(want []*ci.Run, budget int) (kept map[string]bool) {
	cost, order := map[string]int{}, []string{}
	for _, r := range h.Runs {
		if _, seen := cost[r.SHA]; !seen {
			order = append(order, r.SHA)
			cost[r.SHA] = 0
		}
	}
	for _, r := range want {
		cost[r.SHA]++
	}
	kept = map[string]bool{}
	if h.Sampled {
		share, sum := float64(budget)/float64(len(want)), 0.0
		for _, sha := range order {
			before := int(sum)
			sum += share
			kept[sha] = int(sum) > before
		}
	} else {
		for i := len(order) - 1; i >= 0 && cost[order[i]] <= budget; i-- {
			budget -= cost[order[i]]
			kept[order[i]] = true
		}
	}
	h.Runs = slices.DeleteFunc(h.Runs, func(r *ci.Run) bool { return !kept[r.SHA] })
	h.settle()
	return
}

// pushed finds commits whose workflow a push event started too: the same work twice.
func (c *Client) pushed(ctx context.Context, h *History, streams []*stream) error {
	twice, commits := map[string]int64{}, map[string]bool{}
	for _, r := range h.Runs {
		commits[r.SHA] = true
		w := h.Workflows[r.Path]
		if w != nil && r.Event != "push" && strings.EqualFold(r.HeadRepo.FullName, h.Repo) && w.Push(r.Branch) {
			twice[r.Path] = r.WorkflowID
		}
	}
	var again []*stream
	for _, s := range streams {
		if twice[s.path] != 0 {
			again = append(again, &stream{id: s.id, path: s.path, event: "push"})
			delete(twice, s.path)
		}
	}
	created := stamp(h.From) + ".." + stamp(h.To.Add(10*time.Minute))
	return c.each(ctx, len(again), func(ctx context.Context, i int) error {
		s := again[i]
		for !s.done && s.page < 5 {
			if err := c.next(ctx, h.Repo, s, created); err != nil {
				return err
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, r := range s.runs {
			if commits[r.SHA] {
				h.Pushed[r.SHA] = append(h.Pushed[r.SHA], r)
			}
		}
		return nil
	})
}
