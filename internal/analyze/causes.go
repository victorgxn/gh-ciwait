package analyze

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/stats"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// Each function here looks for one cause and returns what it finds, with the saving replayed from the runs.

// stepRun is one run of a step.
type stepRun struct {
	node *Node
	push *Push
	step *Step
}

// steps collects a group's steps by key, in the order the runs happened. Jobs that failed stopped early, so only
// those that passed count.
func (g *group) steps() (keys []string, by map[string][]stepRun) {
	by = map[string][]stepRun{}
	for i, n := range g.nodes {
		if n.Job == nil || !n.Job.OK() {
			continue
		}
		for k := range n.Steps {
			s := &n.Steps[k]
			if by[s.Key] == nil {
				keys = append(keys, s.Key)
			}
			by[s.Key] = append(by[s.Key], stepRun{n, g.pushes[i], s})
		}
	}
	return
}

func seconds(rs []stepRun) (out []float64) {
	for _, r := range rs {
		out = append(out, r.step.Seconds)
	}
	return
}

func line(rs []stepRun) int {
	for i := len(rs) - 1; i >= 0; i-- {
		if d := rs[i].step.Def; d != nil {
			return d.Line
		}
	}
	return 0
}

func claim(g *group, step string) string { return g.id + "\x00" + step }

// theirs are the steps GitHub adds, which nobody can edit.
var theirs = map[string]bool{"Set up job": true, "Complete job": true, "Set up runner": true}

// slower finds jobs that got slower part-way through the window and stayed so. What that costs is counted from then on,
// over the pushes of now.
func (v *view) slower(now *view) (out []Finding) {
	series := map[string]bool{}
	for _, g := range v.groups {
		for _, n := range g.nodes {
			series[g.id+"\x00"+n.Job.Name] = true
		}
	}
	for _, g := range v.groups {
		type leg struct {
			total []float64
			nodes []*Node
			at    []*Push
		}
		legs, names := map[string]*leg{}, []string{}
		for i, n := range g.nodes {
			if n.Job == nil || !n.Job.OK() {
				continue
			}
			l := legs[n.Job.Name]
			if l == nil {
				l = &leg{}
				legs[n.Job.Name] = l
				names = append(names, n.Job.Name)
			}
			l.total, l.nodes, l.at = append(l.total, n.Seconds()), append(l.nodes, n), append(l.at, g.pushes[i])
		}
		by, moved, best := map[*Node]float64{}, 0, (*change)(nil)
		for _, name := range names {
			l := legs[name]
			c := shifted(l.total, l.at, odds(.002, len(series)))
			if c == nil || c.after <= c.before {
				continue
			}
			moved++
			c.leg, c.step = name, blame(l.nodes, c)
			for i := c.k; i < len(l.nodes); i++ {
				by[l.nodes[i]] = c.after - c.before
			}
			if best == nil || c.after-c.before > best.after-best.before {
				best = c
			}
		}
		if best == nil {
			continue
		}
		what := code(g.name)
		if len(names) > 1 && moved == 1 {
			what = code(best.leg)
		}
		w := now.from(best.to)
		f := Finding{ID: "slower", Basis: Seen, Step: best.step, Since: w.since}
		f.at(g, 0)
		if best.step != "" {
			what = code(best.step) + " in " + code(g.name)
			f.claims = []string{claim(g, best.step)}
		}
		f.Title = fmt.Sprintf("%s got %s slower around %s", what, Dur(best.after-best.before), day(best.when(), v.h.To))
		f.Why = []string{fmt.Sprintf("Median %s before (%s), %s since (%s).", Dur(best.before), plural(best.k, "run", "runs"), Dur(best.after), plural(best.n-best.k, "run", "runs"))}
		if moved > 1 {
			f.Why = append(f.Why, fmt.Sprintf("%d of its %d matrix jobs moved.", moved, len(names)))
		}
		f.Fix = fmt.Sprintf("Look at what was merged then: %s", v.commits(best.from, best.to))
		if w.saves(&f, cuts(by)) {
			out = append(out, f)
		}
	}
	return
}

// change is a lasting step in a series of runs.
type change struct {
	leg, step     string
	k, n          int
	before, after float64
	p             float64
	from, to      time.Time // the last run before and the first after
}

func (c *change) when() time.Time { return c.to }

// shifted finds a lasting change in a series: large enough to care about, and either unlikely to be chance or so plain
// that it needs no test, as when the two levels have hardly overlapped for a whole day. A test can't tell that from
// neighbours that move together when the change is recent.
func shifted(x []float64, at []*Push, p float64) *change {
	n := len(x)
	k, chance := stats.ChangePoint(x, max(8, n/12))
	if k == 0 {
		return nil
	}
	before, after := x[:k], x[k:]
	c := &change{k: k, n: n, before: stats.Median(before), after: stats.Median(after), p: chance, from: at[k-1].At, to: at[k].At}
	if d := math.Abs(c.after - c.before); d < 5 || d < .1*c.before {
		return nil
	}
	if now := stats.Median(x[n-max(5, (n-k)/4):]); math.Abs(now-c.after) > math.Abs(now-c.before) {
		return nil // it went back since
	}
	units := map[string]bool{}
	for _, p := range at[k:] {
		units[p.Unit] = true
	}
	apart := stats.Quantile(after, .25) > stats.Quantile(before, .9) || stats.Quantile(after, .75) < stats.Quantile(before, .1)
	switch plain := apart && at[n-1].At.Sub(c.to) >= 24*time.Hour; {
	case len(units) < 3: // a pull request at work on it, which the others haven't seen yet
		return nil
	case chance > p && (!plain || len(units) < 5):
		return nil
	}
	return c
}

// blame names the step that explains most of a job's change, if one does.
func blame(nodes []*Node, c *change) string {
	before, after := map[string][]float64{}, map[string][]float64{}
	for i, n := range nodes {
		into := before
		if i >= c.k {
			into = after
		}
		for _, s := range n.Steps {
			into[s.Key] = append(into[s.Key], s.Seconds)
		}
	}
	best, most := "", .6*(c.after-c.before)
	for k, a := range after {
		if theirs[k] || len(a) < 5 {
			continue
		}
		if d := stats.Median(a) - stats.Median(before[k]); most > 0 && d >= most || most < 0 && d <= most {
			best, most = k, d
		}
	}
	return best
}

// commits links to what reached the default branch between two times.
func (v *view) commits(from, to time.Time) string {
	return fmt.Sprintf("%s/commits/%s?since=%s&until=%s", v.h.URL, v.h.DefaultBranch, from.Add(-24*time.Hour).UTC().Format("2006-01-02"), to.UTC().Format("2006-01-02"))
}

func day(t, now time.Time) string {
	if now.Sub(t) > 300*24*time.Hour {
		return t.Format("Jan 2, 2006")
	}
	return t.Format("Jan 2")
}

// misses finds set-up and clean-up steps that are fast in most runs and slow in the rest, on the same machine: what a
// cache does when it is sometimes missed.
func (v *view) misses() (out []Finding) {
	type miss struct {
		g          *group
		runs       []stepRun
		by         map[*Node]float64
		slow, all  int
		fast, late []float64
		jobs, ids  []string
		claims     []string
		extra      float64
		example    *ci.Run
		legFast    float64
		legSlow    float64
	}
	found, order := map[string]*miss{}, []string{}
	for _, g := range v.groups {
		keys, by := g.steps()
		for _, key := range keys {
			rs := by[key]
			if k := rs[0].step.Kind; theirs[key] || k != workflow.Setup && k != workflow.Post || v.taken[claim(g, key)] {
				continue
			}
			legs := map[string][]stepRun{}
			for _, r := range rs {
				legs[r.node.Job.Name] = append(legs[r.node.Job.Name], r)
			}
			for _, name := range sorted(legs) {
				l := legs[name]
				fast, from, ok := stats.TwoSpeeds(seconds(l))
				if !ok {
					continue
				}
				id := path.Base(g.nodes[0].Run.Path) + "\x00" + key
				m := found[id]
				if m == nil {
					m = &miss{g: g, by: map[*Node]float64{}}
					found[id] = m
					order = append(order, id)
				}
				if !slices.Contains(m.ids, g.id) {
					m.jobs, m.ids, m.claims = append(m.jobs, g.name), append(m.ids, g.id), append(m.claims, claim(g, key))
				}
				var late []float64
				extra := 0.0
				for _, r := range l {
					if r.step.Seconds >= from {
						m.by[r.node] = min(r.step.Seconds-fast, r.step.Most)
						late = append(late, r.step.Seconds)
						extra += r.step.Seconds - fast
						m.example = r.node.Run
					}
				}
				m.slow, m.all, m.runs = m.slow+len(late), m.all+len(l), append(m.runs, l...)
				if extra > m.extra {
					m.extra, m.legFast, m.legSlow = extra, fast, stats.Median(late)
				}
			}
		}
	}
	for _, id := range order {
		m := found[id]
		if over(m.runs, m.by) {
			continue
		}
		key := m.runs[0].step.Key
		f := Finding{ID: "cache-miss", Basis: Seen, Step: key, Examples: []string{v.example(m.example)}}
		f.at(m.g, line(m.runs))
		f.key, f.groups, f.claims = id, m.ids, m.claims
		f.Title = fmt.Sprintf("%s is slow in %s of its runs", code(key), Percent(float64(m.slow)/float64(m.all)))
		where := ""
		if len(m.jobs) > 1 {
			where = " It is so in " + list(m.jobs, 3) + "."
		}
		f.Why = []string{fmt.Sprintf("%d of %d runs take about %s, and the rest %s.%s", m.slow, m.all, Dur(m.legSlow), Dur(m.legFast), where)}
		f.Fix = "Look at the cache behind it. Its key should change only when the lockfile does, with `restore-keys` to fall back on an older one."
		if full := float64(v.h.CacheBytes) / (10 << 30); full >= .9 {
			f.Why = append(f.Why, fmt.Sprintf("The repository holds %.1f GB of caches. Unless an admin raised the limit of 10 GB, GitHub makes room by deleting the ones not used for longest, and then a run finds nothing.", 10*full))
			f.Fix = "Make room: save the large caches on the default branch only, drop the ones that are quick to make again, or raise the limit in the repository's Actions settings, which costs money past 10 GB. `gh cache list --sort size_in_bytes` shows the largest."
		}
		wf := m.g.wf
		switch {
		case m.runs[0].step.Kind == workflow.Post:
			f.Title = fmt.Sprintf("%s takes %s when it saves a cache", code(key), Dur(m.legSlow))
			f.Fix = fmt.Sprintf("Save caches on `%s` only, and just restore them in pull requests: `actions/cache/restore` there, `actions/cache/save` here. Every pull request can restore what the default branch saved.", v.h.DefaultBranch)
		case wf != nil && !v.seeded() && cached(m.g.def):
			f.Why = append(f.Why, fmt.Sprintf("No workflow with a cache runs on `%s`, and a pull request can only restore a cache saved by itself or by the branch it goes into. So the first push of each one starts with nothing.", v.h.DefaultBranch))
			f.Fix = fmt.Sprintf("Run the workflow on pushes to `%s` too, so that every pull request finds a cache.", v.h.DefaultBranch)
			f.Patch = "on:\n  push:\n    branches: [" + plainYAML(v.h.DefaultBranch) + "]"
			f.File, f.Line = wf.Path, 1
		}
		if v.saves(&f, cuts(m.by)) {
			out = append(out, f)
		}
	}
	return
}

// over reports whether the slow runs of a step stopped some time ago: too many pushes have come since the last one for
// that to be luck.
func over(runs []stepRun, slow map[*Node]float64) bool {
	hit, at := map[*Push]bool{}, []*Push(nil)
	for _, r := range runs {
		if _, seen := hit[r.push]; !seen {
			at = append(at, r.push)
		}
		_, is := slow[r.node]
		hit[r.push] = hit[r.push] || is
	}
	slices.SortStableFunc(at, func(a, b *Push) int { return b.At.Compare(a.At) })
	since, all := slices.IndexFunc(at, func(p *Push) bool { return hit[p] }), 0
	for _, is := range hit {
		if is {
			all++
		}
	}
	return stopped(all, len(at), since)
}

// stopped reports whether what hit some of the pushes has ended: it would be odd for so many to have gone without since.
func stopped(hits, pushes, since int) bool {
	luck := 1.0
	for i := range hits {
		luck *= float64(pushes-since-i) / float64(pushes-i)
	}
	return luck < .01
}

// seeded reports whether some workflow saves caches on the default branch, where every pull request can use them.
func (v *view) seeded() bool {
	for _, w := range v.h.Workflows {
		if !w.Push(v.h.DefaultBranch) && !w.Scheduled {
			continue
		}
		if slices.ContainsFunc(w.Jobs, func(j workflow.Job) bool { return cached(&j) }) {
			return true
		}
	}
	return false
}

func sorted[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var (
	// These keep a cache unless told not to.
	keepsCache = regexp.MustCompile(`(?i)^(?:actions/setup-go|astral-sh/setup-uv|actions-rust-lang/setup-rust-toolchain|gradle/(?:actions/setup-gradle|gradle-build-action)|jdx/(?:mise|rtx)-action)(?:@|$)`)
	// And these only when asked to. Any other action that sets things up may well do it, and nobody can tell from here.
	asksCache  = regexp.MustCompile(`(?i)^(?:actions/(?:setup-|checkout)|pnpm/action-setup|oven-sh/setup-bun|denoland/setup-deno|ruby/setup-ruby|shivammathur/setup-php|subosito/flutter-action|erlef/setup-beam|dtolnay/rust-toolchain|docker/setup-)`)
	setsUp     = regexp.MustCompile(`(?i)^\./|setup|set-up|bootstrap|install|prepare`)
	cacheInput = regexp.MustCompile(`^(?:cache|cache-(?:from|to)|(?:bundler|enable|pub|package-manager|yarn|npm)-cache)$`)
)

// cached reports whether a job asks for a cache, or may do so where the file doesn't show it.
func cached(j *workflow.Job) bool {
	return j != nil && slices.ContainsFunc(j.Steps, func(s workflow.Step) bool {
		on, off := false, false
		for k, v := range s.With {
			if cacheInput.MatchString(k) {
				on, off = on || v != "" && v != "false", off || v == "false"
			}
		}
		switch {
		case s.Uses == "" || off && !on:
			return false
		case on || keepsCache.MatchString(s.Uses) || strings.Contains(strings.ToLower(s.Uses), "cache"):
			return true
		}
		return setsUp.MatchString(s.Uses) && !asksCache.MatchString(s.Uses)
	})
}

// serial finds jobs that run several independent checks one after another.
func (v *view) serial() (out []Finding) {
	for _, g := range v.groups {
		type leg struct {
			took         map[string][]float64
			setup, saved []float64
		}
		by, legs, runs, defs := map[*Node]float64{}, map[string]*leg{}, map[string]int{}, map[string]*workflow.Step{}
		var keys []string
		check := func(s *Step) bool {
			return s.Kind.Check() && !s.Beside && s.Seconds >= 5 && (s.Def == nil || !s.Def.Makes && !s.Def.Background)
		}
		g.runs(func(n *Node) {
			sum, most, count, before := 0.0, 0.0, 0, 0.0
			for i := range n.Steps {
				switch s := &n.Steps[i]; {
				case check(s):
					sum, most, count = sum+s.Seconds, max(most, s.Seconds), count+1
				case !s.Kind.Check() && s.Kind != workflow.Post && count == 0:
					before += s.Seconds
				}
			}
			if count < 2 {
				return
			}
			l := legs[n.Job.Name]
			if l == nil {
				l = &leg{took: map[string][]float64{}}
				legs[n.Job.Name] = l
			}
			for i := range n.Steps {
				if s := &n.Steps[i]; check(s) {
					if runs[s.Key]++; runs[s.Key] == 1 {
						keys = append(keys, s.Key)
					}
					l.took[s.Key], defs[s.Key] = append(l.took[s.Key], s.Seconds), s.Def
				}
			}
			by[n], l.setup, l.saved = sum-most, append(l.setup, before), append(l.saved, sum-most)
		})
		keys = slices.DeleteFunc(keys, func(k string) bool { return runs[k] < len(by)/3 })
		if len(keys) < 2 {
			continue
		}
		name := "" // the matrix job where it matters most: a mix of a slow system and a fast one describes neither
		for _, k := range sorted(legs) {
			if name == "" || stats.Median(legs[k].saved) > stats.Median(legs[name].saved) {
				name = k
			}
		}
		sum, longest, line := 0.0, 0.0, 0
		var checks []*workflow.Step
		for _, k := range keys {
			m := stats.Median(legs[name].took[k])
			sum, longest = sum+m, max(longest, m)
			if checks = append(checks, defs[k]); line == 0 && defs[k] != nil {
				line = defs[k].Line
			}
		}
		prepare, where := stats.Median(legs[name].setup), ""
		if len(legs) > 1 {
			where = "In " + code(name) + ", "
		}
		f := Finding{ID: "one-by-one", Basis: Likely}
		f.at(g, line)
		f.Title = fmt.Sprintf("%s runs %d checks one after another", code(g.name), len(keys))
		f.Why = []string{fmt.Sprintf("%s%s take %s together, and the longest takes %s. They only check the code, so none should need another's result.", where, list(keys, 4), Dur(sum), Dur(longest))}
		apart := fmt.Sprintf("a job of its own, which repeats about %s of preparation on another machine", Dur(prepare))
		switch group, follow := beside(g.def, checks); {
		case !v.cloud():
			f.Fix = "Give each " + apart + ". They then run at the same time."
		case follow:
			f.Fix = "Put them under `parallel`, so that they start together on the same machine. They share its cores, files and ports: if they slow each other down or clash, give the longest " + apart + "."
			f.Patch = group
		default:
			f.Fix = "Start all but the last with `background: true`, so that the job goes on beside them, and `wait` for them before anything that should only happen once they pass. They share the machine's cores, files and ports: if they slow each other down or clash, give the longest " + apart + "."
		}
		if v.saves(&f, cuts(by)) {
			for _, k := range keys { // making one of them shorter comes after that
				f.claims = append(f.claims, claim(g, k))
			}
			minutes := map[string]float64{}
			g.runs(func(n *Node) {
				switch label := strings.Join(n.Job.Labels, ", "); {
				case by[n] == 0:
				case v.cloud():
					minutes[label] += by[n] / 60
				default:
					minutes[label] -= float64(len(keys)-1) * prepare / 60
				}
			})
			v.cost(&f, minutes)
			out = append(out, f)
		}
	}
	return
}

// cloud reports whether the repository is on GitHub's own servers. An Enterprise Server gets new syntax much later.
func (v *view) cloud() bool {
	u, err := url.Parse(v.h.URL)
	return err == nil && (u.Host == "github.com" || strings.HasSuffix(u.Host, ".ghe.com"))
}

// beside shows checks of a job as a `parallel` group, in the file's own words. follow is false when other steps come
// between them: a later check may need what those make.
func beside(def *workflow.Job, checks []*workflow.Step) (group string, follow bool) {
	if def == nil {
		return "", false
	}
	first, last := len(def.Steps), -1
	for i := range def.Steps {
		if slices.Contains(checks, &def.Steps[i]) {
			first, last = min(first, i), i
		}
	}
	if last-first+1 != len(checks) {
		return "", false
	}
	lines := []string{"- parallel:"}
	for _, s := range checks {
		if s.Source == "" {
			return "", true
		}
		for _, l := range strings.Split(s.Source, "\n") {
			lines = append(lines, strings.TrimRight("    "+l, " "))
		}
	}
	if len(lines) > 24 {
		return "", true
	}
	return strings.Join(lines, "\n"), true
}

// part is one run of a test suite that is split into parts: a push, and what else the matrix changes, such as the browser.
type part struct {
	push  *Push
	suite string
}

// parts gathers the jobs that split one suite between them, for each time it ran.
func (g *group) parts() map[part][]*Node {
	names := map[string]bool{}
	for _, n := range g.nodes {
		names[n.Job.Name] = true
	}
	suite, out := suites(sorted(names)), map[part][]*Node{}
	for i, n := range g.nodes {
		if s := suite[n.Job.Name]; s != "" && n.Job.OK() {
			k := part{g.pushes[i], s}
			out[k] = append(out[k], n)
		}
	}
	return out
}

var (
	number = regexp.MustCompile(`\d+`)
	values = regexp.MustCompile(`\((.*)\)$`)
)

// suites tells which matrix jobs are parts of the same suite: those whose names differ only in a number that counts up
// from 0 or 1. Without such a number they are all parts of one, unless the matrix has something else in it too: then
// nobody can tell, and they are left out.
func suites(names []string) map[string]string {
	seen := map[string]map[int]bool{}
	each := func(name string, f func(suite string, part int)) {
		for _, at := range number.FindAllStringIndex(name, -1) {
			if n, err := strconv.Atoi(name[at[0]:at[1]]); err == nil {
				f(name[:at[0]]+"#"+name[at[1]:], n)
			}
		}
	}
	for _, name := range names {
		each(name, func(suite string, part int) {
			if seen[suite] == nil {
				seen[suite] = map[int]bool{}
			}
			seen[suite][part] = true
		})
	}
	out := map[string]string{}
	for _, name := range names {
		most := 1
		each(name, func(suite string, _ int) {
			has := seen[suite]
			first := 1
			if has[0] {
				first = 0
			}
			for i := range has {
				if i < first || i >= first+len(has) {
					return
				}
			}
			if len(has) >= most && len(has) > 1 {
				most, out[name] = len(has), suite
			}
		})
	}
	if len(out) > 0 || slices.ContainsFunc(names, func(n string) bool {
		m := values.FindStringSubmatch(n)
		return m == nil || strings.Contains(m[1], ",")
	}) {
		return out
	}
	for _, name := range names {
		out[name] = "all"
	}
	return out
}

// uneven finds test suites split into parts of different lengths: the longest one sets the wait.
func (v *view) uneven() (out []Finding) {
	for _, g := range v.groups {
		if g.def == nil || !g.def.Sharded {
			continue
		}
		per := g.parts()
		by, tops, means, counts := map[*Node]float64{}, []float64{}, []float64{}, []float64{}
		test := func(s *Step) bool { return s.Kind == workflow.Test }
		for _, ns := range per {
			var x []float64
			for _, n := range ns {
				x = append(x, n.of(test))
			}
			// A part under half the usual one is another suite in the same matrix: it can't take tests off the others.
			least := stats.Median(x) / 2
			ns = slices.DeleteFunc(ns, func(n *Node) bool { return n.of(test) < least })
			x = slices.DeleteFunc(x, func(s float64) bool { return s < least })
			if len(x) < 2 {
				continue
			}
			mean, top := stats.Sum(x)/float64(len(x)), slices.Max(x)
			if top < 1.25*mean {
				continue
			}
			for i, n := range ns {
				by[n] = max(0, x[i]-mean)
			}
			tops, means, counts = append(tops, top), append(means, mean), append(counts, float64(len(x)))
		}
		if len(tops) == 0 {
			continue
		}
		f := Finding{ID: "uneven-shards", Basis: Likely}
		f.atMatrix(g)
		f.Title = fmt.Sprintf("The %.0f parts of %s are uneven", stats.Median(counts), code(g.name))
		f.Why = []string{fmt.Sprintf("The slowest runs tests for %s, the average one for %s, and the push waits for the slowest.", Dur(stats.Median(tops)), Dur(stats.Median(means)))}
		f.Fix = "Split by how long each test took last time, not by the number of files. Playwright balances better with `fullyParallel`; pytest-split, Knapsack and most CI test splitters read saved timings."
		if v.saves(&f, cuts(by)) {
			for k, rs := range second(g.steps()) { // splitting it further comes after evening it out
				if rs[0].step.Kind == workflow.Test {
					f.claims = append(f.claims, claim(g, k))
				}
			}
			out = append(out, f)
		}
	}
	return
}

func second[A, B any](_ A, b B) B { return b }

// long finds the steps that decide the wait by themselves.
func (v *view) long() (out []Finding) {
	type item struct {
		id, key string
		gs      []*group
		runs    []stepRun
	}
	var items []*item
	same := map[string]*item{}
	for _, g := range v.groups {
		keys, by := g.steps()
		for _, key := range keys {
			if theirs[key] || v.taken[claim(g, key)] {
				continue
			}
			it := &item{id: claim(g, key), key: key, gs: []*group{g}, runs: by[key]}
			// Getting ready is the same work in every job of a file, with the same fix. Tests and builds aren't.
			if k := by[key][0].step.Kind; k == workflow.Setup || k == workflow.Post {
				it.id = g.nodes[0].Run.Path + "\x00" + key
				if o := same[it.id]; o != nil {
					o.gs, o.runs = append(o.gs, g), append(o.runs, it.runs...)
					continue
				}
				same[it.id] = it
			}
			items = append(items, it)
		}
	}
	for _, it := range items {
		g, rs, key := it.gs[0], it.runs, it.key
		var most []float64
		for _, x := range seconds(rs) {
			if x >= 10 {
				most = append(most, x)
			}
		}
		if len(most) == 0 {
			continue
		}
		took, often := stats.Median(most), float64(len(most))/float64(len(rs))
		s := rs[len(rs)-1].step
		f := Finding{ID: "long-step", Basis: UpTo, Step: key}
		if f.at(g, line(rs)); s.Kind == workflow.Test && g.def != nil && g.def.Matrix {
			f.atMatrix(g)
		}
		f.key, f.groups = it.id, nil
		for _, g := range it.gs {
			f.groups, f.claims = append(f.groups, g.id), append(f.claims, claim(g, key))
		}
		share, on := 1.0, "in "+code(g.name)
		if leg, top := slowest(rs); leg != "" && top > 1.3*took {
			took, on = top, "in "+code(leg)
		}
		if len(it.gs) > 1 {
			on = fmt.Sprintf("in each of %d jobs", len(it.gs))
		}
		if often < .6 {
			on += fmt.Sprintf(", in %s of its runs", Percent(often))
		}
		f.Title = fmt.Sprintf("%s takes %s %s", code(key), Dur(took), on)
		f.Fix = v.advice(s, g)
		again := repeated(g)
		if s.Kind == workflow.Test && took < again {
			f.Fix = fmt.Sprintf("The rest of the job takes longer, %s, and every part of a split suite would repeat it. So make that shorter first, and run these tests on every core of the machine.", Dur(again))
		} else if s.Kind == workflow.Test {
			f.ID, f.Basis, share = "split-tests", Likely, .5
			f.Title = fmt.Sprintf("%s takes %s on one machine %s", code(key), Dur(took), on)
			if g.def != nil && g.def.Sharded {
				var each []float64
				for _, ns := range g.parts() {
					each = append(each, float64(len(ns)))
				}
				f.Fix = "Split the suite into twice as many parts."
				if n := int(stats.Median(each) + .5); n > 1 {
					f.Title = fmt.Sprintf("%s takes %s in each of %d parts", code(key), Dur(took), n)
					f.Fix = fmt.Sprintf("Split the suite into %d parts instead of %d.", 2*n, n)
				}
			}
		}
		if s.Kind == workflow.Setup && installs(s) && !cached(g.def) && g.def != nil {
			f.ID = "no-cache"
			f.Title = fmt.Sprintf("%s downloads everything again on every push", code(key))
			f.Why = append(f.Why, fmt.Sprintf("It takes %s, and no step of %s asks for a cache.", Dur(took), code(g.name)))
		}
		cut := map[*Node]float64{}
		for _, r := range rs {
			cut[r.node] += min(share*r.step.Seconds, r.step.Most)
		}
		if !v.saves(&f, cuts(cut)) || f.order < leastShare/2*v.usual {
			continue
		}
		if share < 1 {
			f.Why = append(f.Why, fmt.Sprintf("The figure is for twice the machines with half the tests each. Each one repeats the rest of the job, about %s.", Dur(again)))
			extra := map[string]float64{}
			g.runs(func(n *Node) { extra[strings.Join(n.Job.Labels, ", ")] -= again / 60 })
			v.cost(&f, extra)
		} else {
			f.Why = append(f.Why, "The figure is what would go if the step took no time: the ceiling for any fix.")
		}
		out = append(out, f)
	}
	return
}

// slowest returns the matrix job where a step takes longest.
func slowest(rs []stepRun) (leg string, took float64) {
	by := map[string][]float64{}
	for _, r := range rs {
		by[r.node.Job.Name] = append(by[r.node.Job.Name], r.step.Seconds)
	}
	for _, name := range sorted(by) {
		if m := stats.Median(by[name]); len(by) > 1 && m > took {
			leg, took = name, m
		}
	}
	return
}

// repeated is what every machine of a split suite would do again: all of the job but its checks.
func repeated(g *group) float64 {
	var x []float64
	g.runs(func(n *Node) { x = append(x, n.of(func(s *Step) bool { return !s.Kind.Check() })) })
	return stats.Median(x)
}

var installWord = regexp.MustCompile(`(?i)\b(?:npm|yarn|pnpm|bun|pip3?|uv|poetry|pdm|pipenv|bundle|composer|cargo|go mod|mix|flutter pub|dotnet restore|nuget)\b.*\b(?:ci|i|install|sync|fetch|download|get|restore)\b|^yarn\b`)

func installs(s *Step) bool {
	return s.Def != nil && slices.ContainsFunc(strings.Split(s.Def.Run, "\n"), func(l string) bool { return installWord.MatchString(strings.TrimSpace(l)) })
}

// hint is the usual way to make a kind of step faster. When the job already does what it says, then is what is left.
type hint struct {
	match *regexp.Regexp
	fix   string
	have  *regexp.Regexp
	then  string
}

var hints = []hint{ // the first that matches
	{match: regexp.MustCompile(`(?i)actions/setup-(?:go|node|python|java|dotnet)`),
		fix: "Most of it is usually unpacking its cache, which is slowest on Windows. The log shows the cache's size: keep it small, or turn it off where downloading again is quicker."},
	{match: regexp.MustCompile(`(?i)actions/checkout|^check ?out`),
		fix: "Fetch less: `fetch-depth: 1` if nothing reads the history, or `filter: blob:none` to get it without old file contents. Large files belong in LFS, fetched only where they are used."},
	{match: regexp.MustCompile(`(?i)sonar|codeql|snyk|semgrep|trivy|grype`),
		fix: "A scan seldom has to end before a merge. Let it report on the pull request without being a required check, or run it on the default branch."},
	{match: regexp.MustCompile(`(?i)playwright install`),
		fix: "Install only the browser the tests use, and without its window if they run headless: `playwright install --with-deps --only-shell chromium`. Or run the job in the image that already has the browsers, `mcr.microsoft.com/playwright`. Playwright advises against caching them: that takes about as long as the download."},
	{match: regexp.MustCompile(`(?i)cypress install`),
		fix: "Keep `~/.cache/Cypress` between runs, with the lockfile's hash in the key."},
	{match: regexp.MustCompile(`(?i)docker|buildx|bake`),
		fix:  "Keep the image's layers between runs: `cache-from: type=gha` and `cache-to: type=gha,mode=max` in docker/build-push-action. Copy the lockfile and install before copying the code.",
		have: regexp.MustCompile(`(?i)cache-from|cache-to|type=(?:gha|registry)|\bdepot\b`),
		then: "It already keeps layers between runs. The log shows which ones it builds again: what changes with every commit belongs at the end of the Dockerfile, after the lockfile and the install."},
	{match: regexp.MustCompile(`(?i)gradle|mvn|maven`),
		fix:  "Turn on the build cache and let gradle/actions/setup-gradle keep it between runs; for Maven, its build cache extension.",
		have: regexp.MustCompile(`(?i)setup-gradle`),
		then: "setup-gradle already keeps what it downloads. With `org.gradle.caching=true` it keeps the results of tasks too, from the runs on the default branch."},
	{match: regexp.MustCompile(`(?i)cargo|rust`),
		fix:  "Keep compiled dependencies between runs with Swatinem/rust-cache or sccache, and build once for lint and tests.",
		have: regexp.MustCompile(`(?i)rust-cache|sccache|rust-workspace-cache|actions/cache`),
		then: "The job already keeps a cache, so most of this is probably the workspace's own crates. sccache can keep those too, and `debug = \"line-tables-only\"` in the profile that CI uses makes compiling and linking shorter."},
	{match: regexp.MustCompile(`(?i)next build|\bnext\b`),
		fix:  "Keep `.next/cache` between runs, so Next.js compiles only what changed.",
		have: regexp.MustCompile(`\.next/cache`),
		then: "The job already keeps `.next/cache`. See in the log that it is found: the key should fall back to an older one through `restore-keys`."},
	{match: regexp.MustCompile(`(?i)turbo|\bnx\b|lerna`),
		fix: "Turn on the remote cache, so work already done for the same inputs is downloaded instead of repeated."},
	{match: regexp.MustCompile(`(?i)go (?:build|vet|test)|golangci`),
		fix: "Keep Go's build cache between runs. actions/setup-go does if the module is in the root of the repository; if not, name its `go.sum` in `cache-dependency-path`. It saves only when the modules change, so what it holds gets old: actions/cache with the commit in the key, and `restore-keys`, keeps it fresh."},
	{match: regexp.MustCompile(`(?i)eslint|prettier|\btsc\b|mypy|ruff|stylelint`),
		fix: "Keep the tool's own cache between runs (`eslint --cache`, `tsc --incremental`, `.mypy_cache`), or check only the files the pull request changes."},
	{match: regexp.MustCompile(`(?i)apt(?:-get)? |brew |choco `),
		fix: "Leave out what the runner image already has, or run the job in an image with the packages installed."},
	{match: regexp.MustCompile(`(?i)Initialize containers`),
		fix: "Use smaller images for the job and its services, from a registry close to the runner such as ghcr.io."},
}

// cacheStep matches an action whose whole work is to move a cache.
var cacheStep = regexp.MustCompile(`(?i)(?:^|[/-])cache(?:[/@-]|$)`)

// mentions reports whether any step of a job shows this.
func mentions(j *workflow.Job, what *regexp.Regexp) bool {
	return j != nil && what != nil && slices.ContainsFunc(j.Steps, func(s workflow.Step) bool {
		if what.MatchString(s.Uses) || what.MatchString(s.Run) {
			return true
		}
		for k, v := range s.With {
			if what.MatchString(k + ": " + v) {
				return true
			}
		}
		return false
	})
}

var download = regexp.MustCompile(`(?i)playwright install|cypress install|docker (?:compose )?(?:pull|up)|docker-compose up|supabase start`)

// advice says how such a step is usually made faster.
func (v *view) advice(s *Step, g *group) string {
	fix := advice(s, g)
	if g.wf != nil && g.wf.Events[workflow.Dynamic] {
		fix = fmt.Sprintf("A scan seldom has to end before a merge. Leave it out of the required checks, and it still reports on the pull request. To run it only on `%s`, change CodeQL from its default setup to a workflow file.", v.h.DefaultBranch)
	}
	if s.Def != nil && !s.Beside && s.Kind != workflow.Test && download.MatchString(s.Def.Run) && v.cloud() {
		fix += " It can also run beside the steps after it: `background: true` on it, and a `wait` before the tests."
	}
	return fix
}

func advice(s *Step, g *group) string {
	text := s.Key
	if s.Def != nil {
		text = s.Def.Name + "\n" + s.Def.Uses + "\n" + s.Def.Run
	}
	if s.Kind == workflow.Test {
		if g.def != nil && g.def.Matrix {
			return "Add `shard: [1, 2]` to its matrix. " + shardHow(text)
		}
		return "Run it as a matrix of 2: `shard: [1, 2]`. " + shardHow(text)
	}
	if s.Def != nil && s.Kind != workflow.Post && cacheStep.MatchString(s.Def.Uses) {
		return "It is a cache itself, so the time goes on downloading and unpacking. Keep in it only what takes longer to make again than to fetch, and see that old entries don't pile up."
	}
	for _, h := range hints {
		switch {
		case !h.match.MatchString(text):
		case mentions(g.def, h.have):
			return h.then
		default:
			return h.fix
		}
	}
	switch s.Kind {
	case workflow.Setup:
		if installs(s) && cached(g.def) {
			return "The job already keeps a cache, so most of this is putting files in place. Install only what this job needs, or keep the installed folder itself in the cache."
		}
		if installs(s) {
			return "Cache what it downloads, with the lockfile's hash as the key. The `cache` option of actions/setup-node, setup-python and setup-java does it in one line."
		}
		return "See what it downloads or builds each time, and keep that in a cache or in the runner's image."
	case workflow.Build:
		return "Keep its output between runs, so only what changed is built again. If other jobs build the same thing, build it once and pass it on as an artifact."
	case workflow.Lint:
		return "Let it check only what changed, keep its cache between runs, or give it its own job so nothing waits behind it."
	case workflow.Post:
		return fmt.Sprintf("It saves a cache or cleans up after `%s`. Save caches on the default branch only, and leave out folders that are quick to make again.", strings.TrimPrefix(s.Key, "Post "))
	}
	return "Look inside it: its log has a time on every line. Move out of the way of the checks whatever a merge doesn't need."
}

func shardHow(text string) string {
	switch t := strings.ToLower(text); {
	case strings.Contains(t, "pytest"):
		return "pytest-split does it with `--splits 2 --group ${{ matrix.shard }}`; `pytest -n auto` from pytest-xdist first uses every core of the one machine."
	case strings.Contains(t, "playwright"), strings.Contains(t, "vitest"), strings.Contains(t, "jest"):
		return "It takes `--shard=${{ matrix.shard }}/2`."
	case strings.Contains(t, "nextest"):
		return "It takes `--partition slice:${{ matrix.shard }}/2`."
	case strings.Contains(t, "cargo"):
		return "cargo-nextest runs the same tests and takes `--partition slice:${{ matrix.shard }}/2`."
	case strings.Contains(t, "cypress"):
		return "cypress-split does it with `SPLIT: 2` and `SPLIT_INDEX1: ${{ matrix.shard }}` in the step's environment."
	case strings.Contains(t, "mix test"):
		return "It takes `--partitions 2`, with `MIX_TEST_PARTITION: ${{ matrix.shard }}` in the step's environment."
	case strings.Contains(t, "manage.py test"), strings.Contains(t, "runtests.py"):
		return "Give each one its half of the apps. `--parallel` first uses every core of the one machine."
	case strings.Contains(t, "go test"):
		return "Give each one half of `go list ./...`."
	case strings.Contains(t, "rspec"), strings.Contains(t, "rails test"):
		return "parallel_tests does it with `--only-group ${{ matrix.shard }} -n 2`, and also uses every core of one machine."
	}
	return "Give each one its half of the test files: Vitest, Jest and Playwright take `--shard=${{ matrix.shard }}/2`, and most others have a plugin for it."
}

// legs finds a matrix where one system or version is much slower than the rest and holds everybody up.
func (v *view) legs() (out []Finding) {
	for _, g := range v.groups {
		if g.def == nil || !g.def.Matrix || g.def.Sharded {
			continue
		}
		took := map[string][]float64{}
		g.runs(func(n *Node) { took[n.Job.Name] = append(took[n.Job.Name], n.End) })
		if len(took) < 2 {
			continue
		}
		slow, end, next := "", 0.0, 0.0
		for _, name := range sorted(took) {
			switch m := stats.Median(took[name]); {
			case m > end:
				slow, end, next = name, m, end
			case m > next:
				next = m
			}
		}
		if end < 1.3*next || end-next < 20 {
			continue
		}
		by := map[*Node]float64{}
		g.runs(func(n *Node) {
			if n.Job.Name == slow {
				by[n] = math.Inf(1)
			}
		})
		f := Finding{ID: "slow-leg", Basis: UpTo}
		f.atMatrix(g)
		f.Title = fmt.Sprintf("%s is much slower than the rest of its matrix", code(slow))
		f.Why = []string{fmt.Sprintf("It ends %s into a push. The next slowest of the %d ends at %s.", Dur(end), len(took), Dur(next))}
		f.Fix = fmt.Sprintf("If it rarely fails alone, run it on `%s` or in the merge queue instead of on every push. If it has to stay, give it a larger runner.", v.h.DefaultBranch)
		if v.saves(&f, cuts(by)) {
			alone, runs := v.failsAlone(g, slow)
			if slices.Contains(v.h.Required, slow) {
				f.Fix += " It is a required check, so take it off that list too."
			}
			if alone == 0 {
				f.Why = append(f.Why, fmt.Sprintf("In %s it was never the only one of the matrix to fail.", plural(runs, "push", "pushes")))
			} else {
				f.Why = append(f.Why, fmt.Sprintf("It was the only one of the matrix to fail in %d of %s.", alone, plural(runs, "push", "pushes")))
			}
			out = append(out, f)
		}
	}
	return
}

func (v *view) failsAlone(g *group, leg string) (alone, runs int) {
	type result struct{ it, others bool }
	per := map[*Push]*result{}
	for i, n := range g.nodes {
		r := per[g.pushes[i]]
		if r == nil {
			r = &result{}
			per[g.pushes[i]] = r
		}
		if n.Job.Failed() {
			r.it, r.others = r.it || n.Job.Name == leg, r.others || n.Job.Name != leg
		}
	}
	for _, r := range per {
		if r.it && !r.others {
			alone++
		}
	}
	return alone, len(per)
}

// needs finds jobs that others wait for without using anything they make.
func (v *view) needs() (out []Finding) {
	byDef := map[*workflow.Job]*group{}
	for _, g := range v.groups {
		if g.def != nil {
			byDef[g.def] = g
		}
	}
	for _, g := range v.groups {
		if g.def == nil || !judge(g.def) {
			continue
		}
		var later []string
		free, first := map[*workflow.Job]bool{}, (*group)(nil)
		for i := range g.wf.Jobs {
			j := &g.wf.Jobs[i]
			if !slices.Contains(j.Needs, g.def.ID) || j.Reads[g.def.ID] || j.Gated || !harmless(j) || byDef[j] == nil {
				continue
			}
			if byDef[j].required() && !g.required() {
				continue // the order is what keeps a merge from going ahead when the first one fails
			}
			free[j] = true
			later = append(later, byDef[j].name)
			if first == nil || j.Line < first.def.Line {
				first = byDef[j]
			}
		}
		if len(free) == 0 {
			continue
		}
		f := Finding{ID: "needless-wait", Basis: Likely}
		c := Change{Free: func(n, need *Node) bool { return need.Def == g.def && free[n.Def] }}
		if !v.saves(&f, c) {
			continue
		}
		f.at(first, first.def.NeedsLine)
		f.File, f.key, f.groups = first.def.NeedsFile, g.id, nil
		for j := range free {
			f.groups = append(f.groups, byDef[j].id)
		}
		slices.Sort(later)
		var end []float64
		failed := 0
		g.runs(func(n *Node) { end = append(end, n.End) })
		for _, n := range g.nodes {
			if n.Job.Failed() {
				failed++
			}
		}
		waits := "waits"
		if len(later) > 1 {
			waits = "wait"
		}
		f.Title = fmt.Sprintf("%s %s for %s and use nothing from it", list(later, 3), waits, code(g.name))
		if len(later) == 1 {
			f.Title = strings.Replace(f.Title, "and use nothing", "and uses nothing", 1)
		}
		f.Why = []string{fmt.Sprintf("%s ends %s into a push. What waits for it reads none of its outputs and downloads none of its artifacts.", code(g.name), Dur(stats.Median(end))),
			fmt.Sprintf("Waiting only saves machine time when %s fails: %d of its %d runs did.", code(g.name), failed, len(g.nodes))}
		f.Fix = fmt.Sprintf("Take %s out of their `needs`. A merge still waits for it if it is a required check.", code(path.Base(g.def.ID)))
		out = append(out, f)
	}
	return
}

// judge reports whether a job only checks the code and leaves nothing behind.
func judge(j *workflow.Job) bool {
	checks := 0
	for _, s := range j.Steps {
		switch {
		case s.Idle:
		case s.Kind.Check():
			checks++
		case s.Kind != workflow.Setup:
			return false
		}
	}
	return checks > 0 && !j.Artifacts.Up && !j.Unread
}

// required reports whether a merge waits for the group itself.
func (g *group) required() bool {
	return slices.ContainsFunc(g.nodes, func(n *Node) bool { return n.Waited })
}

var (
	trivial   = regexp.MustCompile(`^(?:\s*(?:(?:echo|exit|printf)\b.*|true|:)\s*(?:\n|$))*$`)
	publishes = regexp.MustCompile(`(?i)\bpush\b|(?:^|[^-\w])(?:publish\w*|releas\w+|deploy\w*|goreleaser|submit|promote|rollout)\b`)
	noRelease = regexp.MustCompile(`(?i)docker/build-push-action|(?:-c|--configuration|--config|--mode)[ =]release\b`) // words that only look like it
)

// harmless reports whether a job could run before the checks pass: it checks or builds something, and doesn't deploy or
// publish it. A job that only waits for others is there to hold up the merge.
func harmless(j *workflow.Job) bool {
	if j.Unread || j.Writes {
		return false
	}
	works := false
	for _, s := range j.Steps {
		push, outputs := s.With["push"], s.With["outputs"]
		switch {
		case s.Idle:
		case s.Kind == workflow.Work && !strings.Contains(s.Uses, "upload-artifact") && !strings.Contains(strings.ToLower(s.Uses), "codecov"),
			push != "" && push != "false", strings.Contains(outputs, "push=true"), strings.Contains(outputs, "type=registry"),
			publishes.MatchString(noRelease.ReplaceAllString(s.Name+"\n"+s.Uses+"\n"+s.Run, "")):
			return false
		case s.Kind.Check() || s.Kind == workflow.Build:
			works = works || s.Uses != "" || !trivial.MatchString(s.Run)
		}
	}
	return works
}

// pool names the machines a job competes for. GitHub's standard runners share one limit on jobs at once, with a lower
// one for macOS.
func pool(labels []string) string {
	switch {
	case !hosted(labels):
		return strings.Join(labels, ", ")
	case strings.HasPrefix(strings.ToLower(labels[0]), "macos"):
		return macs
	}
	return ""
}

const macs = "\x00macos" // not a label: people call their own machines macOS

// queue finds time spent waiting for a machine, beyond the few seconds one always takes to start.
func (v *view) queue() (out []Finding) {
	waits, usual := map[string][]float64{}, map[string]float64{} // the usual wait is by label: a Mac takes longer to start
	each := map[string][]float64{}
	gated := func(n *Node) bool { return n.Job == nil || n.Def != nil && n.Def.Gated }
	for _, g := range v.groups {
		for _, n := range g.nodes {
			if !gated(n) {
				k, l := pool(n.Job.Labels), strings.Join(n.Job.Labels, ", ")
				waits[k], each[l] = append(waits[k], n.Start-n.Queued), append(each[l], n.Start-n.Queued)
			}
		}
	}
	for l, w := range each {
		usual[l] = min(45, stats.Quantile(w, .1)) // a pool that is always short of machines has no quick starts to go by
	}
	for _, k := range sorted(waits) {
		over := func(n *Node) float64 {
			if gated(n) {
				return 0
			}
			return n.Start - n.Queued - usual[strings.Join(n.Job.Labels, ", ")]
		}
		f := Finding{ID: "queue", Basis: Likely, key: k}
		if !v.saves(&f, Change{Wait: func(n *Node) float64 {
			if gated(n) || pool(n.Job.Labels) != k {
				return 0
			}
			return over(n)
		}}) {
			continue
		}
		f.Why = []string{fmt.Sprintf("Half of them get one within %s, but 1 in 10 waits over %s.", Dur(stats.Median(waits[k])), Dur(stats.Quantile(waits[k], .9)))}
		peak := ""
		if !v.h.Sampled { // a sample doesn't show what ran between its pushes
			peak = fmt.Sprintf("These pushes alone had up to %d running at the same time.", v.peak(k))
		}
		switch {
		case k == "":
			f.Title = "Jobs wait for a free machine"
			if len(waits[macs]) > 0 { // they have a limit of their own
				var systems []string
				for _, s := range []struct{ prefix, name string }{{"ubuntu", "Linux"}, {"windows", "Windows"}} {
					if slices.ContainsFunc(sorted(each), func(l string) bool { return pool([]string{l}) == "" && strings.HasPrefix(strings.ToLower(l), s.prefix) }) {
						systems = append(systems, s.name)
					}
				}
				f.Title = "Jobs wait for a free " + strings.Join(systems, " or ") + " machine"
			}
			f.Fix = "Start fewer jobs at once: cancel runs that a newer push replaces, merge the shortest jobs, and leave out of pull requests what a merge doesn't need. A larger plan allows more jobs at once."
			f.Why = append(f.Why, v.load(k), strings.TrimSpace(peak+" GitHub runs at most 20 on the Free plan, 40 on Pro, 60 on Team and 500 on Enterprise, over all the owner's repositories."))
		case k == macs:
			f.Title = "Jobs wait for a free macOS machine"
			f.Fix = fmt.Sprintf("Start fewer of them: keep in pull requests what only a Mac can find, and leave the rest to `%s` or the merge queue.", v.h.DefaultBranch)
			f.Why = append(f.Why, v.load(k), strings.TrimSpace(peak+" GitHub runs at most 5 macOS jobs at once, or 50 on Enterprise, over all the owner's repositories."))
		case strings.Contains(k, "self-hosted"):
			f.Title = fmt.Sprintf("Jobs wait for a free %s runner", code(k))
			f.Fix = "Add runners for the busy hours, or let their number follow the queue, as Actions Runner Controller does on Kubernetes."
			f.Why = append(f.Why, v.load(k), peak)
		default:
			f.Title = fmt.Sprintf("Jobs wait for a free %s runner", code(k))
			f.Fix = "Raise the limit on how many of these runners start at once, in the runner group or with whoever provides them."
			f.Why = append(f.Why, v.load(k), peak)
		}
		f.Why = slices.DeleteFunc(f.Why, func(s string) bool { return s == "" })
		if b := v.burst(k, over); b != nil && v.matters(&f) && len(v.without(b).green) >= fewestSince { // one bad day is not a habit to break
			if v.bad == nil || b.Share > v.bad.Share {
				v.bad = b
			}
			continue
		}
		out = append(out, f)
	}
	return
}

// load says how much work a push gives a pool of machines, and which jobs are most of it.
func (v *view) load(k string) string {
	jobs, by, total := 0, map[string]float64{}, 0.0
	for _, g := range v.groups {
		for _, n := range g.nodes {
			if pool(n.Job.Labels) == k {
				jobs++
				by[g.name] += n.Seconds()
				total += n.Seconds()
			}
		}
	}
	pushes := 0
	for _, p := range v.ps {
		if slices.ContainsFunc(p.Nodes, func(n Node) bool { return n.Job != nil && pool(n.Job.Labels) == k }) {
			pushes++
		}
	}
	if pushes == 0 || total == 0 {
		return ""
	}
	names := sorted(by)
	slices.SortStableFunc(names, func(a, b string) int { return -cmp.Compare(by[a], by[b]) })
	names = names[:min(3, len(names))]
	top := 0.0
	for _, n := range names {
		top += by[n]
	}
	each, minutes := int(math.Ceil(float64(jobs)/float64(pushes))), int(math.Ceil(total/60/float64(pushes)))
	return fmt.Sprintf("A push starts about %s there and uses %s, %s of it in %s.", plural(each, "job", "jobs"), plural(minutes, "machine minute", "machine minutes"), Percent(top/total), list(names, 3))
}

// Burst is a stretch of at most a day that held nearly all the waiting for machines.
type Burst struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Pushes int       `json:"pushes"`
	Median float64   `json:"wait_median_seconds"` // over its green pushes
	Share  float64   `json:"machine_wait_share"`  // of the waiting for these machines in the whole window
	pool   string
}

// hit reports whether a push asked for one of the burst's machines while it lasted.
func (b *Burst) hit(p *Push) bool {
	return slices.ContainsFunc(p.Nodes, func(n Node) bool {
		return n.Job != nil && pool(n.Job.Labels) == b.pool && !n.Job.Created.Before(b.From) && !n.Job.Created.After(b.To)
	})
}

// burst tells whether nearly all of a pool's waiting happened within 24 hours, out of several days.
func (v *view) burst(k string, over func(*Node) float64) *Burst {
	type wait struct {
		at   time.Time
		over float64
	}
	var all []wait
	days, total := map[time.Time]bool{}, 0.0
	for _, p := range v.ps {
		for i := range p.Nodes {
			if n := &p.Nodes[i]; n.Job != nil && pool(n.Job.Labels) == k {
				w := wait{n.Job.Created.UTC(), max(0, over(n))}
				all, total = append(all, w), total+w.over
				days[w.at.Truncate(24*time.Hour)] = true
			}
		}
	}
	slices.SortFunc(all, func(a, b wait) int { return a.at.Compare(b.at) })
	from, to, most, sum, first := 0, 0, 0.0, 0.0, 0
	for i, w := range all {
		for sum += w.over; w.at.Sub(all[first].at) >= 24*time.Hour; first++ {
			sum -= all[first].over
		}
		if sum > most {
			from, to, most = first, i, sum
		}
	}
	if len(days) < 4 || most < .75*total {
		return nil
	}
	for from < to && all[from].over < 60 {
		from++
	}
	for to > from && all[to].over < 60 {
		to--
	}
	b := &Burst{From: all[from].at, To: all[to].at, Share: most / total, pool: k}
	var waits []float64
	for _, p := range v.ps {
		if b.hit(p) {
			if b.Pushes++; p.State == Green && p.Wait > 0 {
				waits = append(waits, p.Wait)
			}
		}
	}
	b.Median = stats.Median(waits)
	return b
}

// peak is the most jobs of a pool that ran at one moment.
func (v *view) peak(k string) int {
	type edge struct {
		at time.Time
		by int
	}
	var es []edge
	for _, r := range v.h.Runs {
		eachJob(r, func(j *ci.Job) {
			if pool(j.Labels) == k {
				es = append(es, edge{j.Start, 1}, edge{j.End, -1})
			}
		})
	}
	slices.SortFunc(es, func(a, b edge) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.by, b.by)) })
	now, most := 0, 0
	for _, e := range es {
		now += e.by
		most = max(most, now)
	}
	return most
}

// hangs finds jobs that went on far beyond their usual time with no limit set.
func (v *view) hangs() (out []Finding) {
	type runs struct {
		def  *workflow.Job
		took []float64
		jobs []*ci.Job
		at   []*ci.Run
	}
	by := map[*workflow.Job]*runs{}
	var order []*workflow.Job
	for _, r := range v.h.Runs {
		w := v.h.Workflows[r.Path]
		if w == nil {
			continue
		}
		eachJob(r, func(j *ci.Job) {
			def := w.Job(j.Name)
			if def == nil || def.Limited || def.Unread {
				return
			}
			if by[def] == nil {
				by[def] = &runs{def: def}
				order = append(order, def)
			}
			b := by[def]
			b.took, b.jobs, b.at = append(b.took, j.Seconds()), append(b.jobs, j), append(b.at, r)
		})
	}
	for _, def := range order {
		b := by[def]
		usual, limit := stats.Median(b.took), 0.0
		stuck, lost, worst := 0, map[string]float64{}, 0.0
		var normal []float64
		var examples []string
		for i, s := range b.took {
			if s < 1800 || s < 5*usual || b.jobs[i].Conclusion == "success" {
				normal = append(normal, s)
				continue
			}
			stuck++
			lost[strings.Join(b.jobs[i].Labels, ", ")] += (s - usual) / 60
			worst = max(worst, s)
			examples = append(examples, v.example(b.at[i]))
		}
		if stuck == 0 || stuck < 2 && worst < 7200 {
			continue
		}
		limit = math.Ceil(max(10, 2*stats.Quantile(normal, .99)/60)/5) * 5
		f := Finding{ID: "no-timeout", Basis: Seen, Job: titled(def, b.jobs[0].Name), File: def.File, Line: def.Line, Examples: examples[:min(3, len(examples))]}
		f.Title = fmt.Sprintf("%s can hang for hours", code(f.Job))
		f.Why = []string{fmt.Sprintf("%s took up to %s and had to be stopped; it usually takes %s. The job sets no limit, so GitHub's 6 hours apply.", plural(stuck, "run", "runs"), Dur(worst), Dur(usual))}
		f.Fix = fmt.Sprintf("Set a limit of twice its slowest normal run: `timeout-minutes: %.0f`.", limit)
		f.Patch = fmt.Sprintf("%s:\n  timeout-minutes: %.0f", path.Base(def.ID), limit)
		v.cost(&f, lost)
		out = append(out, f)
	}
	return
}

// superseded finds runs that kept going after a newer push to the same branch made them pointless.
func (v *view) superseded() (out []Finding) {
	type waste struct {
		minutes map[string]float64
		pushes  int
		total   float64
		example string
		event   string
	}
	by := map[string]*waste{}
	for _, p := range v.ps {
		at, ok := v.h.Next[p.SHA]
		if !ok {
			continue
		}
		since := at.Sub(p.At).Seconds()
		hit := map[string]bool{}
		for i := range p.Nodes {
			n := &p.Nodes[i]
			w := v.h.Workflows[n.Run.Path]
			if n.Job == nil || w == nil || w.CancelInProgress || n.End <= since || n.Run.Event == "push" && n.Run.Branch == v.h.DefaultBranch {
				continue // every commit on the default branch deserves its own result
			}
			b := by[n.Run.Path]
			if b == nil {
				b = &waste{minutes: map[string]float64{}, event: n.Run.Event}
				by[n.Run.Path] = b
			}
			m := (n.End - max(n.Start, since)) / 60
			b.minutes[strings.Join(n.Job.Labels, ", ")] += m
			b.total += m
			b.example = v.example(n.Run)
			hit[n.Run.Path] = true
		}
		for k := range hit {
			by[k].pushes++
		}
	}
	for _, file := range sorted(by) {
		b := by[file]
		if b.pushes < 3 {
			continue
		}
		w := v.h.Workflows[file]
		f := Finding{ID: "superseded", Basis: Seen, File: file, Line: 1, Examples: []string{b.example}}
		f.Title = fmt.Sprintf("%s keeps testing commits that a newer push replaced", code(w.Name))
		f.Why = []string{fmt.Sprintf("In %d of %s the next one came while it was still running. It went on for %s of machine time that nobody was waiting for.", b.pushes, plural(len(v.ps), "push", "pushes"), Long(b.total*60))}
		f.Fix = "Cancel the old run when a new one starts. That also frees machines for the jobs that matter."
		// Runs that don't belong to a pull request get a group of their own: one that waits in a shared group is
		// cancelled when the next arrives, and commits on the default branch would go untested.
		group, each := "github.event.pull_request.number || github.run_id", "pull request"
		if b.event == "push" {
			group, each = fmt.Sprintf("github.ref == 'refs/heads/%s' && github.run_id || github.ref", v.h.DefaultBranch), "branch"
		}
		f.Patch = "concurrency:\n  group: ${{ github.workflow }}-${{ " + group + " }}\n  cancel-in-progress: true"
		if w.Concurrency {
			f.Fix = fmt.Sprintf("Add `cancel-in-progress` to the `concurrency` it already has, with a group for each %s. That also frees machines for the jobs that matter.", each)
		}
		v.cost(&f, b.minutes)
		out = append(out, f)
	}
	return
}

// rebuilt finds a merge queue that throws many builds away.
func (v *view) rebuilt() []Finding {
	pulls, gone, failed, lost := map[string]bool{}, 0, 0, map[string]float64{}
	f := Finding{ID: "queue-rebuilds", Basis: Seen}
	for _, p := range v.ps {
		if !queued.MatchString(p.Branch) {
			return nil
		}
		pulls[p.Unit] = true
		switch p.State {
		case Red:
			failed++
		case Cancelled:
			gone++
			f.Examples = append(f.Examples, v.example(p.Runs[0]))
			for i := range p.Nodes {
				if n := &p.Nodes[i]; n.Job != nil {
					lost[strings.Join(n.Job.Labels, ", ")] += billed(n.Seconds())
				}
			}
		}
	}
	if gone < 5 || 5*gone < len(v.ps) {
		return nil
	}
	f.Examples = f.Examples[max(0, len(f.Examples)-3):]
	f.Title = fmt.Sprintf("The merge queue throws %s of its builds away", Percent(float64(gone)/float64(len(v.ps))))
	f.Why = []string{fmt.Sprintf("%d of %s were cancelled and %d failed. When one fails, or its pull request leaves the queue, every build behind it starts over.", gone, plural(len(v.ps), "build", "builds"), failed)}
	if !v.h.Sampled {
		f.Why = append(f.Why, fmt.Sprintf("They were for %s.", plural(len(pulls), "pull request", "pull requests")))
	}
	f.Fix = "Fewer failures help most, since each starts the rest over. Then lower “Build concurrency” in the queue's settings, so that fewer builds are under way when one fails, and keep jumping to the top of the queue for emergencies."
	v.cost(&f, lost)
	return []Finding{f}
}

// twice finds workflows that a push starts once for the branch and once more for its pull request.
func (v *view) twice() (out []Finding) {
	type double struct {
		commits int
		minutes map[string]float64
		example string
	}
	by := map[string]*double{}
	for _, p := range v.ps {
		for _, extra := range v.h.Pushed[p.SHA] {
			d := by[extra.Path]
			if d == nil {
				d = &double{minutes: map[string]float64{}}
				by[extra.Path] = d
			}
			d.commits++
			d.example = v.example(extra)
			for i := range p.Nodes { // the second run does what the first did
				if n := &p.Nodes[i]; n.Job != nil && n.Run.Path == extra.Path {
					d.minutes[strings.Join(n.Job.Labels, ", ")] += billed(n.Seconds())
				}
			}
		}
	}
	for _, file := range sorted(by) {
		d, w := by[file], v.h.Workflows[file]
		if d.commits < 3 || w == nil {
			continue
		}
		f := Finding{ID: "runs-twice", Basis: Seen, File: file, Line: w.PushLine, Examples: []string{d.example}}
		f.Title = fmt.Sprintf("%s runs twice for the same commit", code(w.Name))
		f.Why = []string{fmt.Sprintf("In %d of %s: once for the push to the branch, once for its pull request.", d.commits, plural(len(v.ps), "push", "pushes"))}
		f.Fix = fmt.Sprintf("Limit `push` to the branches that have no pull request, such as `%s`.", v.h.DefaultBranch)
		f.Patch = "on:\n  push:\n    branches: [" + plainYAML(v.h.DefaultBranch) + "]\n  pull_request:"
		v.cost(&f, d.minutes)
		out = append(out, f)
	}
	return
}

// tiny finds groups of short jobs that are each billed as a full minute.
func (v *view) tiny() (out []Finding) {
	small := map[string]bool{}
	for _, g := range v.groups {
		if g.def == nil || g.def.Gated || g.def.Unread || len(g.def.Needs) > 0 || slices.ContainsFunc(g.wf.Jobs, func(j workflow.Job) bool { return slices.Contains(j.Needs, g.def.ID) }) {
			continue // one that comes before or after others can't move in with them
		}
		var took []float64
		for _, n := range g.nodes {
			took = append(took, n.Seconds())
		}
		small[g.id] = stats.Quantile(took, .75) < 30
	}
	minutes, jobs, together := map[string]map[string]float64{}, map[string]map[string]bool{}, map[string][]float64{}
	for _, p := range v.ps {
		type key struct{ file, label string }
		sum, bill := map[key]float64{}, map[key]float64{}
		for i := range p.Nodes {
			n := &p.Nodes[i]
			if n.Job == nil || !small[n.ID] {
				continue
			}
			if usd, ok := v.prices.Minute(n.Job.Labels); !ok || usd == 0 {
				continue
			}
			k := key{n.Run.Path, strings.Join(n.Job.Labels, ", ")}
			sum[k], bill[k] = sum[k]+n.Seconds(), bill[k]+billed(n.Seconds())
			if jobs[k.file] == nil {
				jobs[k.file] = map[string]bool{}
			}
			jobs[k.file][n.ID] = true
		}
		all := map[string]float64{}
		for k, b := range bill {
			if minutes[k.file] == nil {
				minutes[k.file] = map[string]float64{}
			}
			minutes[k.file][k.label] += b - billed(sum[k])
			all[k.file] += sum[k]
		}
		for file, s := range all {
			together[file] = append(together[file], s)
		}
	}
	for _, file := range sorted(minutes) {
		if len(jobs[file]) < 2 || v.h.Workflows[file] == nil {
			continue
		}
		f := Finding{ID: "tiny-jobs", Basis: Likely, File: file, Line: 1}
		var names []string
		for _, id := range sorted(jobs[file]) {
			names = append(names, path.Base(id))
		}
		f.Title = fmt.Sprintf("%d short jobs of %s are billed as full minutes", len(names), code(v.h.Workflows[file].Name))
		f.Why = []string{fmt.Sprintf("GitHub rounds each job up to a minute. %s take under 30 seconds each.", list(names, 4))}
		f.Fix = fmt.Sprintf("Put them in one job. One after another they would take about %s, less the preparation they no longer repeat.", Dur(stats.Median(together[file])))
		if v.cloud() {
			f.Fix += " Under `parallel` they still run side by side."
		}
		v.cost(&f, minutes[file])
		out = append(out, f)
	}
	return
}
