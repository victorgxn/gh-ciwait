// Package analyze works out how long a push to a pull request waits for CI, and what each possible change would take
// off that wait, by replaying the runs a repository already has.
package analyze

import (
	"cmp"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// Step is one step that ran, with what it is for.
type Step struct {
	Key     string // its name, without its action's version
	Kind    workflow.Kind
	Def     *workflow.Step // nil when the file doesn't say
	Seconds float64        // of its job that went on it; steps that ran at the same time share theirs out
	Most    float64        // what the job would save without it: less than Seconds when another step ran beside it
	Beside  bool           // it ran while later steps did
}

// Node is one job of a push. Its times are seconds since the push's first run was created.
type Node struct {
	Job                *ci.Job
	Run                *ci.Run
	Def                *workflow.Job // nil when the workflow file doesn't say which job this is
	ID                 string        // "ci.yml/test": the same for every matrix leg
	Needs              []int         // the jobs of this push it waited for
	Origin             float64       // when its run was created
	Queued, Start, End float64
	Waited             bool   // the merge waits for it
	Counts             bool   // or for a check that needs it
	Echo               bool   // it failed, but only to say how the ones before it ended
	Steps              []Step // nil when GitHub lists none for it
}

// Name is the job's name as GitHub shows it.
func (n *Node) Name() string {
	if n.Job == nil {
		return n.Run.Name
	}
	return n.Job.Name
}

// title names every matrix job of a definition together, as the file does.
func (n *Node) title() string { return titled(n.Def, n.Name()) }

func titled(def *workflow.Job, shown string) string {
	if def != nil && def.Matrix && !def.Unread {
		return strings.ReplaceAll(def.ID, "/", " / ")
	}
	return shown
}

// naming returns what to call each job, given what it calls itself: its workflow's name goes in front where the jobs of
// several workflows go by the same.
func naming(h *github.History, ps []*Push, of func(*Node) string) func(*Node) string {
	in := map[string]map[string]bool{} // name -> the workflows that have it
	for _, p := range ps {
		for i := range p.Nodes {
			if n := &p.Nodes[i]; n.Job != nil {
				if in[of(n)] == nil {
					in[of(n)] = map[string]bool{}
				}
				in[of(n)][n.Run.Path] = true
			}
		}
	}
	return func(n *Node) string {
		if n.Job != nil && len(in[of(n)]) > 1 {
			return h.Name(n.Run.Path) + " / " + of(n)
		}
		return of(n)
	}
}

// called reports whether a job goes by a name: GitHub's, the file's, or either with its workflow's in front.
func (n *Node) called(name string, h *github.History) bool {
	return n.Job != nil && slices.ContainsFunc([]string{name, strings.TrimPrefix(name, h.Name(n.Run.Path)+" / ")}, func(s string) bool {
		return s == n.Job.Name || s == n.title() || n.Def != nil && s == n.Def.ID
	})
}

// Seconds is how long the job held its machine.
func (n *Node) Seconds() float64 { return n.End - n.Start }

// of returns the seconds of the job's steps that match.
func (n *Node) of(match func(*Step) bool) (t float64) {
	for i := range n.Steps {
		if match(&n.Steps[i]) {
			t += n.Steps[i].Seconds
		}
	}
	return
}

// State is how a push's first attempt ended.
type State uint8

const (
	Green     State = iota
	Cancelled       // stopped, usually by a newer push
	Red             // a check it waits for failed
	Blank           // a run never started a job; it ends as failed when its pull request closes
	Held            // waited for an approval or a concurrency group before anything ran
)

// Push is one commit pushed to a pull request, with the first attempt of every workflow it started.
type Push struct {
	SHA, Branch, Repo string
	Unit              string // pushes with the same one share their code, and so their times: see units
	At                time.Time
	Runs              []*ci.Run
	Nodes             []Node  // in the order they were queued, so a job comes after those it needs
	Wait              float64 // when the last check it waits for ended
	State             State
	Marred            []string // workflows too short to matter for the wait that failed: the push is red, and its times still count
}

const (
	together = 2 * time.Minute // runs created this close to the first belong to the push; later ones to a label or an edit
	held     = 600             // seconds before a run's first job is queued; no scheduler takes this long
	slack    = 2               // seconds; GitHub rounds times to whole seconds
	handover = 10              // seconds from a job's end to the queueing of those that need it; GitHub seldom takes over 2
	gap      = 60              // seconds without a reason before a job is queued, past which the times are asked for one
)

// pushes builds the finished pushes of a history, oldest first. waited lists the checks a merge waits for; with none
// it waits for every job. unfinished counts the pushes left out because something is still running.
func pushes(h *github.History, waited map[string]bool) (out []*Push, unfinished int) {
	by, open := map[string]*Push{}, map[string]time.Time{}
	for _, r := range h.Unfinished {
		if at, ok := open[r.SHA]; !ok || r.Created.Before(at) {
			open[r.SHA] = r.Created
		}
	}
	overdue(h)
	gates := map[string]*gate{}
	for file, w := range h.Workflows {
		gates[file] = newGate(w, waited)
	}
	for _, r := range h.Runs {
		p := by[r.SHA]
		if p == nil {
			p = &Push{SHA: r.SHA, Branch: r.Branch, Repo: r.HeadRepo.FullName, At: r.Created}
			by[r.SHA] = p
			out = append(out, p)
		}
		if r.Created.Sub(p.At) > together {
			continue
		}
		if strings.HasPrefix(p.Branch, "refs/pull/") { // GitHub's own scan came first
			p.Branch = r.Branch
		}
		if k := slices.IndexFunc(p.Runs, func(o *ci.Run) bool { return o.Path == r.Path }); k < 0 {
			p.Runs = append(p.Runs, r)
		} else if p.Runs[k].Conclusion == "cancelled" {
			p.Runs[k] = r // opening a pull request and labelling it start it twice, and the first gives way to the second
		}
	}
	kept := out[:0]
	for _, p := range out {
		at, running := open[p.SHA]
		delete(open, p.SHA)
		if running && at.Sub(p.At) <= together {
			unfinished++
			continue
		}
		for _, r := range p.Runs {
			if gates[r.Path] == nil {
				gates[r.Path] = newGate(&workflow.Workflow{}, waited)
			}
			p.add(h, r, gates[r.Path])
		}
		p.link()
		kept = append(kept, p)
	}
	units(h, kept)
	return kept, unfinished + len(open)
}

const longest = 360 // minutes; GitHub's limit for a job whose file sets none

// overdue marks the jobs that ran out of time. GitHub lists them as cancelled, like those that somebody stopped.
func overdue(h *github.History) {
	for _, r := range h.Runs {
		for i := range r.Jobs {
			j := &r.Jobs[i]
			if j.Conclusion != "cancelled" {
				continue
			}
			limit := float64(longest)
			if w := h.Workflows[r.Path]; w != nil {
				if d := w.Job(j.Name); d != nil && d.Limited {
					limit = d.Limit
				}
			}
			if limit > 0 && j.Seconds() >= 60*limit {
				j.Conclusion = "timed_out"
			}
		}
	}
}

// units tells which pushes say much the same thing: those to one branch, or a merge queue's builds of one pull request.
// On the default branch each is another change, and where hardly any branches are used, only their days are left to tell
// apart.
func units(h *github.History, ps []*Push) {
	seen := map[string]bool{}
	for _, p := range ps {
		if p.Unit = p.Repo + ":" + p.Branch; p.Branch == h.DefaultBranch && p.Repo == h.Repo {
			p.Unit = p.SHA
		} else if pull := queued.FindString(p.Branch); pull != "" {
			p.Unit = pull
		}
		seen[p.Unit] = true
	}
	for _, p := range ps {
		if len(seen) < 5 {
			p.Unit += p.At.UTC().Format(" Jan 2")
		}
	}
}

// gate is what a merge waits for in one workflow.
type gate struct {
	w      *workflow.Workflow
	waited map[string]bool            // names of the required checks; empty when every job counts
	held   []string                   // the ones this workflow reports
	needs  map[string][]string        // of every definition
	above  map[string]map[string]bool // what a definition needs, what that needs, and so on
}

func newGate(w *workflow.Workflow, waited map[string]bool) *gate {
	g := &gate{w: w, waited: waited, needs: map[string][]string{}, above: map[string]map[string]bool{}}
	for i := range w.Jobs {
		g.needs[w.Jobs[i].ID] = w.Jobs[i].Needs
	}
	for name := range waited {
		if w.Job(name) != nil {
			g.held = append(g.held, name)
		}
	}
	return g
}

// upstream lists the definitions that the job shown under a name needs, directly or not.
func (g *gate) upstream(name string) map[string]bool {
	j := g.w.Job(name)
	if j == nil {
		return nil
	}
	if g.above[j.ID] == nil {
		out := map[string]bool{}
		for next := slices.Clone(j.Needs); len(next) > 0; next = next[1:] {
			if !out[next[0]] {
				out[next[0]] = true
				next = append(next, g.needs[next[0]]...)
			}
		}
		g.above[j.ID] = out
	}
	return g.above[j.ID]
}

// waits reports whether a merge waits for a job.
func (g *gate) waits(j *ci.Job) bool {
	return len(g.waited) == 0 || g.waited[j.Name] || g.waited[workflow.CodeQL] && scans(j)
}

// scans reports whether a job sends results to CodeQL's own check, which passes when the last of them has.
func scans(j *ci.Job) bool {
	return slices.ContainsFunc(j.Steps, func(s ci.Step) bool {
		return s.Name == "Perform CodeQL Analysis" || strings.HasPrefix(s.Name, "Run github/codeql-action/analyze@")
	})
}

// counts reports whether a merge waits for a job or for one that needs it.
func (g *gate) counts(j *ci.Job, def *workflow.Job) bool {
	return g.waits(j) || def != nil && slices.ContainsFunc(g.held, func(name string) bool { return g.upstream(name)[def.ID] })
}

func fate(j *ci.Job) State {
	switch {
	case j.Failed():
		return Red
	case j.Conclusion == "cancelled":
		return Cancelled
	}
	return Green
}

// before returns how the jobs that the one shown under a name needs ended, directly or not: red when one failed by
// itself, and cancelled when what failed only says that a newer push stopped the others.
func (g *gate) before(jobs []ci.Job) func(name string) State {
	ended, name := map[string]State{}, map[string]string{} // by definition: the worst of its jobs, and what one is called
	for i := range jobs {
		if s := fate(&jobs[i]); s != Green {
			if d := g.w.Job(jobs[i].Name); d != nil {
				ended[d.ID], name[d.ID] = max(ended[d.ID], s), jobs[i].Name
			}
		}
	}
	first := map[string]bool{} // these had nothing wrong before them
	for id := range ended {
		first[id] = true
		for up := range g.upstream(name[id]) {
			first[id] = first[id] && ended[up] == Green
		}
	}
	return func(name string) (s State) {
		if len(ended) > 0 {
			for id := range g.upstream(name) {
				if ended[id] == Red && first[id] {
					return Red
				} else if ended[id] != Green {
					s = Cancelled
				}
			}
		}
		return
	}
}

// state is how a run's first attempt left the checks that a merge waits for. A check ends as the jobs before it did when
// it only sums them up, or was skipped because one of them failed: GitHub lists that one as skipped, not as failed.
func (g *gate) state(r *ci.Run, jobs []ci.Job, before func(string) State) (worst State) {
	if r.Attempt == 1 && r.Conclusion == "success" { // what failed was allowed to: `continue-on-error`
		if len(g.waited) == 0 {
			return Green
		}
		before = func(string) State { return Green }
	}
	ran := map[string]bool{}
	for i := range jobs {
		j := &jobs[i]
		if !g.waits(j) {
			continue
		}
		s := fate(j)
		if s == Red && before(j.Name) == Cancelled {
			s = Cancelled // a newer push stopped the tests, and `if: always()` had this one say that they didn't pass
		}
		worst, ran[j.Name] = max(worst, s), j.Conclusion != "skipped"
	}
	for _, name := range g.held {
		if !ran[name] {
			worst = max(worst, before(name))
		}
	}
	return
}

// add places a run's first attempt on the push's clock.
func (p *Push) add(h *github.History, r *ci.Run, g *gate) {
	origin := r.Created.Sub(p.At).Seconds()
	if !r.Read {
		if len(g.waited) > 0 {
			return
		}
		// Too short to decide the wait, so only its end matters. A rerun's end isn't the push's, and GitHub touches
		// some old runs long after they finish.
		if took := r.Updated.Sub(r.Created).Seconds(); r.Attempt == 1 && took < 6*3600 && r.Conclusion != "action_required" {
			p.Nodes = append(p.Nodes, Node{Run: r, ID: path.Base(r.Path), Origin: origin, Queued: origin, Start: origin, End: origin + took, Waited: true, Counts: true})
		}
		if r.Attempt > 1 || r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "startup_failure" {
			p.Marred = append(p.Marred, h.Name(r.Path))
		}
		return
	}
	if len(r.Jobs) == 0 {
		switch r.Conclusion {
		case "action_required":
			p.State = Held
		case "cancelled":
			p.State = max(p.State, Cancelled)
		case "failure", "startup_failure", "timed_out":
			p.State = max(p.State, Blank)
		}
		return
	}
	first := r.First()
	if len(first) == 0 { // it waited for an approval, which starts it as a second attempt
		p.State = Held
		return
	}
	before := g.before(first)
	p.State = max(p.State, g.state(r, first, before))
	for i := range first {
		j := &first[i]
		if !j.Ran() {
			continue
		}
		n := Node{Job: j, Run: r, Def: g.w.Job(j.Name), Waited: g.waits(j), Origin: origin, Queued: j.Created.Sub(p.At).Seconds(), Start: j.Start.Sub(p.At).Seconds(), End: j.End.Sub(p.At).Seconds()}
		n.Queued, n.End = min(n.Queued, n.Start), max(n.Start, n.End) // the clocks behind these times can be a second apart
		n.Counts, n.Echo = g.counts(j, n.Def), j.Failed() && before(j.Name) != Green
		if n.Echo && n.Def != nil && len(n.Def.Reads) == 0 {
			if step, kind := n.failed(); kind.Check() || kind == workflow.Build {
				d, _ := n.Def.Step(step)
				n.Echo = d == nil || d.Uses == "" && trivial.MatchString(d.Run)
			}
		}
		n.ID = path.Base(r.Path) + "/" + j.Name
		if n.Def != nil && !n.Def.Unread { // the jobs of a workflow that couldn't be read share one definition
			n.ID = path.Base(r.Path) + "/" + n.Def.ID
		}
		n.Steps = steps(j, n.Def)
		p.Nodes = append(p.Nodes, n)
	}
}

// steps lists what a job's time went on.
func steps(j *ci.Job, def *workflow.Job) (out []Step) {
	var all []Step
	var at []span
	seen := map[string]int{}
	for _, s := range j.Steps {
		if !s.Ran() {
			continue
		}
		d, kind := def.Step(s.Name)
		k := workflow.StepKey(s.Name)
		if seen[k]++; seen[k] > 1 {
			k += " (again)"
		}
		all = append(all, Step{Key: k, Kind: kind, Def: d})
		// Some runners start on the first steps before GitHub counts the job as started.
		from := min(max(0, s.Start.Sub(j.Start).Seconds()), j.Seconds())
		x := span{from: from, to: max(from, min(s.End.Sub(j.Start).Seconds(), j.Seconds())), idle: s.Name == workflow.Group}
		if d != nil {
			x.id, x.of, x.beside, x.idle, x.stops = d.ID, d.For, d.Background, x.idle || d.Idle, d.Stops
		}
		at = append(at, x)
	}
	divide(all, at, j.Seconds())
	for i := range all {
		if !at[i].idle {
			out = append(out, all[i])
		}
	}
	return
}

// span is when a step ran, in seconds since its job started.
type span struct {
	from, to float64
	beside   bool // the job went on to other steps while it ran
	idle     bool // it only waited for those, or stopped them
	stops    bool
	id       string
	of       []string // the ones it waited for or stopped; empty for all
}

// divide gives every second of a job to one step, so that they never add up to more than the job, and works out what
// the job would save without each. Both are simple until `background` or `parallel` makes steps overlap.
func divide(steps []Step, at []span, total float64) {
	apart := true
	for i := range at {
		later, over := false, false
		for k := range at {
			if k != i && at[k].from < at[i].to && at[i].from < at[k].to {
				later, over = later || k > i && !at[k].idle, true
			}
		}
		// The file may not say it, or not say it any more: it is today's, and the run may be older.
		at[i].beside = !at[i].idle && (later || at[i].beside && over)
		steps[i].Beside = at[i].beside
		apart = apart && !over && !at[i].idle
	}
	if apart {
		for i, s := range at {
			steps[i].Seconds, steps[i].Most = s.to-s.from, s.to-s.from
		}
		return
	}
	var edges []float64
	for i, s := range at {
		edges = append(edges, s.from, s.to)
		if !s.idle {
			steps[i].Most = total - without(i, at, total)
		}
	}
	slices.Sort(edges)
	edges = slices.Compact(edges)
	for e := 0; e+1 < len(edges); e++ {
		if i := owner(at, edges[e], edges[e+1]); i >= 0 {
			steps[i].Seconds += edges[e+1] - edges[e]
		}
	}
}

// owner says which step a stretch of a job went on: the one in the job's own line of steps. While that line stands
// still, it is the one it stands still for, which ends just before the line goes on. A server started for the tests
// goes on for longer.
func owner(at []span, from, to float64) int {
	resumes := math.Inf(1)
	for _, s := range at {
		if !s.beside && !s.idle && s.from >= to {
			resumes = min(resumes, s.from)
		}
	}
	best := -1
	for i, s := range at {
		if s.idle || s.from > from || s.to < to {
			continue
		}
		if !s.beside {
			return i
		}
		if best < 0 {
			best = i
		} else if late, was := s.to > resumes, at[best].to > resumes; was && !late || was == late && s.to > at[best].to {
			best = i
		}
	}
	return best
}

// without replays a job with one step that takes no time, and returns when it would end. With no such step, it is when
// the job did end.
func without(x int, at []span, total float64) float64 {
	was, now := 0.0, 0.0 // how far the job's own line had come, then and in the replay
	ends, open := make([]float64, len(at)), []int{}
	wait := func(until float64, of []string) {
		done, end := was, now
		open = slices.DeleteFunc(open, func(k int) bool {
			if at[k].to > until || len(of) > 0 && !slices.Contains(of, at[k].id) {
				return false // it goes on beside what comes next
			}
			done, end = max(done, at[k].to), max(end, ends[k])
			return true
		})
		was, now = max(until, done), end+max(0, until-done)
	}
	for i, s := range at {
		took := s.to - s.from
		if i == x {
			took = 0
		}
		begins := now + max(0, s.from-was)
		switch {
		case s.stops: // what it stops would have gone on for as long as needed
			open = slices.DeleteFunc(open, func(k int) bool { return slices.Contains(s.of, at[k].id) })
			was, now = s.to, begins+took
		case s.idle:
			wait(s.to, s.of)
		case s.beside:
			ends[i] = begins + took
			open = append(open, i)
		default:
			was, now = s.to, begins+took
		}
	}
	wait(total, nil)
	return now
}

// link connects each job to the ones it needs. The file is today's and the run may be older, so a need only counts
// when the times agree: the job was queued after the needed one ended. And when a job was queued late for no reason that
// the file shows, but right after another one ended, it needed that one then.
func (p *Push) link() {
	slices.SortStableFunc(p.Nodes, func(a, b Node) int { return cmp.Or(cmp.Compare(a.Queued, b.Queued), cmp.Compare(a.End, b.End)) })
	for i := range p.Nodes {
		n := &p.Nodes[i]
		if n.Waited {
			p.Wait = max(p.Wait, n.End)
		}
		last := -1
		for k := range i {
			o := &p.Nodes[k]
			if o.Run != n.Run || o.Job == nil || o.End > n.Queued+slack {
				continue
			}
			if n.Def != nil && o.Def != nil && slices.Contains(n.Def.Needs, o.Def.ID) {
				n.Needs = append(n.Needs, k)
			}
			if last < 0 || o.End > p.Nodes[last].End {
				last = k
			}
		}
		if last >= 0 && n.Queued-p.ready(n) > gap && n.Queued-p.Nodes[last].End <= handover {
			n.Needs = append(n.Needs, last)
		}
	}
	for i := range p.Nodes {
		if n := &p.Nodes[i]; n.Queued-p.ready(n) > held {
			p.State = Held
		}
	}
}

// ready is when everything a job needs had ended.
func (p *Push) ready(n *Node) float64 {
	t := n.Origin
	for _, k := range n.Needs {
		t = max(t, p.Nodes[k].End)
	}
	return t
}

// Change is something that could be different. Each part may be nil.
type Change struct {
	Cut  func(*Node) float64      // seconds taken off the job's own time
	Wait func(*Node) float64      // seconds taken off its wait for a machine
	Free func(n, need *Node) bool // it no longer waits for this one
}

// all puts changes together, as if every one of them had been made.
func all(cs []*Change) Change {
	return Change{
		Cut: func(n *Node) (t float64) {
			for _, c := range cs {
				if c.Cut != nil {
					t += max(0, c.Cut(n))
				}
			}
			return
		},
		Wait: func(n *Node) (t float64) {
			for _, c := range cs {
				if c.Wait != nil {
					t = max(t, c.Wait(n))
				}
			}
			return
		},
		Free: func(n, need *Node) bool {
			return slices.ContainsFunc(cs, func(c *Change) bool { return c.Free != nil && c.Free(n, need) })
		},
	}
}

// frees reports whether a job no longer waits for another.
func (c *Change) frees(n, need *Node) bool { return c.Free != nil && c.Free(n, need) }

// after returns when a job would end with a change, if what it waits for ended at was and would now end at now.
func (n *Node) after(was, now float64, c *Change) float64 {
	lag, wait, run := max(0, n.Queued-was), n.Start-n.Queued, n.Seconds()
	if c.Wait != nil {
		wait -= min(wait, max(0, c.Wait(n)))
	}
	if c.Cut != nil {
		run -= min(run, max(0, c.Cut(n)))
	}
	return now + lag + wait + run
}

// replay returns when each job would have ended with a change. Everything the change doesn't touch keeps the time it
// took.
func (p *Push) replay(c Change) []float64 {
	end := make([]float64, len(p.Nodes))
	for i := range p.Nodes {
		n := &p.Nodes[i]
		now := n.Origin
		for _, k := range n.Needs {
			if !c.frees(n, &p.Nodes[k]) {
				now = max(now, end[k])
			}
		}
		end[i] = n.after(p.ready(n), now, &c)
	}
	return end
}

// Saved replays the push with a change and returns how much sooner its last check would have ended. The replay with no
// change gives exactly the wait that was seen.
func (p *Push) Saved(c Change) float64 {
	last := 0.0
	for i, e := range p.replay(c) {
		if p.Nodes[i].Waited {
			last = max(last, e)
		}
	}
	if saved := p.Wait - last; math.Abs(saved) > 1e-6 {
		return saved
	}
	return 0
}

// chain walks back from the check that ends last to the start of the push, given when each job ends: the jobs that
// decide the wait, last first.
func (p *Push) chain(end []float64, c Change) (out []int) {
	at := -1
	for i := range p.Nodes {
		if p.Nodes[i].Waited && (at < 0 || end[i] > end[at]) {
			at = i
		}
	}
	for at >= 0 {
		n := &p.Nodes[at]
		out = append(out, at)
		prev, ready := -1, n.Origin
		for _, k := range n.Needs {
			if end[k] > ready && !c.frees(n, &p.Nodes[k]) {
				prev, ready = k, end[k]
			}
		}
		at = prev
	}
	return
}

// along returns when a chain of jobs would end with a change, if nothing else ran beside it.
func (p *Push) along(chain []int, c Change) (end float64) {
	for i := len(chain) - 1; i >= 0; i-- {
		n := &p.Nodes[chain[i]]
		now := n.Origin
		if i+1 < len(chain) && !c.frees(n, &p.Nodes[chain[i+1]]) {
			now = max(now, end)
		}
		end = n.after(p.ready(n), now, &c)
	}
	return
}

// Part is something a wait is made of.
type Part string

const (
	PartQueue   Part = "waiting for a machine"
	PartBetween Part = "between jobs"
	PartSetup   Part = "setup"
	PartBuild   Part = "builds"
	PartTest    Part = "tests"
	PartLint    Part = "lint and types"
	PartWork    Part = "other steps"
	PartPost    Part = "clean-up"
	PartOther   Part = "not itemised"
)

var partOf = map[workflow.Kind]Part{workflow.Setup: PartSetup, workflow.Build: PartBuild, workflow.Test: PartTest,
	workflow.Lint: PartLint, workflow.Work: PartWork, workflow.Post: PartPost}

// Path walks back from the check that ended last to the start of the push: the chain of jobs that decided the wait,
// last first, and what its time went on. The parts add up to the wait.
func (p *Push) Path() (chain []int, parts map[Part]float64) {
	end := make([]float64, len(p.Nodes))
	for i := range p.Nodes {
		end[i] = p.Nodes[i].End
	}
	parts, chain = map[Part]float64{}, p.chain(end, Change{})
	for i, at := range chain {
		n := &p.Nodes[at]
		listed := 0.0
		for _, s := range n.Steps {
			parts[partOf[s.Kind]] += s.Seconds
			listed += s.Seconds
		}
		parts[PartOther] += n.Seconds() - listed
		parts[PartQueue] += n.Start - n.Queued
		if i+1 < len(chain) {
			parts[PartBetween] += n.Queued - end[chain[i+1]]
		} else {
			parts[PartBetween] += n.Queued
		}
	}
	return chain, parts
}

// waits tells which checks a merge waits for: the required ones, if the pushes really run them.
func waits(h *github.History) map[string]bool {
	if len(h.Required) == 0 {
		return nil
	}
	want, commits, with := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range h.Required {
		want[r] = true
	}
	for _, r := range h.Runs {
		commits[r.SHA] = true
		for i := range r.Jobs {
			if j := &r.Jobs[i]; want[j.Name] || want[workflow.CodeQL] && scans(j) {
				with[r.SHA] = true
			}
		}
	}
	if 2*len(with) < len(commits) {
		return nil // required by something else than these workflows
	}
	return want
}
