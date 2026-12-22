// Package workflow reads GitHub Actions workflow files: which jobs a push starts, what each waits for, and what its
// steps do. The runs API gives times but none of this.
package workflow

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/rhysd/actionlint"
)

// Step is one step as the file defines it.
type Step struct {
	Name, Uses, Run string
	Line            int
	Kind            Kind
	Makes           bool // it is a check, and also builds something
	With            map[string]string
	Background      bool // the steps after it don't wait for it to end
	Idle            bool // only waits for others or stops them: `wait`, `wait-all`, `cancel`, or the frame of a `parallel` group
	Stops           bool // it is a `cancel`
	ID              string
	For             []string // the ids an idle step waits for or stops; empty for every step in the background
	Folder          string   // where in the repository it works; empty for the top, for several places or when the file doesn't tell
	Source          string   // its lines in the file, without their indentation; empty when they aren't its own
	shown           *regexp.Regexp
}

// Job is one job as the file defines it. A job that calls a reusable workflow is replaced by that workflow's jobs.
type Job struct {
	File string
	ID   string // "caller/callee" for a reusable workflow's jobs
	Line int

	Needs     []string        // ids of the jobs it waits for
	NeedsFile string          // where that list is; a job of a called workflow may have its caller's
	NeedsLine int             // 0 without one
	Reads     map[string]bool // the needed jobs whose outputs or result it uses
	Steps     []Step

	Limited    bool    // has a timeout
	Limit      float64 // in minutes; 0 when the file doesn't say, as with an expression
	RunsOn     string
	Matrix     bool
	Sharded    bool   // the matrix splits one test suite, rather than running it on several systems
	MatrixFile string // where the matrix is; a job of a called workflow may have its caller's
	MatrixLine int    // 0 without one
	Gated      bool   // waits for an environment or its own concurrency group, not only for a machine
	Writes     bool   // its token may change the repository, its packages or its deployments
	Unread     bool   // calls a workflow that couldn't be read
	Artifacts  struct{ Up, Down bool }

	shown   *regexp.Regexp
	literal int    // letters of its name that are always the same
	lines   string // its part of the file, when it has no such letters
}

// Workflow is one file.
type Workflow struct {
	Path, Name string
	Jobs       []Job // the most specific names first

	Events           map[string]bool // events a push to a pull request sends: pull_request, pull_request_target
	Push             func(branch string) bool
	PushLine         int
	Paths            map[string]bool // the events that only count for certain files
	Scheduled        bool
	Concurrency      bool
	CancelInProgress bool
}

var shardWord = regexp.MustCompile(`(?i)shard|--splits?\b|--only-group\b|partition|chunk|ci_node_index|matrix\.(?:index|group|part|slice|container|n)\b|parallel_test`)

var expression = regexp.MustCompile(`\$\{\{.*?\}\}`)

// template turns a name that may hold ${{ }} into a pattern for the names GitHub shows, and counts its fixed letters.
func template(name, after string) (*regexp.Regexp, int) {
	parts, fixed := expression.Split(strings.TrimSpace(name), -1), 0
	for i, p := range parts {
		for _, r := range p {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				fixed++
			}
		}
		parts[i] = regexp.QuoteMeta(p)
	}
	re, err := regexp.Compile(`^` + strings.Join(parts, `.*`) + after + `$`)
	if err != nil {
		return regexp.MustCompile(`^$`), 0
	}
	return re, fixed
}

// Dynamic is the event that starts the workflows GitHub runs by itself.
const Dynamic = "dynamic"

// Scanner returns the workflow behind CodeQL's default setup, or nil when path isn't it. It runs on every pull request,
// and no file says so.
func Scanner(path, name string) *Workflow {
	if !strings.HasPrefix(path, "dynamic/github-code-scanning/") && !strings.HasPrefix(path, "dynamic/github-code-quality/") {
		return nil
	}
	return &Workflow{Path: path, Name: name, Events: map[string]bool{Dynamic: true}, Push: never, CancelInProgress: true}
}

func never(string) bool { return false }

// Parse reads one workflow file. read returns another workflow file by the reference `uses:` gives it.
func Parse(file string, src []byte, read func(uses string) ([]byte, bool)) (out *Workflow, err error) {
	defer func() {
		if r := recover(); r != nil { // the YAML parser gives up like this on some files that GitHub wouldn't run either
			out, err = nil, fmt.Errorf("%s: %v", file, r)
		}
	}()
	w, errs := actionlint.Parse(src)
	if w == nil || len(w.Jobs) == 0 {
		if len(errs) > 0 {
			return nil, fmt.Errorf("%s: %s", file, errs[0].Message)
		}
		return nil, fmt.Errorf("%s has no jobs", file)
	}
	out = &Workflow{Path: file, Name: text(w.Name), Events: map[string]bool{}, Push: never}
	if out.Name == "" {
		out.Name = file
	}
	for _, e := range w.On {
		if _, ok := e.(*actionlint.ScheduledEvent); ok {
			out.Scheduled = true
		}
		h, ok := e.(*actionlint.WebhookEvent)
		if !ok || h.Hook == nil {
			continue
		}
		if h.Paths != nil {
			if out.Paths == nil {
				out.Paths = map[string]bool{}
			}
			out.Paths[h.Hook.Value] = true
		}
		switch name := h.Hook.Value; name {
		case "pull_request", "pull_request_target":
			// Without `types`, GitHub's default list includes synchronize: every push to the pull request.
			if len(h.Types) == 0 || slices.ContainsFunc(h.Types, func(t *actionlint.String) bool { return t.Value == "synchronize" }) {
				out.Events[name] = true
			}
		case "merge_group":
			out.Events[name] = true
		case "push":
			out.Push, out.PushLine = pushFilter(h), h.Pos.Line
			out.Events[name] = true
		}
	}
	if c := w.Concurrency; c != nil {
		out.Concurrency = true
		out.CancelInProgress = c.CancelInProgress != nil && (c.CancelInProgress.Value || c.CancelInProgress.Expression != nil)
	}
	out.Jobs = expand(file, src, w, read, nil)
	slices.SortStableFunc(out.Jobs, func(a, b Job) int { return cmp.Or(-cmp.Compare(a.literal, b.literal), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

// Job returns the definition of the job GitHub shows under name, or nil.
func (w *Workflow) Job(name string) *Job {
	for i := range w.Jobs {
		if w.Jobs[i].shown.MatchString(name) {
			return &w.Jobs[i]
		}
	}
	return nil
}

// Older reports whether a job ran under this name before the file gave it a matrix: GitHub puts the values in the name.
func (j *Job) Older(name string) bool {
	m := j.shown.FindStringSubmatch(name)
	return len(m) > 1 && slices.Contains(m[1:], "")
}

// CodeQL is the check that GitHub adds once every CodeQL job has sent its results. No job has that name.
const CodeQL = "CodeQL"

// Holds reports whether the workflow reports a check. sure is false when the file can't tell: the whole name of a job
// comes from a matrix that is made while the workflow runs.
func (w *Workflow) Holds(check string) (holds, sure bool) {
	if strings.HasPrefix(w.Path, "dynamic/github-code-scanning/") && (check == CodeQL || strings.HasPrefix(check, "Analyze (")) {
		return true, true
	}
	for i := range w.Jobs {
		j := &w.Jobs[i]
		if check == CodeQL && slices.ContainsFunc(j.Steps, func(s Step) bool { return strings.HasPrefix(s.Uses, "github/codeql-action/analyze@") }) {
			return true, true
		}
		if !j.shown.MatchString(check) {
			continue
		}
		if holds = true; j.literal > 0 || j.lists(check) {
			return true, true
		}
	}
	return holds, false
}

// lists reports whether the values that make up a job's name are in the file.
func (j *Job) lists(name string) bool {
	parts, err := regexp.Compile(strings.ReplaceAll(j.shown.String(), `.*`, `(.*)`))
	if err != nil {
		return false
	}
	values := parts.FindStringSubmatch(name)
	return len(values) > 1 && !slices.ContainsFunc(values[1:], func(v string) bool { return !strings.Contains(j.lines, v) })
}

func text(s *actionlint.String) string {
	if s == nil {
		return ""
	}
	return s.Value
}

// expand lists a file's jobs, with the jobs of every workflow it calls in place of the call. calls holds the ones
// that led here, so workflows that call each other in a circle end.
func expand(file string, src []byte, w *actionlint.Workflow, read func(string) ([]byte, bool), calls []string) []Job {
	lines := strings.Split(string(src), "\n")
	var at []int
	for _, j := range w.Jobs {
		at = append(at, j.Pos.Line)
	}
	slices.Sort(at)
	body := func(line int) string { // the job's own lines, up to the next job
		end := len(lines)
		if i, _ := slices.BinarySearch(at, line+1); i < len(at) {
			end = min(end, at[i]-1) // YAML also ends a line at a lone carriage return
		}
		return strings.Join(lines[min(line-1, end):end], "\n")
	}

	steps := readSteps(src)
	called := map[string][]Job{} // caller id -> the jobs of the workflow it calls
	var out []Job
	for id, j := range w.Jobs {
		name := text(j.Name)
		if name == "" {
			name = text(j.ID)
		}
		b := body(j.Pos.Line)
		base := Job{File: file, ID: id, Line: j.Pos.Line, NeedsFile: file, Reads: map[string]bool{}}
		after := ""
		if j.Strategy != nil && j.Strategy.Matrix != nil {
			base.Matrix, base.Sharded, base.MatrixFile, base.MatrixLine = true, shardWord.MatchString(b), file, j.Strategy.Matrix.Pos.Line
			if !expression.MatchString(name) {
				after = `( \(.*)?` // caught, for Older to see
			}
		}
		some, all := reads(b)
		for _, n := range j.Needs {
			need := strings.ToLower(n.Value)
			base.Needs = append(base.Needs, need)
			if base.NeedsLine == 0 && n.Pos != nil {
				base.NeedsLine = n.Pos.Line
			}
			if all || some[need] {
				base.Reads[need] = true
			}
		}
		if base.Limited = j.TimeoutMinutes != nil; base.Limited {
			base.Limit = j.TimeoutMinutes.Value
		}
		base.Gated = j.Environment != nil || j.Concurrency != nil
		base.Writes = writes(j.Permissions)
		if j.RunsOn != nil {
			base.RunsOn = text(j.RunsOn.LabelsExpr)
			for _, l := range j.RunsOn.Labels {
				base.RunsOn = strings.TrimPrefix(base.RunsOn+", "+l.Value, ", ")
			}
		}

		if j.WorkflowCall != nil {
			uses := text(j.WorkflowCall.Uses)
			if len(calls) < 9 && read != nil && !slices.Contains(calls, uses) {
				if inner, ok := read(uses); ok {
					if iw, _ := actionlint.Parse(inner); iw != nil && len(iw.Jobs) > 0 {
						f := strings.TrimPrefix(path.Clean(strings.Split(uses, "@")[0]), "./")
						for _, c := range expand(f, inner, iw, read, append(slices.Clone(calls), uses)) {
							inherit := len(c.Needs) == 0
							for i := range c.Needs {
								c.Needs[i] = id + "/" + c.Needs[i]
							}
							reads := map[string]bool{}
							for r := range c.Reads {
								reads[id+"/"+r] = true
							}
							if c.Reads = reads; inherit {
								c.Needs, c.NeedsFile, c.NeedsLine = slices.Clone(base.Needs), base.NeedsFile, base.NeedsLine
								// The inputs a caller passes may come from the jobs it needs.
								for r := range base.Reads {
									c.Reads[r] = true
								}
							}
							c.ID, c.Gated, c.Writes = id+"/"+c.ID, c.Gated || base.Gated, c.Writes || base.Writes
							if base.Matrix && !c.Sharded && (base.Sharded || !c.Matrix) { // every value runs the whole workflow
								c.Matrix, c.Sharded, c.MatrixFile, c.MatrixLine = true, base.Sharded, base.MatrixFile, base.MatrixLine
							}
							re, n := template(name, after)
							tail := strings.TrimPrefix(c.shown.String(), "^")
							c.shown = regexp.MustCompile(strings.TrimSuffix(re.String(), "$") + ` / ` + tail)
							if c.literal += n; c.literal == 0 {
								c.lines += "\n" + b
							}
							called[id] = append(called[id], c)
						}
					}
				}
			}
			if len(called[id]) == 0 {
				base.Unread = true
				base.shown, base.literal = template(name, after+`(?: / .*)?`)
				out = append(out, base)
			}
			continue
		}

		if base.shown, base.literal = template(name, after); base.literal == 0 {
			base.lines = b
		}
		for _, st := range steps[id] {
			base.Artifacts.Up = base.Artifacts.Up || strings.Contains(st.Uses, "upload-artifact")
			base.Artifacts.Down = base.Artifacts.Down || strings.Contains(st.Uses, "download-artifact")
			base.Steps = append(base.Steps, st)
		}
		out = append(out, base)
	}
	for i := range out {
		out[i].Needs = resolve(out[i].Needs, called)
	}
	for id := range called {
		for _, c := range called[id] {
			c.Needs = resolve(c.Needs, called)
			out = append(out, c)
		}
	}
	return out
}

var (
	needed  = regexp.MustCompile(`(?i)\bneeds\b\s*(?:\.\s*([\w-]+)|\[\s*['"]([\w-]+)['"]\s*\]|(:)|)`)
	comment = regexp.MustCompile(`(?m)(?:^|\s)#.*$`)
)

// reads finds the jobs whose outputs or result some lines use, in any of the ways to write it. all is for the ways that
// name none, such as toJSON(needs) or needs.*.result.
func reads(lines string) (some map[string]bool, all bool) {
	some = map[string]bool{}
	for _, m := range needed.FindAllStringSubmatch(comment.ReplaceAllString(lines, ""), -1) {
		switch name := cmp.Or(m[1], m[2]); {
		case name != "":
			some[strings.ToLower(name)] = true
		case m[3] == "": // not the key that lists them
			all = true
		}
	}
	return
}

// writes reports whether a job asks for a token that can change what others see.
func writes(p *actionlint.Permissions) bool {
	if p == nil {
		return false
	}
	if p.All != nil && p.All.Value == "write-all" {
		return true
	}
	for _, scope := range []string{"contents", "packages", "deployments", "pages"} {
		if s := p.Scopes[scope]; s != nil && s.Value != nil && s.Value.Value == "write" {
			return true
		}
	}
	return false
}

// resolve replaces a needed job that calls a workflow with that workflow's jobs.
func resolve(needs []string, called map[string][]Job) []string {
	var out []string
	for _, n := range needs {
		if c := called[n]; len(c) > 0 {
			for _, j := range c {
				out = append(out, j.ID)
			}
			continue
		}
		out = append(out, n)
	}
	return out
}

var pinned = regexp.MustCompile(`^((?:Post )?(?:Run )(?:\./|[\w.-]+/)[\w./-]+)@\S+$`)

// StepKey is a step's shown name without the version of its action, so an upgrade doesn't make it a new step.
func StepKey(shown string) string { return pinned.ReplaceAllString(shown, "$1") }

// Step returns the definition of the step GitHub shows under name, or nil, and what the step is for.
func (j *Job) Step(name string) (*Step, Kind) {
	if j == nil {
		return nil, KindOf(name)
	}
	key := StepKey(name)
	for i := range j.Steps {
		if s := &j.Steps[i]; s.shown.MatchString(name) || StepKey("Run "+s.Uses) == key && s.Name == "" && s.Uses != "" {
			return s, s.Kind
		}
	}
	if rest, ok := strings.CutPrefix(name, "Post "); ok {
		if s, _ := j.Step(rest); s != nil {
			return s, Post
		}
	}
	return nil, KindOf(name)
}

// pushFilter returns whether a push to a branch starts the workflow.
func pushFilter(h *actionlint.WebhookEvent) func(string) bool {
	list := func(f *actionlint.WebhookEventFilter) (out []string) {
		if f != nil {
			for _, v := range f.Values {
				out = append(out, v.Value)
			}
		}
		return
	}
	only, not := list(h.Branches), list(h.BranchesIgnore)
	tagsOnly := len(only) == 0 && len(not) == 0 && (h.Tags != nil || h.TagsIgnore != nil)
	return func(branch string) bool {
		switch {
		case tagsOnly:
			return false
		case len(not) > 0:
			return !lastMatch(not, branch)
		case len(only) > 0:
			return lastMatch(only, branch)
		}
		return true
	}
}

// lastMatch applies GitHub's filter rule: patterns are read in order, and one that starts with ! takes a match back.
func lastMatch(patterns []string, branch string) (in bool) {
	for _, p := range patterns {
		q, negated := strings.CutPrefix(p, "!")
		if re := glob(q); re != nil && re.MatchString(branch) {
			in = !negated
		}
	}
	return
}

// glob compiles GitHub's filter pattern: * stops at a slash, ** doesn't, ? and + repeat the character before them.
func glob(p string) *regexp.Regexp {
	s := regexp.QuoteMeta(p)
	s = strings.NewReplacer(`\*\*`, `.*`, `\*`, `[^/]*`, `\?`, `?`, `\+`, `+`, `\[`, `[`, `\]`, `]`, `\-`, `-`).Replace(s)
	re, err := regexp.Compile(`^(?:` + s + `)$`)
	if err != nil {
		return nil
	}
	return re
}
