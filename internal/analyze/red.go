package analyze

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/stats"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// Blame counts the red pushes by what turned them red.
type Blame struct {
	Common  int `json:"broken_for_all"` // something that failed for nearly every pull request at the time
	Machine int `json:"machine"`        // their machine, or what GitHub does before a job's own steps
	Luck    int `json:"passed_again"`   // the same commit passed when it ran again
	Own     int `json:"own"`            // their own change, as far as the runs tell
}

// cause is one of these. The later ones have less to do with the change.
type cause uint8

const (
	own cause = iota
	luck
	machine
	common
)

// verdict is one job of a run's first attempt.
type verdict struct {
	run *ci.Run
	job string
}

// broken lists the jobs of a push that failed by themselves, and not because one before them did.
func (p *Push) broken() (out []*Node) {
	for i := range p.Nodes {
		if n := &p.Nodes[i]; n.Job != nil && n.Job.Failed() && !n.Echo {
			out = append(out, n)
		}
	}
	return
}

// culprits are the broken jobs that a merge waits for.
func (p *Push) culprits() []*Node {
	return slices.DeleteFunc(p.broken(), func(n *Node) bool { return !n.Counts })
}

// failed names the step that a job failed at, and what that step is for. It is empty when none did.
func (n *Node) failed() (step string, kind workflow.Kind) {
	for _, s := range n.Job.Steps {
		if s.Conclusion == "failure" || s.Conclusion == "timed_out" || s.Conclusion == "cancelled" && n.Job.Conclusion == "timed_out" {
			_, kind = n.Def.Step(s.Name)
			return workflow.StepKey(s.Name), kind
		}
	}
	return
}

// passed reports whether the same job passed when the commit ran again.
func (n *Node) passed() bool {
	return slices.ContainsFunc(n.Run.Jobs, func(j ci.Job) bool { return j.Name == n.Job.Name && j.Attempt > 1 && j.Conclusion == "success" })
}

const nowhere = "without ever getting a machine"

var checkout = regexp.MustCompile(`(?i)^(?:Run )?\S*/checkout$|^check ?out(?: (?:the )?(?:code|repo(?:sitory)?|sources?))?$`)

// lost says how a job failed when its own steps have no part in it, and is empty otherwise.
func (n *Node) lost() string {
	step, _ := n.failed()
	switch {
	case step == "Set up job", step == "Set up runner", step == "Initialize containers":
		return "at " + code(step)
	case checkout.MatchString(step):
		return "while fetching the code"
	case step != "" || n.Def != nil && n.Def.Gated:
		return ""
	case len(n.Job.Steps) > 0:
		return "part-way, with no step to blame"
	case n.Job.Runner == "":
		return nowhere
	}
	return "" // GitHub doesn't list its steps
}

// outage is a stretch of time in which jobs failed at the same step for nearly every push, whoever made it.
type outage struct {
	from, to time.Time // the first push that it turned red, and the last
	open     bool      // it was still so at the last push
	pushes   []*Push
	spots    []spot // the clearest first
	outside  bool   // it had nothing to do with the code
}

// spot is where an outage showed.
type spot struct {
	node    *Node // one that failed
	name    string
	step    string
	hit, of int     // pull requests, or pushes to the default branch
	usual   float64 // the share of other pushes that fail there
	setup   bool
	direct  bool // on the default branch
}

var (
	bots   = regexp.MustCompile(`^(?:dependabot|renovate|snyk|depfu|pyup|pre-commit-ci|greenkeeper|scala-steward)\b`)
	queued = regexp.MustCompile(`^gh-readonly-queue/.+/pr-\d+`) // a merge queue's branch, without the commit it ends in
)

// camps tells whose the pushes are, as far as it matters for whether others failed too. The pull requests of a bot that
// updates dependencies fail together, and so do those that somebody pushes in one go.
func (v *view) camps() map[*Push]string {
	out, last := map[*Push]string{}, map[string]*Push{}
	for _, p := range v.ps {
		out[p] = p.Unit
		if bot := bots.FindString(p.Branch); bot != "" {
			out[p] = bot
			continue
		}
		who := p.Runs[0].Actor.Login
		if who == "" || queued.MatchString(p.Branch) {
			continue
		}
		if o := last[who]; o != nil && p.At.Sub(o.At) < 3*time.Minute {
			out[p] = out[o]
		}
		last[who] = p
	}
	return out
}

// outages finds them, oldest first.
func (v *view) outages() (out []*outage) {
	type try struct {
		push *Push
		node *Node // the first of the push that failed, if any
		step string
	}
	name, camp := naming(v.h, v.ps, (*Node).title), v.camps()
	by, ids := map[string][]try{}, []string{}
	lastGreen := time.Time{}
	for _, p := range v.ps {
		if p.State == Green {
			lastGreen = p.At
		}
		at, broken := map[string]int{}, p.broken()
		for i := range p.Nodes {
			n := &p.Nodes[i]
			bad := slices.Contains(broken, n)
			if n.Job == nil || !bad && n.Job.Conclusion != "success" {
				continue
			}
			k, seen := at[n.ID]
			if !seen {
				if by[n.ID] == nil {
					ids = append(ids, n.ID)
				}
				k, at[n.ID] = len(by[n.ID]), len(by[n.ID])
				by[n.ID] = append(by[n.ID], try{push: p})
			}
			if t := &by[n.ID][k]; bad && t.node == nil {
				t.node = n
				t.step, _ = n.failed()
			}
		}
	}
	type place struct{ id, step string }
	var places []place
	for _, id := range ids {
		who := map[string]map[string]bool{}
		for _, t := range by[id] {
			if t.node == nil {
				continue
			}
			if who[t.step] == nil {
				who[t.step] = map[string]bool{}
			}
			who[t.step][camp[t.push]] = true
		}
		for _, step := range sorted(who) {
			if len(who[step]) >= 3 {
				places = append(places, place{id, step})
			}
		}
	}
	for _, at := range places {
		var look func([]try)
		look = func(tries []try) {
			hit, unit := make([]bool, len(tries)), make([]string, len(tries))
			for i, t := range tries {
				hit[i], unit[i] = t.node != nil && t.step == at.step, camp[t.push]
			}
			from, to := stats.Stretch(hit, unit, .05/float64(len(places)))
			if to == 0 {
				return
			}
			o, who, bad := &outage{}, map[string]bool{}, map[string]bool{}
			for i, t := range tries[from:to] {
				if who[unit[from+i]] = true; hit[from+i] {
					bad[unit[from+i]] = true
					o.pushes = append(o.pushes, t.push)
				}
			}
			for i := range tries[from:to] {
				if !hit[from+i] {
					delete(bad, unit[from+i])
				}
			}
			n, others := tries[from].node, 0
			for i := range tries {
				if (i < from || i >= to) && hit[i] {
					others++
				}
			}
			_, kind := n.failed()
			s := spot{node: n, name: name(n), step: at.step, hit: len(bad), of: len(who), usual: float64(others) / float64(max(1, len(tries)-(to-from))), setup: kind == workflow.Setup || n.lost() != "", direct: n.Run.Branch == v.h.DefaultBranch && strings.EqualFold(n.Run.HeadRepo.FullName, v.h.Repo)}
			o.spots = []spot{s}
			last := tries[to-1].push.At
			all := by[at.id]
			o.open = n.Def != nil && last.Equal(all[len(all)-1].push.At) && !(n.Counts && lastGreen.After(last))
			for i := 0; i < len(out); i++ { // the same one, seen in another job
				if old := out[i]; slices.ContainsFunc(old.pushes, func(p *Push) bool { return slices.Contains(o.pushes, p) }) {
					for _, p := range old.pushes {
						if !slices.Contains(o.pushes, p) {
							o.pushes = append(o.pushes, p)
						}
					}
					o.spots, o.open = append(old.spots, o.spots...), o.open || old.open
					out = slices.Delete(out, i, i+1)
					i--
				}
			}
			out = append(out, o)
			look(tries[:from])
			look(tries[to:])
		}
		look(by[at.id])
	}
	for _, o := range out {
		slices.SortFunc(o.pushes, func(a, b *Push) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.SHA, b.SHA)) })
		o.from, o.to = o.pushes[0].At, o.pushes[len(o.pushes)-1].At
		slices.SortStableFunc(o.spots, func(a, b spot) int { return cmp.Compare(b.hit, a.hit) })
		o.outside = !slices.ContainsFunc(o.spots, func(s spot) bool { return !s.setup })
	}
	slices.SortFunc(out, func(a, b *outage) int { return cmp.Or(a.from.Compare(b.from), a.to.Compare(b.to)) })
	return
}

// blame finds out what turned every red push red.
func (v *view) blame() *Blame {
	v.why, v.because, v.broke = map[verdict]cause{}, map[*Push]cause{}, v.outages()
	for _, p := range v.ps {
		for _, n := range p.broken() {
			c := own
			switch {
			case n.lost() != "":
				c = machine
			case n.passed():
				c = luck
			}
			v.why[verdict{n.Run, n.Job.Name}] = c
		}
	}
	for _, o := range v.broke {
		for _, p := range o.pushes {
			for _, n := range p.broken() {
				step, _ := n.failed()
				if slices.ContainsFunc(o.spots, func(s spot) bool { return s.node.ID == n.ID && s.step == step }) {
					v.why[verdict{n.Run, n.Job.Name}] = common
				}
			}
		}
	}
	b := &Blame{}
	for _, p := range v.ps {
		if p.State != Red {
			continue
		}
		c, mine := own, false
		for _, n := range p.culprits() {
			w := v.why[verdict{n.Run, n.Job.Name}]
			c, mine = max(c, w), mine || w == own
		}
		if mine {
			c = own
		}
		switch v.because[p] = c; c {
		case common:
			b.Common++
		case machine:
			b.Machine++
		case luck:
			b.Luck++
		default:
			b.Own++
		}
	}
	return b
}

// heard is when the author of a red push knew: the end of the last job to fail by itself.
func (p *Push) heard() (at float64) {
	for _, n := range p.culprits() {
		at = max(at, n.End)
	}
	return
}

// lose fills in what these pushes, oldest first, waited for in vain.
func (v *view) lose(f *Finding, ps []*Push) {
	var took []float64
	for _, p := range ps {
		took = append(took, p.heard())
		f.Examples = append(f.Examples, v.example(p.culprits()[0].Run))
	}
	f.Examples = f.Examples[max(0, len(f.Examples)-3):]
	f.Saves, f.Touches, f.Weekly = stats.Median(took), float64(len(took))/float64(len(v.ps)), stats.Sum(took)*v.weekly
	f.order = stats.Sum(took) / float64(len(v.ps))
}

// everyone finds what failed for all at once. Whoever pushed then looked for a fault that wasn't theirs.
func (v *view) everyone() (out []Finding) {
	var past []*outage
	var lost []*Push
	for _, o := range v.broke {
		mine := slices.DeleteFunc(slices.Clone(o.pushes), func(p *Push) bool { return v.because[p] != common })
		if len(mine) == 0 {
			continue // it held nobody up
		}
		if !o.open {
			past, lost = append(past, o), append(lost, mine...)
			continue
		}
		f := Finding{ID: "broken-for-all", Basis: Seen, Open: true, Title: fmt.Sprintf("%s has been failing for everyone since %s", code(o.spots[0].name), clock(o.from, v.h.To))}
		f.Why = []string{o.String(false)}
		v.lose(&f, mine)
		f.Touches, f.Weekly, f.order = 1, f.Saves*v.h.PerWeek, f.Saves // of the pushes from here on
		f.Fix = "Repair this first: no pull request gets through until then. " + v.mend([]*outage{o})
		f.spot(o)
		out = append(out, f)
	}
	if len(past) == 0 {
		return
	}
	f := Finding{ID: "broken-for-all", Basis: Seen, Title: fmt.Sprintf("Checks failed for everyone %d times", len(past))}
	if len(past) == 1 {
		f.Title = fmt.Sprintf("%s failed for everyone on %s", code(past[0].spots[0].name), past[0].from.Format("Jan 2"))
		f.spot(past[0])
	}
	most := slices.Clone(past)
	slices.SortStableFunc(most, func(a, b *outage) int { return cmp.Compare(len(b.pushes), len(a.pushes)) })
	for _, o := range most[:min(3, len(most))] {
		f.Why = append(f.Why, o.String(true))
	}
	v.lose(&f, lost)
	f.Why = append(f.Why, fmt.Sprintf("It turned %s red, whose authors waited about %s to hear of a fault that wasn't theirs.", plural(len(lost), "push", "pushes"), Dur(f.Saves)))
	f.Fix = v.mend(past)
	return append(out, f)
}

// spot points a finding to where an outage showed.
func (f *Finding) spot(o *outage) {
	s := o.spots[0]
	if f.Job, f.Step = s.name, s.step; s.node.Def != nil {
		f.File, f.Line = s.node.Def.File, s.node.Def.Line
		if d, _ := s.node.Def.Step(s.step); d != nil {
			f.Line = d.Line
		}
	}
}

// String says what happened, with the time it took unless that has been said.
func (o *outage) String(times bool) string {
	s, when := o.spots[0], ""
	if times {
		when = "On " + o.from.Format("Jan 2 between 15:04") + " and " + o.to.Format("15:04") + " UTC, "
		if o.from.YearDay() != o.to.YearDay() {
			when = "Between " + o.from.Format("Jan 2, 15:04") + " and " + o.to.Format("Jan 2, 15:04") + " UTC, "
		}
	}
	at := ""
	if s.step != "" {
		at = " at " + code(s.step)
	}
	what := "pull requests"
	if s.direct {
		what = "pushes"
	}
	text := fmt.Sprintf("%s%s failed%s for %d of %d %s", when, code(s.name), at, s.hit, s.of, what)
	var also []string
	for _, o := range o.spots[1:] {
		if o.name != s.name && !slices.Contains(also, o.name) {
			also = append(also, o.name)
		}
	}
	if len(also) > 0 {
		text += ", and so did " + list(also, 2)
	}
	usually := "Hardly any other push fails there."
	if s.usual >= .02 {
		usually = fmt.Sprintf("Of the other pushes, %s fail there.", Percent(s.usual))
	}
	return text + ". " + usually
}

// mend says how to keep it from happening again. The cause is told by what failed, and by whether the same commits
// passed later.
func (v *view) mend(os []*outage) string {
	again, outside := 0, true
	for _, o := range os {
		for _, p := range o.pushes {
			if slices.ContainsFunc(p.broken(), func(n *Node) bool {
				return n.passed() && slices.ContainsFunc(o.spots, func(s spot) bool { return s.node.ID == n.ID })
			}) {
				again++
			}
		}
		outside = outside && o.outside
	}
	if again > 0 || outside {
		said := "It failed before it got to the code"
		if again > 0 {
			said = fmt.Sprintf("Run again later, %d of them passed with no change", again)
		}
		return said + ", so the cause was a download or a service. Cache what the jobs fetch, repeat such a command a few times before giving up, and pin its version."
	}
	text := fmt.Sprintf("Most likely something that was merged broke it. Run these checks on `%s` after every merge too, and when they go red, revert first and look for the cause later.", v.h.DefaultBranch)
	if v.queues() {
		return text + " There is a merge queue, which should have kept that out: see whether it runs this job, and requires it."
	}
	return text + " A merge queue keeps such a change out, because it tests every pull request together with the ones ahead of it. " + whoQueues
}

const whoQueues = "GitHub has one for public repositories of organizations, and for private ones on Enterprise Cloud."

// queues reports whether pull requests go through a merge queue.
func (v *view) queues() bool {
	return slices.ContainsFunc(sorted(v.h.Workflows), func(p string) bool { return v.h.Workflows[p].Events["merge_group"] })
}

// clock writes a moment in UTC, with its day unless that is the day of now.
func clock(t, now time.Time) string {
	if t.UTC().Format(time.DateOnly) == now.UTC().Format(time.DateOnly) {
		return t.UTC().Format("15:04 UTC")
	}
	return t.UTC().Format("Jan 2, 15:04 UTC")
}

// machinesLost finds jobs that failed for no fault of their own steps.
func (v *view) machinesLost() []Finding {
	var hit []*Push
	var ends []time.Time
	how, jobs, labels, name := map[string]int{}, map[string]int{}, map[string]bool{}, naming(v.h, v.ps, (*Node).title)
	var one *Node
	for _, p := range v.ps {
		if v.because[p] != machine || slices.ContainsFunc(p.culprits(), func(n *Node) bool { return v.why[verdict{n.Run, n.Job.Name}] == luck }) {
			continue
		}
		hit = append(hit, p)
		for _, n := range p.culprits() {
			if at := n.lost(); at != "" {
				how[at]++
				jobs[name(n)]++
				ends, one = append(ends, n.Job.End), n
				labels[strings.Join(n.Job.Labels, ", ")] = hosted(n.Job.Labels)
			}
		}
	}
	if len(hit) < 3 {
		return nil
	}
	f := Finding{ID: "lost-machine", Basis: Seen, Title: "Jobs fail because of their machine, not the code"}
	if len(jobs) == 1 {
		f.Job = name(one)
		f.Title = fmt.Sprintf("%s fails because of its machine, not the code", code(f.Job))
		if one.Def != nil {
			f.File, f.Line = one.Def.File, one.Def.Line
		}
	}
	ways := sorted(how)
	slices.SortStableFunc(ways, func(a, b string) int { return cmp.Compare(how[b], how[a]) })
	for i, at := range ways {
		ways[i] = fmt.Sprintf("%d %s", how[at], at)
	}
	f.Why = []string{fmt.Sprintf("In %d of %s nothing else failed. How their %s ended: %s.", len(hit), plural(len(v.ps), "push", "pushes"), plural(len(ends), "job", "jobs"), and(ways))}
	slices.SortFunc(ends, time.Time.Compare)
	most, from := 0, 0
	for i := range ends {
		k := i
		for k < len(ends) && ends[k].Sub(ends[i]) <= 10*time.Second {
			k++
		}
		if k-i > most {
			most, from = k-i, i
		}
	}
	if most >= 3 {
		f.Why = append(f.Why, fmt.Sprintf("%d of them ended within 10 seconds, on %s: something took their machines away at once.", most, ends[from].UTC().Format("Jan 2 at 15:04 UTC")))
	}
	theirs := !slices.ContainsFunc(sorted(labels), func(l string) bool { return !labels[l] })
	switch {
	case how[nowhere] > len(ends)/2:
		f.Fix = "GitHub starts no jobs when a payment failed or the spending limit is reached: look at the billing page of the account."
	case theirs:
		f.Fix = "Run the failed jobs again: there is nothing to look for in the code. If it is always the same job, it may need more memory than the machine has. githubstatus.com lists GitHub's own incidents."
	default:
		f.Fix = "Look for what stops these machines while they work: something that scales down, spot instances, a restart of the runner, or a job that uses up the memory."
	}
	v.lose(&f, hit)
	return []Finding{f}
}

// flaky finds jobs that failed and then passed on the same commit.
func (v *view) flaky() (out []Finding) {
	type hits struct {
		def      *workflow.Job
		wf       *workflow.Workflow
		name     string
		commits  map[string]bool
		last     time.Time
		extra    []float64
		steps    map[string]int
		kinds    map[workflow.Kind]int
		examples []string
	}
	by, order := map[string]*hits{}, []string{}
	for _, r := range v.h.Runs {
		if r.Attempt < 2 || !r.Read {
			continue
		}
		type try struct {
			bad *ci.Job
			ok  *ci.Job
		}
		tries, names := map[string]*try{}, []string{}
		jobs := slices.Clone(r.Jobs)
		slices.SortStableFunc(jobs, func(a, b ci.Job) int { return cmp.Compare(a.Attempt, b.Attempt) })
		for i := range jobs {
			j := &jobs[i]
			t := tries[j.Name]
			if t == nil {
				t = &try{}
				tries[j.Name] = t
				names = append(names, j.Name)
			}
			switch {
			case j.Failed() && t.bad == nil:
				t.bad = j
			case j.Conclusion == "success" && t.bad != nil && t.ok == nil:
				t.ok = j
			}
		}
		w := v.h.Workflows[r.Path]
		broke := map[string]bool{} // jobs with a failure of their own
		for _, name := range names {
			if w != nil && tries[name].bad != nil {
				if d := w.Job(name); d != nil {
					broke[d.ID] = true
				}
			}
		}
		for _, name := range names {
			t := tries[name]
			if t.bad == nil || t.ok == nil || t.bad.Attempt <= 1 && v.why[verdict{r, name}] >= machine {
				continue
			}
			id, shown, def := r.Path+"/"+name, name, (*workflow.Job)(nil)
			if w != nil {
				if def = w.Job(name); def != nil {
					if up := newGate(w, nil).upstream(name); slices.ContainsFunc(sorted(up), func(n string) bool { return broke[n] }) {
						continue // it only repeats the verdict of a job before it
					}
					if !def.Unread {
						id, shown = r.Path+"/"+def.ID, titled(def, name)
					}
				}
			}
			h := by[id]
			if h == nil {
				h = &hits{def: def, wf: w, name: shown, commits: map[string]bool{}, steps: map[string]int{}, kinds: map[workflow.Kind]int{}}
				by[id] = h
				order = append(order, id)
			}
			if !h.commits[r.SHA] {
				h.commits[r.SHA], h.last = true, r.Created
				h.extra = append(h.extra, t.ok.End.Sub(t.ok.Created).Seconds())
				h.examples = append(h.examples, v.example(r))
			}
			for _, s := range t.bad.Steps {
				if s.Conclusion == "failure" {
					_, k := def.Step(s.Name)
					h.steps[workflow.StepKey(s.Name)]++
					h.kinds[k]++
					break
				}
			}
		}
	}
	for _, id := range order {
		h := by[id]
		n := len(h.commits)
		since := 0
		for _, p := range v.ps {
			if p.At.After(h.last) {
				since++
			}
		}
		if n < 3 && n*50 < len(v.ps) || n < 2 || stopped(n, len(v.ps), since) {
			continue
		}
		f := Finding{ID: "flaky", Basis: Seen, Job: h.name, Title: fmt.Sprintf("%s fails and then passes on the same commit", code(h.name))}
		if h.def != nil {
			f.File, f.Line = h.def.File, h.def.Line
		} else if h.wf != nil {
			f.File = h.wf.Path
		}
		f.Why = []string{fmt.Sprintf("%d of %s: someone ran it again, and it passed with no change to the code. Each time took another %s, plus however long it took to notice.", n, plural(len(v.ps), "push", "pushes"), Dur(stats.Median(h.extra)))}
		f.Fix = "Let the test runner repeat a failed test once or twice (`retries` in Playwright, `retry` in Vitest, pytest-rerunfailures) and list the ones that needed it. Fix or remove those first."
		if len(h.kinds) > 0 && h.kinds[workflow.Test] == 0 {
			f.Fix = "No test fails there. See in the log what does: a download, a service or a race. Repeat that command a few times before giving up, or pin what it fetches."
		}
		if step := most(h.steps); step != "" {
			f.Step = step
			f.Why = append(f.Why, fmt.Sprintf("The step that failed most often: %s, %s.", code(step), plural(h.steps[step], "time", "times")))
		}
		if h.kinds[workflow.Setup] > n/2 {
			f.Fix = "It fails while it gets ready, usually on a download. Repeat that command a few times before giving up, and cache what it fetches so that fewer runs need the network."
		}
		f.Saves, f.Touches = stats.Median(h.extra), float64(n)/float64(len(v.ps))
		f.Weekly = stats.Sum(h.extra) * v.weekly
		f.order = stats.Sum(h.extra) / float64(len(v.ps))
		f.Examples = h.examples[max(0, len(h.examples)-3):]
		out = append(out, f)
	}
	return
}

func most(count map[string]int) (name string) {
	for _, k := range sorted(count) {
		if name == "" || count[k] > count[name] {
			name = k
		}
	}
	return
}

// lintRed finds pushes that failed only on what a tool on the author's machine would have said at once.
func (v *view) lintRed() []Finding {
	steps, took, red, since := map[string]int{}, []float64{}, 0, 0
	where := map[string]*Node{}
	var examples []string
	for _, p := range v.ps {
		since++
		if p.State != Red {
			continue
		}
		if red++; v.because[p] != own {
			continue
		}
		only := true
		var last *Node
		seen := map[string]bool{}
		for _, n := range p.culprits() {
			step, kind := n.failed()
			if kind != workflow.Lint {
				only = false
				continue
			}
			seen[step] = true
			where[step], last = n, n
		}
		if only && last != nil {
			took, since = append(took, p.heard()), 0
			examples = append(examples, v.example(last.Run))
			for k := range seen {
				steps[k]++
			}
		}
	}
	if len(took) < 3 || len(took)*20 < len(v.ps) || stopped(len(took), len(v.ps), since) {
		return nil
	}
	step := most(steps)
	n := where[step]
	f := Finding{ID: "red-on-lint", Basis: Seen, Step: step, Job: n.Job.Name, Title: fmt.Sprintf("%s of pushes fail only on lint, formatting or types", Percent(float64(len(took))/float64(len(v.ps))))}
	if n.Def != nil {
		f.File, f.Line = n.Def.File, n.Def.Line
	}
	f.Why = []string{fmt.Sprintf("%d of the %d red pushes had nothing else wrong. Their authors found out after %s and had to push again.", len(took), red, Dur(stats.Median(took))),
		fmt.Sprintf("Most often: %s, %s.", code(step), plural(steps[step], "time", "times"))}
	f.Fix = "Run that check before the push, in a pre-push hook or the editor. Or let CI apply the fix and commit it."
	f.Saves, f.Touches, f.Weekly = stats.Median(took), float64(len(took))/float64(len(v.ps)), stats.Sum(took)*v.weekly
	f.order = stats.Sum(took) / float64(len(v.ps))
	f.Examples = examples[max(0, len(examples)-3):]
	return []Finding{f}
}
