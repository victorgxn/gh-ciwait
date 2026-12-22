package analyze

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/stats"
)

// Side is one side of a comparison.
type Side struct {
	Pushes int     `json:"pushes"` // whose time counts: the checks passed
	Median float64 `json:"median_seconds"`
	Red    int     `json:"red"`
	All    int     `json:"all"`
}

// Verdict is the answer a comparison gives.
type Verdict string

const (
	Faster  Verdict = "faster"
	Slower  Verdict = "slower"
	Unclear Verdict = "no difference shown"
	TooFew  Verdict = "too few pushes"
)

// Comparison says whether CI got faster after a change.
type Comparison struct {
	Repo    string    `json:"repo"`
	What    string    `json:"what"` // "wait", or a job's name
	Pull    int       `json:"pull_request,omitempty"`
	Title   string    `json:"title,omitempty"` // of the pull request
	At      time.Time `json:"at"`
	Before  Side      `json:"before"`
	After   Side      `json:"after"`
	Verdict Verdict   `json:"verdict"`
	Only    string    `json:"only,omitempty"` // the verdict and the shift are about the pushes that run this job
	Shift   float64   `json:"shift_seconds"`  // after minus before
	Low     float64   `json:"low_seconds"`    // it lies between these two
	High    float64   `json:"high_seconds"`
	Gone    []string  `json:"no_longer_run,omitempty"`
	New     []string  `json:"newly_run,omitempty"`
	Kinds   []Kind    `json:"kinds,omitempty"`      // when pushes don't all run the same jobs
	Redder  float64   `json:"red_chance,omitempty"` // of this many failures if the rate were the same
	Notes   []string  `json:"notes,omitempty"`
}

// Kind is the pushes that wait for the same job. Where a change to the docs skips the tests, the two aren't alike: a
// few more of one than of the other move the median of both together, and nothing got faster or slower.
type Kind struct {
	Job    string  `json:"job"` // the longest they run
	Before int     `json:"pushes_before"`
	After  int     `json:"pushes_after"`
	Was    float64 `json:"median_before_seconds"`
	Now    float64 `json:"median_after_seconds"`
	waits  [2]series
}

// series is a time that was measured again and again, in order.
type series struct {
	took []float64
	at   []time.Time
}

func (s *series) add(took float64, at time.Time) {
	s.took, s.at = append(s.took, took), append(s.at, at)
}

const leastSide = 8 // pushes on each side, below which no verdict is given and the interval could have no end

// Compare judges a change made at a moment, from the pushes before and after it. job narrows it to one job.
func Compare(h *github.History, at time.Time, job string) (*Comparison, error) {
	ps, _ := pushes(h, waits(h))
	c := &Comparison{Repo: h.Repo, What: "wait", At: at}
	if job != "" {
		c.What = job
	}
	var sides [2]series
	var green [2][]*Push
	ran := [2]map[string]int{{}, {}}
	found, name := map[string]bool{}, naming(h, ps, (*Node).Name)
	for _, p := range ps {
		side, i := &c.Before, 0
		if !p.At.Before(at) {
			side, i = &c.After, 1
		}
		if p.State == Held || p.State == Cancelled || p.State == Blank {
			continue
		}
		took, bad := p.Wait, p.State == Red
		if job != "" {
			took, bad = 0, false
			for k := range p.Nodes {
				n := &p.Nodes[k]
				if n.Job == nil {
					continue
				}
				found[name(n)] = true
				if n.called(job, h) {
					took, bad = max(took, n.Seconds()), bad || n.Job.Failed()
				}
			}
		}
		if took == 0 && !bad {
			continue // skipped: nothing waited
		}
		side.All++
		if bad || job == "" && len(p.Marred) > 0 {
			side.Red++
		}
		if bad {
			continue
		}
		sides[i].add(took, p.At)
		green[i] = append(green[i], p)
		for k := range p.Nodes {
			if n := &p.Nodes[k]; n.Job != nil && (job == "" || n.called(job, h)) {
				seen := map[string]bool{name(n): true}
				for _, s := range n.Steps {
					seen[name(n)+" › "+s.Key] = true
				}
				for what := range seen {
					ran[i][what]++
				}
			}
		}
	}
	n := [2]int{len(green[0]), len(green[1])}
	if job != "" && n[0]+n[1] == 0 {
		return nil, fmt.Errorf("no job called %q in these runs; there are: %s", job, list(sorted(found), 12))
	}
	c.Before.Pushes, c.Before.Median = n[0], stats.Median(sides[0].took)
	c.After.Pushes, c.After.Median = n[1], stats.Median(sides[1].took)
	c.Gone, c.New = vanished(ran[0], ran[1], n), vanished(ran[1], ran[0], [2]int{n[1], n[0]})

	if min(n[0], n[1]) < leastSide {
		c.Verdict = TooFew
		c.Notes = append(c.Notes, fmt.Sprintf("A verdict needs %d green pushes on each side: there are %d and %d.", leastSide, n[0], n[1]))
		return c, nil
	}
	all := rule(sides, .95)
	if job == "" {
		c.Kinds = kinds(green, naming(h, ps, (*Node).title))
	}
	if len(c.Kinds) > 1 && min(c.Kinds[0].Before, c.Kinds[0].After) >= leastSide {
		most := &c.Kinds[0]
		if all.Verdict == Unclear {
			if only := rule(most.waits, .99); only.Verdict != Unclear { // a second look has to be surer
				all, c.Only = only, most.Job
			}
		} else {
			only := rule(most.waits, .95)
			was, now := float64(most.Before)/float64(n[0]), float64(most.After)/float64(n[1])
			if !only.Moved() && math.Abs(only.Est) < math.Abs(all.Est)/2 && math.Abs(was-now) >= .1 {
				c.Notes = append(c.Notes, fmt.Sprintf("Pushes that run %s take about as long as before. What changed is how many do: %s of them before, %s since.", code(most.Job), Percent(was), Percent(now)))
			}
		}
	}
	c.Verdict, c.Shift, c.Low, c.High, c.Notes = all.Verdict, all.Est, all.Lo, all.Hi, append(c.Notes, all.notes...)
	if c.After.Red > 0 {
		if p := stats.MoreOften(c.Before.Red, c.Before.All, c.After.Red, c.After.All); p < .05 {
			c.Redder = p
		}
	}
	if len(c.Gone) > 0 && c.Verdict == Faster {
		c.Notes = append(c.Notes, "Some of what ran before doesn't run any more. Check that the time saved isn't a check lost.")
	}
	return c, nil
}

type ruling struct {
	stats.Shift
	Verdict Verdict
	notes   []string
}

// rule says whether a time changed at the moment between two series: by more than chance explains, by enough to notice,
// and then rather than on another day. When it clearly changed another day as well, only the runs in between count.
func rule(sides [2]series, sure float64) (r ruling) {
	before, since := sides[0].nearest(false)
	after, until := sides[1].nearest(true)
	var other []time.Time
	for _, t := range []time.Time{since, until} {
		if !t.IsZero() {
			other = append(other, t)
		}
	}
	r.Shift, r.Verdict = stats.Compare(before.took, after.took, sure), Unclear
	if r.Moved() {
		at := slices.Concat(before.at, after.at)
		if k := stats.Elsewhere(slices.Concat(before.took, after.took), len(before.at)); k > 0 {
			other = []time.Time{at[k]}
		} else if math.Abs(r.Est) < max(2, .02*stats.Median(before.took)) {
			r.notes = append(r.notes, "The shift is too small to matter.")
		} else if r.Verdict = Slower; r.Est < 0 {
			r.Verdict = Faster
		}
	}
	if len(other) == 0 {
		return
	}
	var when []string
	for _, t := range other {
		when = append(when, t.UTC().Format("Jan 2, 15:04 UTC"))
	}
	days := strings.Join(when, " and ")
	if r.Verdict == Unclear {
		r.notes = append(r.notes, fmt.Sprintf("The times did move, but around %s rather than at this change. `gh ciwait trend` shows which jobs did.", days))
	} else {
		r.notes = append(r.notes, fmt.Sprintf("The times also moved around %s, for another reason. So only the pushes in between count: %d before the change and %d after it.", days, len(before.took), len(after.took)))
	}
	return
}

// nearest returns the part of a series next to the change in which the level stays the same, and the moment it changed
// on the far side of that; the zero time when it never did.
func (s series) nearest(after bool) (part series, moved time.Time) {
	for {
		k, p := stats.ChangePoint(s.took, leastSide)
		if p > .01 {
			return s, moved
		}
		if moved = s.at[k]; after {
			s = series{s.took[:k], s.at[:k]}
		} else {
			s = series{s.took[k:], s.at[k:]}
		}
	}
}

// kinds sorts the pushes of both sides by the longest job each one ran, the kind that is waited for most first. Only
// jobs that run on both sides tell them apart: one that the change added or renamed says nothing about the push.
func kinds(sides [2][]*Push, name func(*Node) string) (out []Kind) {
	type job struct {
		name string
		took []float64
		on   [2]bool
	}
	jobs := map[string]*job{}
	for i, ps := range sides {
		for _, p := range ps {
			for k := range p.Nodes {
				n := &p.Nodes[k]
				if !n.Waited {
					continue
				}
				if jobs[n.ID] == nil {
					jobs[n.ID] = &job{name: name(n)}
				}
				j := jobs[n.ID]
				j.took, j.on[i] = append(j.took, n.Seconds()), true
			}
		}
	}
	long := map[string]float64{}
	for id, j := range jobs {
		if j.on[0] && j.on[1] {
			long[id] = stats.Median(j.took)
		}
	}
	by := map[string]*Kind{}
	for i, ps := range sides {
		for _, p := range ps {
			top := ""
			for k := range p.Nodes {
				if id := p.Nodes[k].ID; p.Nodes[k].Waited && (long[id] > long[top] || long[id] == long[top] && long[id] > 0 && id < top) {
					top = id
				}
			}
			if top == "" {
				continue
			}
			if by[top] == nil {
				by[top] = &Kind{Job: jobs[top].name}
			}
			by[top].waits[i].add(p.Wait, p.At)
		}
	}
	for _, id := range sorted(by) {
		k := by[id]
		if k.Before, k.After = len(k.waits[0].took), len(k.waits[1].took); k.Before+k.After < 3 {
			continue
		}
		k.Was, k.Now = stats.Median(k.waits[0].took), stats.Median(k.waits[1].took)
		out = append(out, *k)
	}
	if len(out) < 2 {
		return nil
	}
	total := func(k Kind) float64 { return stats.Sum(k.waits[0].took) + stats.Sum(k.waits[1].took) }
	slices.SortStableFunc(out, func(a, b Kind) int { return -cmp.Compare(total(a), total(b)) })
	return out
}

// vanished lists what ran in most pushes of one side and in none of the other: jobs first, and the steps of the jobs
// that are still there.
func vanished(here, there map[string]int, of [2]int) (out []string) {
	if of[0] == 0 || of[1] == 0 {
		return nil
	}
	gone := map[string]bool{}
	for _, name := range sorted(here) {
		if 2*here[name] < of[0] || there[name] > 0 {
			continue
		}
		if job, _, step := strings.Cut(name, " › "); step && gone[job] {
			continue
		}
		gone[name] = true
		out = append(out, name)
	}
	slices.Sort(out)
	return
}
