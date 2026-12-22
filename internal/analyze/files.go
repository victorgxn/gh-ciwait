package analyze

import (
	"cmp"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/victorgxn/gh-ciwait/internal/stats"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

// What pushes start though it has nothing to do with what they change.

const lookup = 15 // seconds of a job that finds out what changed, while the others wait for it

var (
	prose = regexp.MustCompile(`(?i)(?:^|/)(?:docs?|documentation)/|\.(?:md|markdown|rst|adoc|asciidoc)$|(?:^|/)(?:LICEN[CS]E|NOTICE|AUTHORS|CONTRIBUTORS|COPYING|CODEOWNERS)(?:\.\w+)?$|^\.github/(?:ISSUE_TEMPLATE|PULL_REQUEST_TEMPLATE|FUNDING\.yml)`)
	// Tests may read these, whatever they are written in.
	fixture = regexp.MustCompile(`(?i)(?:^|/)(?:__)?(?:tests?|specs?|fixtures?|testdata|snapshots?|e2e|examples?)(?:__)?/`)
	// These jobs try out the whole product, wherever they work.
	whole = regexp.MustCompile(`(?i)e2e|end.?to.?end|acceptance|smoke|playwright|cypress|selenium`)
	// Code in such folders is there for others to use.
	shared = regexp.MustCompile(`(?i)(?:^|/)(?:packages?|libs?|shared|common|core|pkg|internal|crates|modules|proto\w*|schemas?|types|contracts?|openapi)(?:/|$)`)

	// A step that says this looks at documentation.
	reads = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:docs?|documentation|markdown|mdx?|spell\w*|typos?|links?|readme|changelog)(?:[^a-z]|$)|prettier|doctest`)

	looksUp = regexp.MustCompile(`(?i)paths-filter|changed-files|(?:^|[^a-z])(?:changes|changed|affected|detect|filter)`)
)

func isProse(file string) bool { return prose.MatchString(file) && !fixture.MatchString(file) }

// tests reports whether a job is there to run tests, and none of its steps may have to do with documentation: a linter
// or a formatter often looks at that too.
func (g *group) tests() bool {
	if slices.ContainsFunc(g.def.Steps, func(s workflow.Step) bool {
		return s.Kind == workflow.Lint || reads.MatchString(s.Name) || reads.MatchString(s.Run) || reads.MatchString(s.Uses)
	}) {
		return false
	}
	test, rest := 0.0, 0.0
	for _, n := range g.nodes {
		for i := range n.Steps {
			switch s := &n.Steps[i]; s.Kind {
			case workflow.Setup, workflow.Post:
			case workflow.Test:
				test += s.Seconds
			default:
				rest += s.Seconds
			}
		}
	}
	return test > rest
}

// idle is what runs for pushes that it has nothing to do with.
type idle struct {
	jobs   []*group // the longest first
	pushes int
	failed int // jobs that failed there though it can't be for what was changed
}

// spare works out what the wait would be if each of these jobs were skipped for the pushes whose files it has nothing
// to do with. It leaves out jobs that no longer run for such pushes, and those that find something wrong with them. It
// returns nothing when there is nothing to gain.
func (v *view) spare(f *Finding, gs []*group, apart func([]string, *group) bool) *idle {
	type tally struct{ ran, failed int }
	out := &idle{}
	skip, hit, took := map[*Node]bool{}, map[*Push]bool{}, map[*group]float64{}
	for _, g := range gs {
		of := map[*Push][]*Node{}
		for i, n := range g.nodes {
			of[g.pushes[i]] = append(of[g.pushes[i]], n)
		}
		could, did, since := 0, 0, 0
		var with, without tally // something to do with the push
		var spared []*Node
		for _, p := range v.ps {
			files := v.h.Changes[p.SHA]
			if len(files) == 0 {
				continue
			}
			t := &with
			if apart(files, g) {
				t = &without
				if could, since = could+1, since+1; len(of[p]) > 0 {
					did, since = did+1, 0
				}
				spared = append(spared, of[p]...)
			}
			for _, n := range of[p] {
				t.ran++
				if c, failed := v.why[verdict{n.Run, n.Job.Name}]; failed && c == own {
					t.failed++
				}
			}
		}
		if did == 0 || stopped(did, could, since) || without.failed > 0 && 2*without.failed*with.ran >= with.failed*without.ran {
			continue
		}
		out.jobs = append(out.jobs, g)
		out.failed += without.failed
		for _, n := range spared {
			skip[n] = true
			took[g] = max(took[g], n.Seconds())
		}
		for p := range of {
			hit[p] = hit[p] || slices.ContainsFunc(of[p], func(n *Node) bool { return skip[n] })
		}
	}
	never := func(n *Node) float64 {
		if skip[n] {
			return math.Inf(1)
		}
		return 0
	}
	if len(out.jobs) == 0 || !v.saves(f, Change{Cut: never, Wait: never}) {
		return nil
	}
	for _, is := range hit {
		if is {
			out.pushes++
		}
	}
	slices.SortStableFunc(out.jobs, func(a, b *group) int { return cmp.Compare(took[b], took[a]) })
	f.at(out.jobs[0], 0)
	if f.key, f.groups, f.whom = f.ID, nil, true; len(out.jobs) > 1 {
		f.Job = ""
	}
	for _, g := range out.jobs {
		f.groups = append(f.groups, g.id)
	}
	return out
}

// alone reports whether these jobs are all that their workflows run, and no rule waits for a check. Then a filter on
// the whole workflow does it, and costs nothing.
func (v *view) alone(jobs []*group) bool {
	return len(v.h.Required) == 0 && !slices.ContainsFunc(v.groups, func(g *group) bool {
		return !slices.Contains(jobs, g) && slices.ContainsFunc(jobs, func(j *group) bool { return j.wf == g.wf })
	})
}

// asker returns a job of a workflow that finds out what changed, for others that wait for it.
func asker(w *workflow.Workflow) string {
	for i := range w.Jobs {
		j := &w.Jobs[i]
		sure := slices.ContainsFunc(j.Steps, func(s workflow.Step) bool { return looksUp.MatchString(s.Uses) })
		maybe := looksUp.MatchString(j.ID) || slices.ContainsFunc(j.Steps, func(s workflow.Step) bool { return looksUp.MatchString(s.Name) })
		if slices.ContainsFunc(w.Jobs, func(o workflow.Job) bool { return sure && slices.Contains(o.Needs, j.ID) || maybe && o.Reads[j.ID] }) {
			return j.ID
		}
	}
	return ""
}

// asks says how to skip the jobs. Finding out what changed takes a moment too, and every push waits for that: with it
// taken off, it reports whether there is something left to gain.
func (v *view) asks(f *Finding, jobs []*group, what string) bool {
	defer func() {
		if len(v.h.Required) > 0 && slices.ContainsFunc(jobs, func(g *group) bool { return g.required() && (g.def.Matrix || strings.Contains(g.def.ID, "/")) }) {
			f.Fix += " Not on a matrix, though, nor on a job that calls a workflow: skipped, those don't report the checks that the rule waits for by name. Put the `if` on the steps inside, or require one job that sums them up."
		}
	}()
	if name := asker(jobs[0].wf); name != "" && !slices.ContainsFunc(jobs, func(g *group) bool { return g.wf != jobs[0].wf }) {
		f.Fix = fmt.Sprintf("%s already finds out what changed: have it tell this too, and put an `if` on %s. GitHub counts a skipped job as passed.", code(name), what)
		return true
	}
	filter := "would skip its other jobs too"
	if len(v.h.Required) > 0 {
		filter = "would leave its required checks pending for ever"
	}
	f.Fix = fmt.Sprintf("Let a first job find out which files changed, and put an `if` on %s: GitHub counts a skipped job as passed. A `paths` filter on the whole workflow %s. Every push then waits about %ds for that first job, which the figures allow for.", what, filter, lookup)
	f.Saves, f.Weekly, f.order = f.Saves-lookup, f.Weekly-lookup*float64(len(v.green))*v.weekly, f.order-lookup*f.Basis.weight()
	return f.Saves > 0 && f.order >= v.least()*f.Basis.weight()
}

// docs finds tests that run for pull requests which only change documentation.
func (v *view) docs() []Finding {
	var gs []*group
	for _, g := range v.groups {
		if g.def != nil && g.tests() {
			gs = append(gs, g)
		}
	}
	f := Finding{ID: "docs-only", Basis: Likely}
	count := map[string]int{}
	is := v.spare(&f, gs, func(files []string, g *group) bool {
		at := g.def.Folder()
		return !slices.ContainsFunc(files, func(name string) bool { return !isProse(name) || at != "" && workflow.Within(name, at) })
	})
	if is == nil {
		return nil
	}
	globs := []string{"'**.md'", "'docs/**'"}
	for _, p := range v.ps {
		if files := v.h.Changes[p.SHA]; len(files) > 0 && !slices.ContainsFunc(files, func(name string) bool { return !isProse(name) }) {
			for _, name := range files {
				count[name]++
				if g := globOf(name); !slices.Contains(globs, g) {
					globs = append(globs, g)
				}
			}
		}
	}
	f.Title = "Pushes that only change documentation wait for the tests"
	f.Why = []string{fmt.Sprintf("The pull requests of %d of %s change nothing but files like %s. %s ran for them all the same.", is.pushes, plural(len(v.ps), "push", "pushes"), code(most(count)), list(names(is.jobs), 3))}
	if v.alone(is.jobs) {
		f.Fix = "Leave such files out of what starts the workflow. If a branch rule ever requires these checks, put an `if` on the jobs instead: a workflow that doesn't start leaves them pending for ever."
		f.Fix += " If a test reads some of them, list the others by folder."
		f.leaveOut(is.jobs[0].wf, globs)
	} else if !v.asks(&f, is.jobs, "the tests") {
		return nil
	}
	return []Finding{f}
}

var docFolder = regexp.MustCompile(`(?i)(?:^|/)(docs?|documentation)/`)

// globOf returns a filter for documentation like this file.
func globOf(name string) string {
	switch ext := path.Ext(name); {
	case strings.HasPrefix(name, "docs/"):
		return "'docs/**'"
	case slices.Contains([]string{".md", ".markdown", ".rst", ".adoc", ".asciidoc"}, ext):
		return "'**" + ext + "'"
	}
	if m := docFolder.FindStringSubmatch(name); m != nil {
		return "'**/" + m[1] + "/**'"
	}
	return "'" + strings.ReplaceAll(name, "'", "''") + "'"
}

// leaveOut writes the filter that keeps files like these from starting a workflow. GitHub takes no paths-ignore next to
// a paths filter for the same event, but that one can leave files out too.
func (f *Finding) leaveOut(w *workflow.Workflow, globs []string) {
	on := trigger(w)
	if !w.Paths[on] {
		f.Patch = "on:\n  " + on + ":\n    paths-ignore: [" + strings.Join(globs, ", ") + "]"
		return
	}
	var not []string
	for _, g := range globs {
		not = append(not, "'!"+strings.TrimPrefix(g, "'"))
	}
	f.Fix += fmt.Sprintf(" The workflow has a `paths` filter already: add %s at its end.", list(not, len(not)))
}

// trigger is the event by which a push to a pull request starts a workflow.
func trigger(w *workflow.Workflow) string {
	for _, e := range []string{"pull_request", "pull_request_target"} {
		if w.Events[e] {
			return e
		}
	}
	return "push"
}

func names(gs []*group) (out []string) {
	for _, g := range gs {
		out = append(out, g.name)
	}
	return
}

// strangers finds jobs that work in one folder and run for pull requests that only touch others.
func (v *view) strangers() []Finding {
	var gs []*group
	at := map[*group]string{}
	for _, g := range v.groups {
		if g.def == nil {
			continue
		}
		if dir := g.def.Folder(); dir != "" && !shared.MatchString(dir) {
			at[g] = dir
			if !whole.MatchString(g.id) && !whole.MatchString(dir) {
				gs = append(gs, g)
			}
		}
	}
	f := Finding{ID: "other-folder", Basis: Likely}
	seen := map[string]bool{} // the folders that those pull requests changed
	apart := func(files []string, g *group) bool {
		var in []string
		for _, name := range files {
			dir := ""
			for _, d := range at { // the innermost folder that a job works in
				if workflow.Within(name, d) && len(d) > len(dir) {
					dir = d
				}
			}
			switch {
			case workflow.Within(name, at[g]), dir == "" && !isProse(name), dir != "" && workflow.Within(at[g], dir):
				return false
			case dir != "":
				in = append(in, dir)
			}
		}
		for _, d := range in {
			seen[d] = true
		}
		return len(in) > 0
	}
	is := v.spare(&f, gs, apart)
	if is == nil {
		return nil
	}
	clear(seen)
	mine, per, one := map[string]bool{}, map[*workflow.Workflow]string{}, true
	for _, g := range is.jobs {
		mine[at[g]+"/"] = true
		one = one && (per[g.wf] == "" || per[g.wf] == at[g])
		per[g.wf] = at[g]
		for _, p := range v.ps {
			if files := v.h.Changes[p.SHA]; len(files) > 0 {
				apart(files, g)
			}
		}
	}
	var theirs, globs []string
	for _, d := range sorted(seen) {
		theirs, globs = append(theirs, d+"/"), append(globs, "'"+strings.ReplaceAll(d, "'", "''")+"/**'")
	}
	what := "this one"
	if g := is.jobs[0]; len(is.jobs) == 1 {
		f.Title = fmt.Sprintf("%s runs for pushes that change nothing in %s", code(g.name), code(at[g]+"/"))
		f.Why = []string{fmt.Sprintf("All it builds and checks is there, and the pull requests of %s only change %s.", plural(is.pushes, "push", "pushes"), list(theirs, 3))}
	} else {
		what = "each of these"
		f.Title = fmt.Sprintf("%d jobs run for pushes that change nothing in their folders", len(is.jobs))
		f.Why = []string{fmt.Sprintf("%s only build and check %s. The pull requests of %s change nothing there.", list(names(is.jobs), 3), list(sorted(mine), 3), plural(is.pushes, "push", "pushes"))}
	}
	if is.failed == 0 {
		f.Why = append(f.Why, "In those pushes nothing failed there that a change could explain.")
	} else {
		f.Why = append(f.Why, fmt.Sprintf("They still failed %s there, far less often than for a change of their own.", plural(is.failed, "time", "times")))
	}
	switch {
	case !one || !v.alone(is.jobs):
		if !v.asks(&f, is.jobs, what) {
			return nil
		}
	case len(per) == 1:
		f.Fix = "Leave the other folders out of what starts the workflow. If a branch rule ever requires these checks, put an `if` on the jobs instead: a workflow that doesn't start leaves them pending for ever."
		f.leaveOut(is.jobs[0].wf, append(globs, "'**.md'"))
	default:
		f.Fix = "Leave the folders of the others out of what starts each workflow, with `paths-ignore`. If a branch rule ever requires these checks, put an `if` on the jobs instead: a workflow that doesn't start leaves them pending for ever."
	}
	f.Fix += " First make sure that nothing there uses files of the others, such as a shared schema."
	return []Finding{f}
}

// updates finds pushes that only bring the default branch into a pull request, and have it wait again.
func (v *view) updates() []Finding {
	n, since, took := 0, 0, []float64{}
	f := Finding{ID: "only-main", Basis: UpTo}
	main := code(v.h.DefaultBranch)
	for _, p := range v.ps {
		if since++; !v.h.Updates[p.SHA] {
			continue
		}
		since = 0
		if n++; (p.State == Green || p.State == Red) && p.Wait > 0 {
			took = append(took, p.Wait)
			f.Examples = append(f.Examples, v.example(p.Runs[0]))
		}
	}
	if len(took) < 3 || 20*n < len(v.ps) || stopped(n, len(v.ps), since) {
		return nil
	}
	f.Examples = f.Examples[max(0, len(f.Examples)-3):]
	f.Title = fmt.Sprintf("%s of pushes only bring %s into their pull request", Percent(float64(n)/float64(len(v.ps))), main)
	f.Why = []string{fmt.Sprintf("%d of %s merge it and change nothing else. Each starts the checks again, and the pull request waits about %s more.", n, plural(len(v.ps), "push", "pushes"), Dur(stats.Median(took)))}
	const seldom = "Bring it in only to resolve a conflict or to get something you need, and see whether a bot or a script does it for everyone."
	queue := "A merge queue does it once, right before the merge, while nobody waits. " + whoQueues
	switch strict := v.h.Strict; {
	case v.queues():
		f.Fix = "The merge queue tests every pull request with the latest " + main + " anyway. " + seldom
	case strict == nil:
		f.Fix = seldom + " If a branch rule asks for it (“Require branches to be up to date before merging”): " + strings.ToLower(queue[:1]) + queue[1:]
	case *strict:
		f.Why = append(f.Why, "The branch rules ask for it: “Require branches to be up to date before merging”.")
		f.Fix = queue + " Without one, you can drop the rule and run the checks on " + main + " after every merge instead."
	default:
		f.Why = append(f.Why, "The branch rules don't ask for it.")
		f.Fix = seldom
	}
	f.Saves, f.Touches, f.Weekly = stats.Median(took), float64(len(took))/float64(len(v.ps)), stats.Sum(took)*v.weekly
	f.order = stats.Sum(took) / float64(len(v.ps)) * f.Basis.weight()
	return []Finding{f}
}
