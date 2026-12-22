package analyze

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/stats"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// Basis says how far to trust a saving.
type Basis string

const (
	Seen   Basis = "seen"   // pushes in this history already ran that fast
	Likely Basis = "likely" // worked out from the times seen; the change itself hasn't been tried
	UpTo   Basis = "up to"  // the most it could be; nobody knows the real figure until it is tried
)

// weight orders findings by what they can be expected to bring, not by the largest number.
func (b Basis) weight() float64 { return map[Basis]float64{Seen: 1, Likely: .7, UpTo: .4}[b] }

// Finding is one thing worth changing.
type Finding struct {
	ID    string   `json:"id"` // the kind of problem, stable between versions
	Title string   `json:"title"`
	Why   []string `json:"why"` // what the runs show
	Fix   string   `json:"fix"`
	Patch string   `json:"patch,omitempty"` // YAML to add
	File  string   `json:"file,omitempty"`
	Line  int      `json:"line,omitempty"`
	Job   string   `json:"job,omitempty"`
	Step  string   `json:"step,omitempty"`
	Basis Basis    `json:"basis"`

	Saves   float64 `json:"saves_seconds,omitempty"`   // off the wait of a push it touches, on average
	Touches float64 `json:"touches_share,omitempty"`   // of the pushes, 0 to 1
	Weekly  float64 `json:"weekly_seconds,omitempty"`  // waiting it takes off a week, all pushes together
	Minutes float64 `json:"monthly_minutes,omitempty"` // machine time it frees in a month; below zero when it needs more
	Dollars float64 `json:"monthly_usd,omitempty"`

	Strong   bool      `json:"strong"`         // big enough to act on
	Open     bool      `json:"open,omitempty"` // it was still so at the last push
	Since    time.Time `json:"since,omitzero"` // only the pushes from here on count: it was different before
	Examples []string  `json:"examples,omitempty"`
	Parts    []Finding `json:"parts,omitempty"` // changes that bring this only together; their own figures are for each alone

	change *Change
	order  float64
	key    string   // what it is about: a cause gives at most one finding for each
	groups []string // the ids of its jobs; none when it is about the machines
	claims []string // the steps it explains, which later causes leave alone
	whom   bool     // it is about which pushes its jobs run for, not about how long they take
}

// Share is one line of a breakdown.
type Share struct {
	Name    string  `json:"name"`
	Share   float64 `json:"share"`
	Seconds float64 `json:"seconds,omitempty"`
	Dollars float64 `json:"monthly_usd,omitempty"`
}

// Report is what a repository's pushes say about its CI.
type Report struct {
	Repo          string    `json:"repo"`
	DefaultBranch string    `json:"default_branch"`
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`

	Pushes    int     `json:"pushes"`
	Sampled   bool    `json:"sampled"` // spread over the window, with other pushes between them
	PerWeek   float64 `json:"pushes_per_week"`
	Green     int     `json:"green"` // on the first attempt
	Red       int     `json:"red"`
	Cancelled int     `json:"cancelled"`
	Held      int     `json:"held"`  // for an approval or by a concurrency group
	Blank     int     `json:"blank"` // a run never started a job
	Idle      int     `json:"idle"`  // none of the jobs a merge waits for ran
	Blame     *Blame  `json:"red_because,omitempty"`

	Changed  *Changed `json:"changed,omitempty"`   // the wait, its parts and the findings are from after this
	Bursts   []Burst  `json:"bursts,omitempty"`    // and leave these out
	Median   float64  `json:"wait_median_seconds"` // over the green pushes
	P90      float64  `json:"wait_p90_seconds"`
	WaitsFor []string `json:"required_checks,omitempty"` // empty when a push waits for every job
	Parts    []Share  `json:"wait_parts"`
	Last     []Share  `json:"last_jobs"` // which job ends last, and how often

	Minutes  float64  `json:"monthly_minutes"` // billed, every attempt
	Dollars  float64  `json:"monthly_usd"`
	Free     bool     `json:"free"` // public, on standard runners only
	Machines []Share  `json:"machines"`
	Unpriced []string `json:"unpriced_runners,omitempty"`

	Findings []Finding `json:"findings"`
	Together *Together `json:"together,omitempty"`
	Notes    []string  `json:"notes,omitempty"`
}

// Changed is the last time that something which decided the wait changed for good. What follows it is what a repository
// runs today, and only there does it show what to change next.
type Changed struct {
	At     time.Time `json:"at"`
	What   []string  `json:"what"` // the jobs, or steps of jobs, that changed
	Before float64   `json:"wait_median_seconds_before"`
	Green  int       `json:"green_since"`
}

// Together is the wait after the first findings are all fixed. Savings overlap, so they are replayed together and
// never added up.
type Together struct {
	Findings []int     `json:"findings"`       // their places in the list, from 1
	Since    time.Time `json:"since,omitzero"` // both medians are over the pushes from here on
	Before   float64   `json:"wait_before_seconds"`
	Median   float64   `json:"wait_median_seconds"`
}

// group is one job definition with every run of it.
type group struct {
	id, name string
	def      *workflow.Job
	wf       *workflow.Workflow
	nodes    []*Node
	pushes   []*Push // the push of each node
}

// runs calls f for each of the group's jobs that ended well: a job that failed stopped early.
func (g *group) runs(f func(*Node)) {
	for _, n := range g.nodes {
		if n.Job != nil && n.Job.OK() {
			f(n)
		}
	}
}

type view struct {
	h      *github.History
	since  time.Time // zero for the whole window
	ps     []*Push
	green  []*Push
	usual  float64 // the median wait
	weekly float64 // a sum over ps times this is a week's
	groups []*group
	recast []recast // what today's files no longer do as the first pushes did
	prices Prices
	taken  map[string]bool // steps that a finding explains

	broke   []*outage
	why     map[verdict]cause // what each job that failed by itself failed for
	because map[*Push]cause   // and each red push

	bad  *Burst // the clearest one
	past []past // what decided the wait until something changed it

	made   []*Change       // changes to take for granted
	chains map[*Push][]int // if set, only these jobs of each push count, as if nothing ran beside them
}

// recast is something that the files changed during the window.
type recast struct {
	id, what string
	at       time.Time
	cost     Change // what it took of the wait until then
	split    bool   // the job is still there: it got a matrix
}

// past is something that was worth changing, and was changed.
type past struct {
	what string
	at   time.Time
	left bool // some of it is still worth changing
	how  how
}

// how a change was noticed, the surest way first.
type how uint8

const (
	inFile  how = iota // today's file says so
	inTime             // the job or step takes less time
	inShare            // it takes less of the wait: something else changed
)

const month = 52.0 / 12 // weeks

// Rank measures how long pushes wait and what to change first.
func Rank(h *github.History, prices Prices) *Report {
	waited := waits(h)
	ps, unfinished := pushes(h, waited)
	all := &view{h: h, ps: ps, prices: prices, taken: map[string]bool{}}
	all.measure()
	all.gather()
	rep := &Report{Repo: h.Repo, DefaultBranch: h.DefaultBranch, From: h.From, To: h.To, Pushes: len(ps), Sampled: h.Sampled, PerWeek: h.PerWeek}
	if waited != nil {
		absent := all.elsewhere()
		rep.WaitsFor = slices.DeleteFunc(sorted(waited), func(w string) bool { return slices.Contains(absent, w) })
	}

	for _, p := range ps {
		switch {
		case p.State == Held:
			rep.Held++
		case p.State == Blank:
			rep.Blank++
		case p.State == Red || p.State == Green && p.Wait > 0 && len(p.Marred) > 0:
			rep.Red++
		case p.State == Cancelled:
			rep.Cancelled++
		case p.Wait == 0:
			rep.Idle++
		default:
			rep.Green++
		}
	}

	if b := all.blame(); *b != (Blame{}) {
		rep.Blame = b
	}

	v := all
	for range 5 { // setting something apart can bring out something else
		v.search(nil)
		if v.bad != nil {
			rep.Bursts = append(rep.Bursts, *v.bad)
			v = v.without(v.bad)
		} else if c := v.turn(); c != nil && rep.Changed == nil {
			rep.Changed, v = c, v.from(c.At)
		} else {
			break
		}
		v.gather()
	}
	rep.Findings = v.level(v.search(all.slower(v)))
	for _, cause := range []func() []Finding{all.everyone, all.machinesLost, all.flaky, all.lintRed, all.updates, all.hangs, all.superseded, all.rebuilt, all.twice, all.tiny} {
		rep.Findings = append(rep.Findings, cause()...)
	}
	var wait []float64
	for _, p := range v.green {
		wait = append(wait, p.Wait)
	}
	rep.Median, rep.P90 = v.usual, stats.Quantile(wait, .9)
	v.shares(rep)
	all.machines(rep)
	v.sort(rep)
	v.notes(rep, unfinished)
	return rep
}

// measure picks the pushes whose wait counts.
func (v *view) measure() {
	var wait []float64
	for _, p := range v.ps {
		if p.State == Green && p.Wait > 0 {
			v.green, wait = append(v.green, p), append(wait, p.Wait)
		}
	}
	v.usual, v.weekly = stats.Median(wait), v.h.PerWeek/float64(max(1, len(v.ps)))
}

// from returns a view of the pushes since a moment.
func (v *view) from(at time.Time) *view {
	return v.only(at, func(p *Push) bool { return !p.At.Before(at) })
}

// without returns a view that leaves a burst's pushes out.
func (v *view) without(b *Burst) *view {
	return v.only(v.since, func(p *Push) bool { return !b.hit(p) })
}

func (v *view) only(since time.Time, keep func(*Push) bool) *view {
	w := &view{h: v.h, since: v.since, prices: v.prices, taken: v.taken, why: v.why, because: v.because, made: v.made, chains: v.chains}
	if since.After(w.since) {
		w.since = since
	}
	for _, p := range v.ps {
		if keep(p) {
			w.ps = append(w.ps, p)
		}
	}
	w.measure()
	return w
}

// search looks for every cause that a replay can put a figure on, after the ones already found.
func (v *view) search(found []Finding) (out []Finding) {
	v.taken, v.past, v.bad = map[string]bool{}, nil, nil
	keep := func(f Finding) {
		if out = append(out, f); v.matters(&f) {
			for _, c := range f.claims {
				v.taken[c] = true
			}
		}
	}
	for _, f := range found {
		keep(f)
	}
	for _, cause := range []func(*view) []Finding{(*view).misses, (*view).serial, (*view).uneven, (*view).long, (*view).legs, (*view).needs, (*view).docs, (*view).strangers, (*view).queue} {
		for _, f := range v.present(cause, nil) {
			rival := func(o Finding) bool { // a small gain on the same step
				return o.ID != "slower" && !v.matters(&o) && slices.ContainsFunc(o.claims, func(c string) bool { return slices.Contains(f.claims, c) })
			}
			if !slices.ContainsFunc(out, func(o Finding) bool { return rival(o) && o.order >= f.order }) {
				out = slices.DeleteFunc(out, rival)
				keep(f)
			}
		}
	}
	for _, r := range v.recast {
		if f := (Finding{Basis: UpTo}); v.saves(&f, r.cost) && v.matters(&f) {
			left := !r.split || slices.ContainsFunc(out, func(f Finding) bool { return slices.Contains(f.groups, r.id) })
			v.past = append(v.past, past{r.what, r.at, left, inFile})
		}
	}
	return
}

// some are the findings about which pushes a job runs for, or on which systems, and not about how long it takes.
var some = map[string]bool{"slow-leg": true, "docs-only": true, "other-folder": true}

// level looks for jobs that end at about the same time. Making one of them shorter only leaves the others, so a change
// to one says little of what it is worth: it takes a change to each. They are found one at a time, by what each would
// bring if nothing ran beside the jobs that decide the wait once the ones before it are made. The changes that bring
// more this way, each, than any of them alone take the place of those in found.
func (v *view) level(found []Finding) []Finding {
	w, name := *v, map[string]string{}
	for _, g := range v.groups {
		name[g.id] = g.name
	}
	var set []Finding
	var jobs []string // the one each of them is about
	for len(set) < 4 {
		w.made, w.chains = nil, map[*Push][]int{}
		for i := range set {
			w.made = append(w.made, set[i].change)
		}
		for _, p := range v.ps {
			c := all(w.made)
			w.chains[p] = p.chain(p.replay(c), c)
		}
		next := -1
		more := w.search(slices.Clone(set))[len(set):]
		for i := range more {
			f := &more[i]
			if len(f.groups) == 0 || some[f.ID] || !w.matters(f) || slices.ContainsFunc(set, func(s Finding) bool { return s.same(f) }) {
				continue
			}
			if next < 0 || f.order > more[next].order {
				next = i
			}
		}
		if next < 0 {
			break
		}
		f, on := more[next], map[string]int{}
		for _, p := range v.green {
			for i, at := range w.chains[p] {
				n := &p.Nodes[at]
				if f.change.Cut != nil && f.change.Cut(n) > 0 || i+1 < len(w.chains[p]) && f.change.frees(n, &p.Nodes[w.chains[p][i+1]]) {
					on[name[n.ID]]++
				}
			}
		}
		set, jobs = append(set, f), append(jobs, most(on))
	}

	var best *Finding
	var of []int
	for pick := range 1 << len(set) {
		f := Finding{ID: "level", Basis: Seen}
		var parts []int
		var made []*Change
		var on []string
		for i := range set {
			if pick>>i&1 == 0 {
				continue
			}
			if parts, made = append(parts, i), append(made, set[i].change); !slices.Contains(on, jobs[i]) {
				on = append(on, jobs[i])
			}
			if set[i].Since.After(f.Since) {
				f.Since = set[i].Since
			}
			if set[i].Basis.weight() < f.Basis.weight() {
				f.Basis = set[i].Basis
			}
		}
		if len(on) < 2 || !v.from(f.Since).saves(&f, all(made)) {
			continue
		}
		if f.order /= float64(len(parts)); best == nil || f.order > best.order || f.order == best.order && len(parts) < len(of) {
			best, of = &f, parts
		}
	}
	if best == nil || !v.matters(best) {
		return found
	}
	f, top, on := best, 0.0, []string{}
	for _, i := range of {
		p := set[i]
		p.Saves, p.Touches, p.Weekly, p.order = 0, 0, 0, 0
		v.from(f.Since).saves(&p, *p.change)
		f.Parts, f.Minutes, f.Dollars = append(f.Parts, p), f.Minutes+p.Minutes, f.Dollars+p.Dollars
		if f.groups, top = append(f.groups, p.groups...), max(top, p.order); !slices.Contains(on, jobs[i]) {
			on = append(on, jobs[i])
		}
	}
	if f.order < 1.2*top {
		return found
	}
	f.Title = fmt.Sprintf("%s end at about the same time", list(on, 4))
	f.Why = []string{"The push waits for the last of them, so making one shorter only leaves the others."}
	f.Fix = "Shorten them together."
	return append(slices.DeleteFunc(found, func(o Finding) bool {
		return slices.ContainsFunc(f.Parts, func(p Finding) bool { return p.same(&o) })
	}), *f)
}

// same reports whether two findings advise the same change.
func (f *Finding) same(o *Finding) bool { return f.ID == o.ID && f.key == o.key }

const fewestSince = 10 // green pushes since a change, before the whole report can rest on them

// turn returns the last change of something that decided the wait, if enough pushes came after it. A thing that merely
// matters less since then isn't enough: that may be a quiet day.
func (v *view) turn() *Changed {
	c := &Changed{}
	for _, p := range v.past {
		if w := v.from(p.at); p.how < inShare && len(w.green) >= fewestSince && p.at.After(c.At) {
			c.At, c.Green = p.at, len(w.green)
		}
	}
	if c.At.IsZero() {
		return nil
	}
	for h := inFile; h < inShare && c.What == nil; h++ {
		for _, p := range v.past {
			if p.how == h && p.at.Sub(c.At).Abs() < 24*time.Hour && !slices.Contains(c.What, p.what) {
				c.What = append(c.What, p.what)
			}
		}
	}
	var before []float64
	for _, p := range v.green {
		if p.At.Before(c.At) {
			before = append(before, p.Wait)
		}
	}
	c.Before = stats.Median(before)
	return c
}

// present looks for a cause in what the repository runs today. The window reaches back to before some things were
// fixed, and what a fix has already brought must not be promised again. So where a job got its matrix part-way, or what a
// change would take off fell for good, only the pushes since then count. about, if given, picks the findings.
func (v *view) present(cause func(*view) []Finding, about func(*Finding) bool) (out []Finding) {
	since := func(at time.Time, about func(*Finding) bool) (fs []Finding) {
		w := v.from(at)
		w.gather()
		fs = w.present(cause, about)
		for i := range fs {
			if f := &fs[i]; f.Since.IsZero() {
				what := "It"
				if f.whom {
					what = "How long that takes"
				}
				f.Since = at
				f.Why = append(f.Why, fmt.Sprintf("%s changed around %s, so only the %s since then count.", what, day(at, v.h.To), plural(len(w.green), "green push", "green pushes")))
			}
		}
		return
	}
	for _, f := range cause(v) {
		if about != nil && !about(&f) {
			continue
		}
		at, how := v.changed(&f)
		if at.IsZero() {
			out = append(out, f)
			continue
		}
		again := since(at, func(g *Finding) bool { return g.key == f.key })
		if v.matters(&f) && !f.whom { // when the jobs themselves changed, the findings about them say so
			what := code(f.Job)
			if f.Step != "" {
				what = code(f.Step) + " in " + what
			} else if len(f.groups) == 0 {
				what = "the wait for machines"
			}
			v.past = append(v.past, past{what, at, len(again) > 0, how})
		}
		out = append(out, again...)
	}
	for _, r := range v.recast {
		if !r.split {
			continue
		}
		out = append(out, since(r.at, func(f *Finding) bool {
			return slices.Contains(f.groups, r.id) && (about == nil || about(f)) && !slices.ContainsFunc(out, func(o Finding) bool { return o.key == f.key })
		})...)
	}
	return
}

// changed returns since when a finding is as it is now, or the zero time when nothing changed it during the window.
func (v *view) changed(f *Finding) (time.Time, how) {
	var cut, saved figures
	chance := .001
	for _, p := range v.green {
		ran, hit, most, of := false, !f.whom, 0.0, p.Unit
		if len(f.groups) == 0 { // waiting for a machine comes and goes with the hour and the weekend: three working days have to agree
			ran, of, chance = p.At.UTC().Weekday()%6 != 0, p.At.UTC().Format(time.DateOnly), .02
		}
		for i := range p.Nodes {
			if n := &p.Nodes[i]; n.Job != nil && slices.Contains(f.groups, n.ID) {
				switch ran = true; {
				case f.whom: // that fewer such pushes come changes nothing about the jobs
					most, hit = max(most, n.Seconds()), hit || f.change.Cut(n) > 0
				case f.change.Cut != nil:
					most = max(most, min(n.Seconds(), f.change.Cut(n)))
				}
			}
		}
		if ran {
			cut.add(most, of, p.At)
		}
		if ran && hit {
			saved.add(v.gain(p, *f.change), of, p.At)
		}
	}
	if at := cut.drop(chance); !at.IsZero() {
		return at, inTime
	}
	at := saved.drop(chance)
	if f.change.Cut == nil {
		return at, inTime // there is no other sign of it
	}
	return at, inShare
}

// figures are one figure of each of some pushes, in the order they came.
type figures struct {
	x    []float64
	unit []string
	at   []time.Time
}

func (s *figures) add(x float64, unit string, at time.Time) {
	s.x, s.unit, s.at = append(s.x, x), append(s.unit, unit), append(s.at, at)
}

// drop returns since when the figure is lower for good, or the zero time.
func (s *figures) drop(chance float64) time.Time {
	if k := stats.Drop(s.x, s.unit, chance); k > 0 {
		return s.at[k]
	}
	return time.Time{}
}

// gather groups the jobs of every push by definition. It sets apart the jobs that today's files no longer have, or only
// now give a matrix.
func (v *view) gather() {
	by, name := map[string]*group{}, naming(v.h, v.ps, (*Node).title)
	for _, p := range v.ps {
		for i := range p.Nodes {
			n := &p.Nodes[i]
			if n.Job == nil {
				continue
			}
			g := by[n.ID]
			if g == nil {
				g = &group{id: n.ID, name: name(n), def: n.Def, wf: v.h.Workflows[n.Run.Path]}
				by[n.ID] = g
				v.groups = append(v.groups, g)
			}
			g.nodes, g.pushes = append(g.nodes, n), append(g.pushes, p)
		}
	}
	v.groups = slices.DeleteFunc(v.groups, func(g *group) bool {
		whole := Change{Cut: func(n *Node) float64 {
			if n.ID == g.id {
				return math.Inf(1)
			}
			return 0
		}}
		if at := v.gone(g); !at.IsZero() {
			v.recast = append(v.recast, recast{g.id, code(g.name), at, whole, false})
			return true
		}
		if at := g.since(); !at.IsZero() {
			v.recast = append(v.recast, recast{g.id, code(g.name), at, whole, true})
			return true
		}
		if g.def == nil {
			return false
		}
		free := Change{Free: func(n, need *Node) bool { // it waited for a job that today's file doesn't have it wait for
			return n.ID == g.id && (need.Def == nil || !slices.Contains(g.def.Needs, need.Def.ID))
		}}
		if at, _ := v.changed(&Finding{groups: []string{g.id}, change: &free}); !at.IsZero() {
			v.recast = append(v.recast, recast{g.id, "what " + code(g.name) + " waits for", at, free, false})
		}
		return false
	})
}

// gone returns when a job stopped running, or the zero time when it didn't: more branches than luck explains have
// started its workflow without it since. Fewer will do when today's files don't have it either.
func (v *view) gone(g *group) (at time.Time) {
	file := g.nodes[0].Run.Path
	last := g.pushes[len(g.pushes)-1]
	with, without, since := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range g.pushes {
		with[p.Unit] = true
	}
	after := false
	for _, p := range v.ps {
		if p == last {
			after = true
			continue
		}
		if p.State != Green || with[p.Unit] || g.wf != nil && !slices.ContainsFunc(p.Runs, func(r *ci.Run) bool { return r.Path == file && len(r.Jobs) > 0 }) {
			continue
		}
		if !after {
			without[p.Unit] = true
			continue
		}
		if since[p.Unit] = true; at.IsZero() {
			at = p.At
		}
	}
	luck := math.Pow(1-float64(len(with))/float64(len(with)+len(without)+1), float64(len(since)))
	removed := g.wf == nil && !slices.Contains(v.h.Unread, file) || g.wf != nil && g.def == nil && !g.wf.Events[workflow.Dynamic]
	if removed && luck < .05 || luck < 1e-5 && len(since) >= 5 { // fewer than that may all be about the docs
		return at
	}
	return time.Time{}
}

// since returns when the job got the matrix that today's file gives it, or the zero time when it always had it. A pull
// request may have tried that out long before it was merged, so it is where the fewest runs are on the wrong side.
func (g *group) since() time.Time {
	wrong, least, at := 0, 0, 0
	for i, n := range g.nodes {
		if g.def == nil || !g.def.Matrix || !g.def.Older(n.Job.Name) {
			wrong++
		} else if wrong--; wrong < least {
			least, at = wrong, i+1
		}
	}
	switch at {
	case 0:
		return time.Time{}
	case len(g.nodes):
		return g.pushes[at-1].At.Add(time.Second)
	}
	return g.pushes[at].At
}

// shares breaks the green pushes' waits down, and counts which job ends last.
func (v *view) shares(rep *Report) {
	parts, last, took, total := map[Part]float64{}, map[string]float64{}, map[string][]float64{}, 0.0
	name := naming(v.h, v.ps, (*Node).Name)
	for _, p := range v.green {
		chain, of := p.Path()
		for k, s := range of {
			parts[k] += s
		}
		total += p.Wait
		if len(chain) > 0 {
			n := &p.Nodes[chain[0]]
			for _, k := range chain[1:] { // a short job at the end only sums up the ones before it
				if n.Seconds() > min(45, p.Nodes[k].Seconds()/2) {
					break
				}
				n = &p.Nodes[k]
			}
			last[name(n)]++
			took[name(n)] = append(took[name(n)], n.Seconds())
		}
	}
	for k, s := range parts {
		if s/total >= .005 {
			rep.Parts = append(rep.Parts, Share{Name: string(k), Share: s / total, Seconds: s / float64(len(v.green))})
		}
	}
	for k, c := range last {
		rep.Last = append(rep.Last, Share{Name: k, Share: c / float64(len(v.green)), Seconds: stats.Median(took[k])})
	}
	largest(rep.Parts)
	largest(rep.Last)
}

func largest(s []Share) {
	slices.SortFunc(s, func(a, b Share) int { return cmp.Or(-cmp.Compare(a.Share, b.Share), cmp.Compare(a.Name, b.Name)) })
}

// eachJob calls f for every job of every attempt that held a machine. After a rerun of the failed jobs, GitHub lists
// the others again under the new attempt with their old times: those count once.
func eachJob(r *ci.Run, f func(*ci.Job)) {
	type key struct {
		name       string
		start, end int64
	}
	seen := map[key]bool{}
	for i := range r.Jobs {
		j := &r.Jobs[i]
		if k := (key{j.Name, j.Start.Unix(), j.End.Unix()}); j.Ran() && !seen[k] {
			seen[k] = true
			f(j)
		}
	}
}

// machines adds up what the jobs used, as GitHub bills it.
func (v *view) machines(rep *Report) {
	minutes, dollars, unknown := map[string]float64{}, map[string]float64{}, map[string]bool{}
	for _, r := range v.h.Runs {
		eachJob(r, func(j *ci.Job) {
			label, m := strings.Join(j.Labels, ", "), billed(j.Seconds())
			if label == "" {
				label = "unknown"
			}
			minutes[label] += m
			if usd, ok := v.prices.Minute(j.Labels); ok {
				dollars[label] += m * usd
			} else {
				unknown[label] = true
			}
		})
	}
	for _, l := range sorted(minutes) { // in order, so that the same runs give the same sums to the last digit
		rep.Minutes += minutes[l] * v.weekly * month
		rep.Dollars += dollars[l] * v.weekly * month
	}
	for l, m := range minutes {
		rep.Machines = append(rep.Machines, Share{Name: l, Share: m * v.weekly * month / max(1, rep.Minutes), Seconds: m * 60 * v.weekly * month, Dollars: dollars[l] * v.weekly * month})
		if unknown[l] {
			rep.Unpriced = append(rep.Unpriced, l)
		}
	}
	largest(rep.Machines)
	slices.Sort(rep.Unpriced)
	rep.Free = v.prices.Public && rep.Dollars == 0 && len(rep.Unpriced) == 0
}

// enough is how many pushes must show something before it counts.
func (v *view) enough(hits int) bool { return hits >= max(3, (len(v.green)+25)/50) }

// gain is what a change takes off a push's wait, on top of those taken for granted.
func (v *view) gain(p *Push, c Change) float64 {
	if v.made == nil && v.chains == nil {
		return p.Saved(c)
	}
	before, after := all(v.made), all(append(slices.Clip(v.made), &c))
	if v.chains != nil {
		return p.along(v.chains[p], before) - p.along(v.chains[p], after)
	}
	return p.Saved(after) - p.Saved(before)
}

// saves replays a change over the green pushes and fills in what it takes off their wait. It reports false when it
// touches too few of them to say anything, or takes too little off to be worth a line.
func (v *view) saves(f *Finding, c Change) bool {
	var hit []float64
	sum := 0.0
	for _, p := range v.green {
		s := v.gain(p, c)
		if sum += s; s >= max(3, .02*p.Wait) {
			hit = append(hit, s)
		}
	}
	if !v.enough(len(hit)) || sum/float64(len(v.green)) < v.least() {
		return false
	}
	f.Saves, f.Touches, f.Weekly = stats.Sum(hit)/float64(len(hit)), float64(len(hit))/float64(len(v.green)), sum*v.weekly
	f.order, f.change = sum/float64(len(v.green))*f.Basis.weight(), &c
	return true
}

// least is how many seconds a change has to take off the average push to be worth a line.
func (v *view) least() float64 { return max(2, .01*v.usual) }

// cost fills in machine time, given the minutes used over the whole window by jobs on these runners.
func (v *view) cost(f *Finding, minutes map[string]float64) {
	for _, label := range sorted(minutes) {
		m := minutes[label]
		f.Minutes += m * v.weekly * month
		if usd, ok := v.prices.Minute(strings.Split(label, ", ")); ok {
			f.Dollars += m * usd * v.weekly * month
		}
	}
}

func cuts(by map[*Node]float64) Change {
	return Change{Cut: func(n *Node) float64 { return by[n] }}
}

// matters reports whether what a finding takes off the wait is worth acting on.
func (v *view) matters(f *Finding) bool {
	return f.order >= max(leastSave, leastShare*v.usual) && f.Weekly >= leastWeek
}

// example links to a run.
func (v *view) example(r *ci.Run) string { return fmt.Sprintf("%s/actions/runs/%d", v.h.URL, r.ID) }

// at makes a finding about a job, and points it to where the fix goes.
func (f *Finding) at(g *group, line int) {
	if g.def != nil {
		f.File, f.Line = g.def.File, cmp.Or(line, g.def.Line)
	} else if g.wf != nil && !g.wf.Events[workflow.Dynamic] { // GitHub's own scanner has no file
		f.File = g.wf.Path
	}
	f.Job, f.key, f.groups = g.name, g.id, []string{g.id}
}

// atMatrix is for a fix in the job's matrix, which may be in the file that calls it.
func (f *Finding) atMatrix(g *group) {
	if f.at(g, 0); g.def != nil && g.def.MatrixLine > 0 {
		f.File, f.Line = g.def.MatrixFile, g.def.MatrixLine
	}
}

const (
	leastSave  = 20  // seconds off the average push, weighted, before a finding is worth acting on
	leastShare = .03 // and of the usual wait
	leastWeek  = 300 // seconds of waiting in a week, all pushes together
	leastUSD   = 10.0
)

// sort puts what shortens the wait most first, then what only costs money, and works out what the first ones do
// together.
func (v *view) sort(rep *Report) {
	rep.Findings = slices.DeleteFunc(rep.Findings, func(f Finding) bool { // machine time nobody would miss
		return f.Weekly == 0 && f.Dollars < 5 && f.Minutes < .02*rep.Minutes && f.ID != "no-timeout"
	})
	for i := range rep.Findings {
		f := &rep.Findings[i]
		switch {
		case f.Weekly > 0:
			f.Strong = v.matters(f)
		case f.Dollars != 0:
			f.Strong = f.Dollars >= leastUSD && f.Dollars >= .05*rep.Dollars
		default:
			f.Strong = f.Minutes >= .1*rep.Minutes
		}
	}
	slices.SortStableFunc(rep.Findings, func(a, b Finding) int {
		if (a.Weekly > 0) != (b.Weekly > 0) {
			if a.Weekly > 0 {
				return -1
			}
			return 1
		}
		return cmp.Or(-cmp.Compare(a.order, b.order), -cmp.Compare(a.Dollars, b.Dollars), -cmp.Compare(a.Minutes, b.Minutes), cmp.Compare(a.Title, b.Title))
	})
	// Weak ones about waiting go after strong ones about money.
	slices.SortStableFunc(rep.Findings, func(a, b Finding) int {
		switch {
		case a.Strong == b.Strong:
			return 0
		case a.Strong:
			return -1
		}
		return 1
	})

	var first []*Change
	t := &Together{}
	for i := range rep.Findings[:min(3, len(rep.Findings))] {
		if f := &rep.Findings[i]; f.Strong && f.change != nil && f.Basis != UpTo {
			first, t.Findings = append(first, f.change), append(t.Findings, i+1)
			if f.Since.After(t.Since) {
				t.Since = f.Since
			}
		}
	}
	if len(first) < 2 {
		return
	}
	w := v.from(t.Since)
	var wait []float64
	for _, p := range w.green {
		wait = append(wait, p.Wait-p.Saved(all(first)))
	}
	t.Before, t.Median = w.usual, stats.Median(wait)
	rep.Together = t
}

// notes says what the report can't see.
func (v *view) notes(rep *Report, unfinished int) {
	add := func(format string, a ...any) { rep.Notes = append(rep.Notes, fmt.Sprintf(format, a...)) }
	if n := len(v.green); n > 0 && n < 20 {
		add("The figures rest on only %s that got through at the first attempt: take them as a first idea.", plural(n, "push", "pushes"))
	}
	if v.h.Direct {
		add("No workflow runs on pull requests, so these are the pushes that do start one, such as those to `%s`.", v.h.DefaultBranch)
	} else if rep.Median > 0 && rep.Median < 60 && slices.ContainsFunc(sorted(v.h.Workflows), func(p string) bool { return v.h.Workflows[p].Push(v.h.DefaultBranch) }) {
		add("Pull requests hardly wait here. `--event push` measures what runs on `%s` instead.", v.h.DefaultBranch)
	}
	if len(v.ps) > 0 && queued.MatchString(v.ps[0].Branch) {
		add("Each push here is a build of the merge queue: a pull request together with the ones ahead of it.")
	} else if v.queues() {
		add("Pull requests then go through a merge queue, which runs checks of its own. `--event merge_group` measures the wait there.")
	}
	blind := 0
	for _, p := range v.green {
		if slices.ContainsFunc(p.Nodes, func(n Node) bool { return n.Waited && n.Job != nil && len(n.Steps) == 0 }) {
			blind++
		}
	}
	marred, by := 0, map[string]bool{}
	for _, p := range v.green {
		if len(p.Marred) > 0 {
			marred++
		}
		for _, name := range p.Marred {
			by[name] = true
		}
	}
	var done []string
	for _, p := range v.past {
		if s := fmt.Sprintf("%s (%s)", p.what, day(p.at, v.h.To)); !p.left && !slices.Contains(done, s) {
			done = append(done, s)
		}
	}
	if len(done) > 0 {
		add("There is no advice about these, which changed around the day given: %s. The pushes since then show nothing more to gain there, or are too few to tell.", strings.Join(done[:min(5, len(done))], ", "))
	}
	if marred > 0 {
		add("%d of the red pushes failed only in workflows too short to decide the wait, so their wait is in the figures: %s.", marred, list(sorted(by), 4))
	}
	if rep.Blank > 0 {
		add("%s never started a job. A run that still needs an approval when its pull request closes ends as failed, and so does one whose workflow file has an error.", plural(rep.Blank, "push", "pushes"))
	}
	if blind > 0 {
		add("GitHub lists no steps for some jobs of %s, so what is said about steps is on the low side.", plural(blind, "push", "pushes"))
	}
	if unfinished > 0 {
		add("%s left out because something was still running.", plural(unfinished, "push was", "pushes were"))
	}
	if v.h.Trimmed {
		more := ""
		if v.h.Kept {
			more = " What was read is kept, so running it again later adds the rest."
		}
		add("Fewer pushes than asked for: GitHub allows a limited number of requests an hour.%s", more)
	}
	if missing := v.elsewhere(); len(missing) > 0 {
		add("Required checks that these workflows don't run, so their time isn't seen: %s.", list(missing, 5))
	}
	if len(v.h.Aside) > 0 {
		add("Workflows without a required check don't hold up a merge and weren't read: %s.", list(v.names(v.h.Aside), 6))
	}
	if len(v.h.Light) > 0 {
		add("Too short to matter for the wait, so their jobs weren't read, and the machine time leaves them out: %s.", list(v.names(v.h.Light), 6))
	}
	if len(v.h.Unread) > 0 {
		add("Files that couldn't be parsed: %s.", list(v.h.Unread, 4))
	}
	if n := len(rep.Unpriced); n > 0 {
		it := "it"
		if n > 1 {
			it = "them"
		}
		add("There is no public price for %s, so the cost leaves %s out. `--price LABEL=USD`, per minute, puts %[2]s in.", list(rep.Unpriced, 2), it)
	}
	if d := v.h.To.Sub(v.h.From); !v.h.Sampled && d < 5*24*time.Hour && rep.Pushes > 0 {
		add("These pushes span only %s. Weekly and monthly figures use the number of pushes in the 7 days before the last one.", Long(d.Seconds()))
	}
}

// names turns the paths of workflows into what they call themselves.
func (v *view) names(paths []string) (out []string) {
	for _, p := range paths {
		out = append(out, v.h.Name(p))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// elsewhere lists the required checks that no run of these workflows reported.
func (v *view) elsewhere() (out []string) {
	ran := map[string]bool{}
	for _, r := range v.h.Runs {
		for i := range r.Jobs {
			ran[r.Jobs[i].Name] = true
			ran[workflow.CodeQL] = ran[workflow.CodeQL] || scans(&r.Jobs[i])
		}
	}
	for _, c := range v.h.Required {
		if !ran[c] {
			out = append(out, c)
		}
	}
	return
}
