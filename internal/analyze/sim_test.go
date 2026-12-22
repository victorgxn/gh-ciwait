package analyze

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/github"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// world is a CI to simulate. The same push, job and step always draw the same luck, so two worlds that differ in one
// thing can be compared push by push.
type world struct {
	yaml   string
	seed   uint64
	pushes int
	every  time.Duration
	legs   map[string][]string // the names a matrix job shows

	step   func(push int, job, step string, luck float64) float64 // seconds; luck is around 1
	wait   func(push int, job string, luck float64) float64
	fail   func(push int, job string, attempt int) string // the step that fails, if any
	branch func(push int) string
	labels []string
	runner func(leg string) string // the label of one matrix job, where they differ
	public bool
	twice  func(push int) bool
	needs  func(job string, needs []string) []string // to try another graph with the same file
	skips  func(push int, job string) bool           // what an `if:` or a path filter leaves out
}

var start = time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)

func (w world) luck(parts ...any) float64 {
	h := fnv.New64a()
	fmt.Fprint(h, parts...)
	r := rand.New(rand.NewPCG(w.seed, h.Sum64()))
	return math.Exp(.08 * r.NormFloat64())
}

func (w world) chance(parts ...any) float64 {
	h := fnv.New64a()
	fmt.Fprint(h, parts...)
	return rand.New(rand.NewPCG(w.seed+99, h.Sum64())).Float64()
}

// history plays the world and returns what GitHub would list.
func (w world) history(t testing.TB) *github.History {
	t.Helper()
	const file = ".github/workflows/ci.yml"
	def, err := workflow.Parse(file, []byte(w.yaml), nil)
	if err != nil {
		t.Fatal(err)
	}
	if w.every == 0 {
		w.every = 90 * time.Minute
	}
	h := &github.History{Repo: "acme/shop", URL: "https://github.com/acme/shop", DefaultBranch: "main", Private: !w.public,
		Workflows: map[string]*workflow.Workflow{file: def}, Pushed: map[string][]*ci.Run{}, Next: map[string]time.Time{}}
	var ids []string
	jobs := map[string]*workflow.Job{}
	for i := range def.Jobs {
		jobs[def.Jobs[i].ID] = &def.Jobs[i]
		ids = append(ids, def.Jobs[i].ID)
	}
	slices.Sort(ids)
	for i := range w.pushes {
		created := start.Add(time.Duration(i) * w.every)
		r := &ci.Run{ID: int64(i + 1), Name: def.Name, Path: file, Event: "pull_request", Status: "completed", Conclusion: "success", Attempt: 1,
			Created: created, SHA: fmt.Sprintf("%040d", i), Branch: fmt.Sprintf("feat/%d", i), Read: true}
		if w.branch != nil {
			r.Branch = w.branch(i)
		}
		r.HeadRepo.FullName = h.Repo
		from := created
		for attempt := 1; attempt <= 3; attempt++ {
			ended, ok, bad := map[string]time.Time{}, map[string]bool{}, false
			for len(ended) < len(ids) {
				for _, id := range ids {
					if _, done := ended[id]; done {
						continue
					}
					needs := jobs[id].Needs
					if w.needs != nil {
						needs = w.needs(id, needs)
					}
					ready, blocked, skip := from, false, w.skips != nil && w.skips(i, id)
					for _, n := range needs {
						if e, done := ended[n]; !done {
							blocked = true
						} else if e.After(ready) {
							ready = e
						}
						skip = skip || !ok[n]
					}
					if blocked {
						continue
					}
					ended[id], ok[id] = ready, !skip
					if skip {
						r.Jobs = append(r.Jobs, ci.Job{Name: id, Attempt: attempt, Conclusion: "skipped", Created: ready, Start: ready, End: ready})
						continue
					}
					legs := w.legs[id]
					if legs == nil {
						legs = []string{id}
					}
					for _, leg := range legs {
						j := w.job(i, attempt, leg, jobs[id], ready)
						if j.Conclusion == "failure" {
							ok[id], bad = false, true
						}
						if j.End.After(ended[id]) {
							ended[id] = j.End
						}
						r.Jobs = append(r.Jobs, j)
					}
				}
			}
			for _, e := range ended {
				if e.After(r.Updated) {
					r.Updated = e
				}
			}
			r.Attempt = attempt
			if !bad {
				r.Conclusion = "success"
				break
			}
			r.Conclusion = "failure"
			if w.fail(i, "", attempt+1) == "stop" {
				break
			}
			from = r.Updated.Add(20 * time.Minute)
		}
		h.Runs = append(h.Runs, r)
		if w.twice != nil && w.twice(i) {
			again := *r
			again.ID, again.Event, again.Jobs = int64(100000+i), "push", nil
			h.Pushed[r.SHA] = append(h.Pushed[r.SHA], &again)
		}
	}
	for i, r := range h.Runs[1:] {
		if old := h.Runs[i]; old.Branch == r.Branch {
			h.Next[old.SHA] = r.Created
		}
	}
	h.From, h.To = h.Runs[0].Created, h.Runs[len(h.Runs)-1].Created
	h.PerWeek = float64(w.pushes) * float64(7*24*time.Hour) / float64(h.To.Sub(h.From))
	return h
}

func (w world) job(push, attempt int, leg string, def *workflow.Job, ready time.Time) ci.Job {
	queued := ready.Add(time.Second)
	lag := 4 * w.luck("wait", push, leg, attempt)
	if w.wait != nil {
		lag = w.wait(push, leg, w.luck("wait", push, leg, attempt))
	}
	at := queued.Add(time.Duration(lag) * time.Second)
	labels := w.labels
	if labels == nil {
		labels = []string{"ubuntu-latest"}
	}
	if w.runner != nil {
		labels = []string{w.runner(leg)}
	}
	j := ci.Job{ID: int64(push)*1000 + int64(attempt), Name: leg, Attempt: attempt, Conclusion: "success", Created: queued, Start: at, Labels: labels, Runner: "GitHub Actions 7"}
	bad := ""
	if w.fail != nil {
		bad = w.fail(push, leg, attempt)
	}
	steps := append([]workflow.Step{{Name: "Set up job"}}, def.Steps...)
	stopped := false
	var beside []int // steps in the background, by their place in j.Steps
	for k, d := range append(steps, workflow.Step{Name: "Complete job"}) {
		n := d.Name
		switch {
		case n != "":
		case d.Uses != "":
			n = "Run " + d.Uses
		case d.Run != "":
			n = "Run " + strings.TrimSpace(strings.Split(d.Run, "\n")[0])
		case d.Idle:
			n = workflow.Group
		}
		s := ci.Step{Name: n, Conclusion: "success", Start: at}
		last := k == len(steps)
		if d.Idle || last { // the job stands still until the others end
			for _, i := range beside {
				if n == workflow.Group && j.Steps[i].Start.Before(s.Start) {
					s.Start = j.Steps[i].Start
				}
				if e := j.Steps[i].End; d.Stops {
					j.Steps[i].End = at
				} else if e.After(at) {
					at = e
				}
			}
			beside = nil
			if d.Idle {
				s.End = at
				j.Steps = append(j.Steps, s)
				continue
			}
			s.Start = at
		}
		if stopped && !last {
			s.Conclusion, s.Start = "skipped", time.Time{}
			j.Steps = append(j.Steps, s)
			continue
		}
		took := 2 * w.luck(push, leg, n)
		if k > 0 && !last {
			took = w.step(push, leg, n, w.luck(push, leg, n))
		}
		s.End = at.Add(time.Duration(math.Round(took)) * time.Second)
		if d.Background {
			beside = append(beside, len(j.Steps))
		} else {
			at = s.End
		}
		if n == bad {
			s.Conclusion, j.Conclusion, stopped = "failure", "failure", true
		}
		j.Steps = append(j.Steps, s)
	}
	j.End = at
	return j
}

const plain = `
name: CI
on:
  push: {branches: [main]}
  pull_request:
concurrency: {group: "${{ github.ref }}", cancel-in-progress: true}
jobs:
  lint:
    runs-on: ubuntu-latest
    timeout-minutes: 10
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-node@v6
        with: {cache: npm}
      - name: Install dependencies
        run: npm ci
      - run: npm run lint
  test:
    runs-on: ubuntu-latest
    timeout-minutes: 10
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-node@v6
        with: {cache: npm}
      - name: Install dependencies
        run: npm ci
      - run: npm test
`

// usual gives every step a fixed length, by the first of these names it holds.
func usual(took map[string]float64) func(int, string, string, float64) float64 {
	return func(_ int, job, step string, luck float64) float64 {
		for _, k := range []string{job + "/" + step, step} {
			if s, ok := took[k]; ok {
				return s * luck
			}
		}
		return 3 * luck
	}
}

var quick = map[string]float64{"Install dependencies": 12, "Run npm run lint": 20, "Run npm test": 45}

// waited adds up how long a history's green pushes waited, from a moment on.
func waited(h *github.History, since time.Time) (sum float64, n int) {
	ps, _ := pushes(h, nil)
	for _, p := range ps {
		if p.State == Green && !p.At.Before(since) {
			sum, n = sum+p.Wait, n+1
		}
	}
	return
}

// until plays one world up to a push and another from there on, whose files are today's.
func (w world) until(t testing.TB, push int, then world) *github.History {
	t.Helper()
	h, later := w.history(t), then.history(t)
	h.Runs, h.Workflows = append(h.Runs[:push:push], later.Runs[push:]...), later.Workflows
	return h
}

// did is one job of a run written by hand. Its times are seconds since the push, and its steps, each a name and the
// seconds it took, follow one another; the last one ends as the job does.
func did(name, result string, queued, from, to int, steps ...any) ci.Job {
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	j := ci.Job{Name: name, Attempt: 1, Conclusion: result, Created: at(queued), Start: at(from), End: at(to), Runner: "r", Labels: []string{"ubuntu-latest"}}
	for i := 0; i < len(steps); i += 2 {
		s := ci.Step{Name: steps[i].(string), Conclusion: "success", Start: at(from), End: at(from + steps[i+1].(int))}
		if from = from + steps[i+1].(int); i == len(steps)-2 {
			s.Conclusion = result
		}
		j.Steps = append(j.Steps, s)
	}
	return j
}

// byHand returns a history of runs written by hand, a push every three hours. files are the workflows by file name.
func byHand(t testing.TB, files map[string]string, pushes int, runs func(push int) []*ci.Run) *github.History {
	t.Helper()
	const dir = ".github/workflows/"
	h := &github.History{Repo: "acme/shop", URL: "https://github.com/acme/shop", DefaultBranch: "main", Private: true,
		Workflows: map[string]*workflow.Workflow{}, Pushed: map[string][]*ci.Run{}, Next: map[string]time.Time{}}
	for name, src := range files {
		w, err := workflow.Parse(dir+name, []byte(src), func(uses string) ([]byte, bool) {
			f, ok := files[strings.TrimPrefix(uses, "./"+dir)]
			return []byte(f), ok
		})
		if err != nil {
			t.Fatal(err)
		}
		h.Workflows[dir+name] = w
	}
	for i := range pushes {
		later := time.Duration(i) * 3 * time.Hour
		for _, r := range runs(i) {
			if r.Path == "" {
				r.Path = "ci.yml"
			}
			if r.Branch == "" {
				r.Branch = fmt.Sprint("feat/", i)
			}
			r.ID, r.SHA, r.Path, r.Status, r.Read = int64(len(h.Runs)+1), fmt.Sprintf("%040d", i), dir+r.Path, "completed", true
			if r.HeadRepo.FullName = h.Repo; r.Created.IsZero() {
				r.Created = start
			}
			r.Created, r.Attempt, r.Conclusion = r.Created.Add(later), max(1, r.Attempt), cmp.Or(r.Conclusion, "success")
			for k := range r.Jobs {
				j := &r.Jobs[k]
				j.Created, j.Start, j.End = j.Created.Add(later), j.Start.Add(later), j.End.Add(later)
				for s := range j.Steps {
					j.Steps[s].Start, j.Steps[s].End = j.Steps[s].Start.Add(later), j.Steps[s].End.Add(later)
				}
				if j.End.After(r.Updated) {
					r.Updated = j.End
				}
			}
			h.Runs = append(h.Runs, r)
		}
	}
	h.From, h.To = h.Runs[0].Created, h.Runs[len(h.Runs)-1].Created
	h.PerWeek = float64(pushes) * float64(7*24*time.Hour) / max(1, float64(h.To.Sub(h.From)))
	return h
}

// one is a push with a single run of these jobs, which ended like this.
func one(result string, jobs ...ci.Job) []*ci.Run { return []*ci.Run{{Conclusion: result, Jobs: jobs}} }
