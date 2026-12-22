package workflow

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// rawStep has the keys of a step that matter here, including the ones that run steps at the same time, which
// actionlint doesn't know.
type rawStep struct {
	ID, Name, Uses, Run string
	Dir                 string `yaml:"working-directory"`
	With                map[string]string
	Background          any
	Wait, Cancel        any // an id or a list of them
	Parallel            []yaml.Node
}

// readSteps returns the steps of every job, by the job's id in lower case. A `parallel` group comes after its steps, as
// in the jobs API, and waits for them.
func readSteps(src []byte) map[string][]Step {
	type defaults struct {
		Run struct {
			Dir string `yaml:"working-directory"`
		}
	}
	var f struct {
		Defaults defaults
		Jobs     map[string]struct {
			Defaults defaults
			Steps    []yaml.Node
		}
	}
	_ = yaml.Unmarshal(src, &f) // what doesn't fit is left out, and the rest still read
	lines := strings.Split(string(src), "\n")
	out := map[string][]Step{}
	for id, j := range f.Jobs {
		out[strings.ToLower(id)] = listSteps(j.Steps, lines, false, cmp.Or(j.Defaults.Run.Dir, f.Defaults.Run.Dir))
	}
	return out
}

func listSteps(nodes []yaml.Node, lines []string, beside bool, dir string) (out []Step) {
	for i, n := range nodes {
		var r rawStep
		_ = n.Decode(&r)
		end := len(lines) // the next step, or the end of the file, which Source cuts short
		if i+1 < len(nodes) {
			end = nodes[i+1].Line - 1
		}
		var group []string
		if len(r.Parallel) > 0 {
			for _, c := range listSteps(r.Parallel, lines[:max(0, min(end, len(lines)))], true, dir) {
				if c.ID == "" {
					c.ID = fmt.Sprintf("line %d", c.Line)
				}
				out, group = append(out, c), append(group, c.ID)
			}
		}
		s := Step{ID: r.ID, For: group, Name: r.Name, Uses: r.Uses, Run: r.Run, With: map[string]string{}, Line: n.Line, Background: beside || r.Background != nil && r.Background != false,
			Idle: r.Run == "" && r.Uses == "", Stops: r.Cancel != nil, Source: source(lines, n.Line, end)}
		s.Kind, s.Makes = classify(r.Name, r.Uses, r.Run)
		if r.Run != "" {
			s.Folder = folder(cmp.Or(r.Dir, dir), r.Run)
		} else {
			s.Folder = folder(cmp.Or(r.With["working-directory"], r.With["workdir"], r.With["context"], r.With["directory"]), "")
		}
		for _, v := range []any{r.Wait, r.Cancel} {
			switch v := v.(type) {
			case string:
				s.For = append(s.For, v)
			case []any:
				for _, id := range v {
					s.For = append(s.For, fmt.Sprint(id))
				}
			}
		}
		for k, v := range r.With {
			s.With[strings.ToLower(k)] = v
		}
		shown := s.Name
		switch {
		case shown != "":
		case s.Uses != "":
			shown = "Run " + s.Uses
		case s.Run != "":
			first, _, _ := strings.Cut(strings.TrimSpace(s.Run), "\n")
			shown = "Run " + strings.TrimSpace(first)
		case len(r.Parallel) > 0:
			shown = Group
		}
		s.shown, _ = template(shown, "")
		out = append(out, s)
	}
	return
}

var (
	cd      = regexp.MustCompile(`(?m)(?:^|&&|;|\()\s*(?:cd|pushd)\b`)
	enters  = regexp.MustCompile(`^(?:\s*(?:#.*|set -\S+(?: \w+)?)?\n)*\s*cd ["']?([\w./@-]+)["']?\s*(?:&&|;|\n)`)
	pointed = regexp.MustCompile(`^\s*(?:\w+=\S+ )*(?:npm|pnpm|yarn|bun|make|go|uv|poetry|cargo|composer|bundle|dotnet)\b.*?\s(?:-C|--cwd|--prefix|--directory|--dir)[= ]["']?([\w./@-]+)`)
)

// folder returns where in the repository a step's commands work, given the folder they start in. It is empty for the
// top, for more than one place, and when only a run could tell.
func folder(dir, run string) string {
	switch moves := len(cd.FindAllString(run, -1)); {
	case moves > 1:
		return ""
	case moves == 1:
		m := enters.FindStringSubmatch(run)
		if m == nil {
			return ""
		}
		dir = path.Join(dir, m[1])
	default:
		to := ""
		for i, l := range strings.Split(joined.ReplaceAllString(strings.TrimSpace(run), "\n"), "\n") {
			m := pointed.FindStringSubmatch(l)
			if m == nil || i > 0 && m[1] != to {
				to = ""
				break
			}
			to = m[1]
		}
		dir = path.Join(dir, to)
	}
	if dir = path.Clean(dir); dir == "." || strings.HasPrefix(dir, "..") || strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "${}") {
		return ""
	}
	return dir
}

// Folder returns where the job does all its building and checking, or "" when that is the whole repository or the file
// doesn't tell.
func (j *Job) Folder() (dir string) {
	for i := range j.Steps {
		s := &j.Steps[i]
		if s.Idle || s.Kind == Setup || s.Kind == Post || s.Uses != "" && s.Kind == Work && (!strings.HasPrefix(s.Uses, "./") || tellAction.MatchString(s.Uses)) || s.Uses == "" && s.Kind == Work && !works(s.Run) {
			continue
		}
		switch {
		case s.Folder == "":
			return ""
		case dir == "":
			dir = s.Folder
		default:
			for dir != "." && !Within(s.Folder, dir) {
				dir = path.Dir(dir)
			}
			if dir == "." {
				return ""
			}
		}
	}
	return dir
}

// works reports whether a script does more than print, set things and move files.
func works(run string) bool {
	for _, l := range strings.Split(run, "\n") {
		for _, part := range joined.Split(l, -1) {
			if part = strings.TrimSpace(part); part != "" && !idleLine.MatchString(part) {
				return true
			}
		}
	}
	return false
}

// Within reports whether a path is a folder or something in it.
func Within(p, folder string) bool { return p == folder || strings.HasPrefix(p, folder+"/") }

// Group is what GitHub calls a `parallel` group without a name. It lists the group as one more step.
const Group = "Parallel group"

// source returns the lines of the list item that starts at a line, up to end or to the first line that isn't part of it.
func source(lines []string, from, end int) string {
	if from < 1 || from > len(lines) {
		return ""
	}
	first := lines[from-1]
	depth := len(first) - len(strings.TrimLeft(first, " "))
	if !strings.HasPrefix(first[depth:], "- ") {
		return "" // an alias, or a list on one line
	}
	var out []string
	for i, l := range lines[from-1 : max(from, min(end, len(lines)))] {
		l = strings.TrimRight(l, " \r")
		if in := len(l) - len(strings.TrimLeft(l, " ")); i > 0 && l != "" && in <= depth {
			break
		}
		out = append(out, l[min(len(l), depth):])
	}
	for len(out) > 1 { // what follows a blank line or a comment is about the next step
		if last := strings.TrimSpace(out[len(out)-1]); last != "" && !strings.HasPrefix(last, "#") {
			break
		}
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}
