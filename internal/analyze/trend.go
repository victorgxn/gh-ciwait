package analyze

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/stats"
)

// Move is a job that changed speed for good.
type Move struct {
	Job    string    `json:"job"`
	Step   string    `json:"step,omitempty"` // the step behind most of it, when one is
	Before float64   `json:"before_seconds"`
	After  float64   `json:"after_seconds"`
	Runs   [2]int    `json:"runs"`        // on each side
	From   time.Time `json:"last_before"` // the change happened between these two runs
	To     time.Time `json:"first_after"`
	Chance float64   `json:"chance"` // of a split this clear in a history where nothing changed
	Link   string    `json:"commits"`
	File   string    `json:"file,omitempty"`
	Line   int       `json:"line,omitempty"`
}

// Trend is what changed speed in a window, and when.
type Trend struct {
	Repo   string    `json:"repo"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Pushes int       `json:"pushes"`
	Jobs   int       `json:"jobs"` // with enough runs to tell
	Wait   *Move     `json:"wait,omitempty"`
	Moves  []Move    `json:"moves"` // slower first
	Weeks  []Week    `json:"weeks"`
}

// Week is the wait of one stretch of the window.
type Week struct {
	From   time.Time `json:"from"`
	Pushes int       `json:"pushes"`
	Median float64   `json:"wait_median_seconds"`
	P90    float64   `json:"wait_p90_seconds"`
	Red    float64   `json:"red_share"`
}

const leastRuns = 20 // on both sides together, before a change can be told from chance

// Trends looks at every job's history for the moment it got slower or faster.
func Trends(h *github.History) *Trend {
	ps, _ := pushes(h, waits(h))
	v := &view{h: h, ps: ps, taken: map[string]bool{}}
	v.gather()
	t := &Trend{Repo: h.Repo, From: h.From, To: h.To, Pushes: len(ps)}

	var wait []float64
	var at []*Push
	for _, p := range ps {
		if p.State == Green && p.Wait > 0 {
			wait, at = append(wait, p.Wait), append(at, p)
		}
	}
	if len(wait) >= leastRuns {
		if c := shifted(wait, at, .01); c != nil {
			m := v.move(c)
			t.Wait = &m
		}
	}
	type series struct {
		g     *group
		name  string
		legs  int
		took  []float64
		nodes []*Node
		at    []*Push
	}
	var jobs []*series
	for _, g := range v.groups {
		by := map[string]*series{}
		for i, n := range g.nodes {
			x := by[n.Job.Name]
			if x == nil {
				x = &series{g: g, name: n.Job.Name}
				by[n.Job.Name] = x
			}
			if n.Job.OK() {
				x.took, x.nodes, x.at = append(x.took, n.Seconds()), append(x.nodes, n), append(x.at, g.pushes[i])
			}
		}
		for _, name := range sorted(by) {
			if x := by[name]; len(x.took) >= leastRuns {
				x.legs = len(by)
				jobs = append(jobs, x)
			}
		}
	}
	t.Jobs = len(jobs)
	for _, x := range jobs {
		c := shifted(x.took, x.at, odds(.01, len(jobs)))
		if c == nil {
			continue
		}
		m := v.move(c)
		if m.Job, m.Step = x.g.name, blame(x.nodes, c); x.legs > 1 {
			m.Job = x.name
		}
		if x.g.def != nil {
			m.File, m.Line = x.g.def.File, x.g.def.Line
		}
		t.Moves = append(t.Moves, m)
	}
	slices.SortStableFunc(t.Moves, func(a, b Move) int { return -cmp.Compare(a.After-a.Before, b.After-b.Before) })
	t.Weeks = weeks(ps)
	return t
}

// odds is how unlikely by chance one of many series has to be, so that all of them together raise a false alarm at most
// once in 20 times.
func odds(p float64, series int) float64 { return min(p, .05/float64(max(1, series))) }

func (v *view) move(c *change) Move {
	return Move{Before: c.before, After: c.after, Runs: [2]int{c.k, c.n - c.k}, From: c.from, To: c.to, Chance: c.p, Link: v.commits(c.from, c.to)}
}

// weeks cuts the window into at most 12 equal stretches of whole days.
func weeks(ps []*Push) (out []Week) {
	if len(ps) == 0 {
		return nil
	}
	from, to := ps[0].At.UTC().Truncate(24*time.Hour), ps[len(ps)-1].At
	days := max(1, math.Ceil(to.Sub(from).Hours()/24/12))
	span := time.Duration(days) * 24 * time.Hour
	for i := 0; i < len(ps); {
		end := from.Add(span)
		var wait []float64
		all, red := 0, 0
		for ; i < len(ps) && ps[i].At.Before(end); i++ {
			switch p := ps[i]; {
			case p.State == Green && p.Wait > 0:
				wait = append(wait, p.Wait)
				if all++; len(p.Marred) > 0 {
					red++
				}
			case p.State == Red:
				red++
				all++
			}
		}
		if all > 0 {
			out = append(out, Week{From: from, Pushes: all, Median: stats.Median(wait), P90: stats.Quantile(wait, .9), Red: float64(red) / float64(all)})
		}
		from = end
	}
	return
}
