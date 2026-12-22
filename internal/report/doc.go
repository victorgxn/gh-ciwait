// Package report writes what the analysis found, for a terminal, as Markdown, or as JSON.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Style says how to write a report.
type Style struct {
	Markdown bool
	Color    bool
	Width    int // of the terminal; 0 for 80
	Top      int // most findings shown in full; 0 for 3
}

// doc collects a report's parts, so that a terminal and Markdown show the same ones.
type doc struct {
	Style
	free bool // nobody pays for the machines
	b    strings.Builder
}

// Clean removes what a name could use to rewrite the terminal or to hide text from people and not from an agent: control
// characters, marks that change the writing direction, and the rest of what Unicode has no picture for. Names come from
// workflow files, and a pull request from anywhere can change those.
func Clean(s string) string {
	const joiner, picture = 0x200d, 0xfe0f // hold emoji together, and give them their colours
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == 0x2028 || r == 0x2029:
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r) && r != joiner, r == utf8.RuneError:
			return -1
		case unicode.Is(unicode.Variation_Selector, r) && r != picture: // a string of these can spell anything
			return -1
		}
		return r
	}, s)
}

// cleanLines is Clean for text that keeps its line breaks and tabs.
func cleanLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		kept := strings.Split(strings.TrimSuffix(l, "\r"), "\t")
		for j := range kept {
			kept[j] = Clean(kept[j])
		}
		lines[i] = strings.Join(kept, "\t")
	}
	return strings.Join(lines, "\n")
}

var span = regexp.MustCompile("`[^`]*`")

const (
	bold   = "\x1b[1m"
	dim    = "\x1b[2m"
	green  = "\x1b[32m"
	yellow = "\x1b[33m"
	cyan   = "\x1b[36m"
	reset  = "\x1b[0m"
)

func (d *doc) paint(code, s string) string {
	if !d.Color || s == "" {
		return s
	}
	return code + s + reset
}

// inline shows `code` in colour where there is colour.
func (d *doc) inline(s string) string {
	if d.Markdown || !d.Color {
		return s
	}
	return span.ReplaceAllStringFunc(s, func(m string) string { return cyan + m[1:len(m)-1] + reset })
}

func (d *doc) width() int {
	if d.Width <= 0 {
		return 80
	}
	return max(50, min(d.Width, 100))
}

// wrap breaks text into lines, without splitting `code` or a link.
func wrap(s string, width int) []string {
	var words []string
	open := false
	for _, w := range strings.Fields(s) {
		if open {
			words[len(words)-1] += " " + w
		} else {
			words = append(words, w)
		}
		if strings.Count(w, "`")%2 == 1 {
			open = !open
		}
	}
	var out []string
	line, long := "", 0
	for _, w := range words {
		n := utf8.RuneCountInString(w)
		if long > 0 && long+1+n > width {
			out, line, long = append(out, line), "", 0
		}
		if long > 0 {
			line, long = line+" ", long+1
		}
		line, long = line+w, long+n
	}
	if line != "" {
		out = append(out, line)
	}
	return out
}

func (d *doc) line(s string) { d.b.WriteString(s + "\n") }

func (d *doc) gap() {
	if s := d.b.String(); s != "" && !strings.HasSuffix(s, "\n\n") {
		d.line("")
	}
}

func (d *doc) title(s string) {
	if d.Markdown {
		d.line("## " + s)
		return
	}
	d.line(d.paint(bold, s))
}

func (d *doc) head(s string) {
	d.gap()
	if d.Markdown {
		d.line("### " + s)
		d.line("")
		return
	}
	d.line(d.paint(bold, s))
}

// para writes a paragraph, indented in a terminal.
func (d *doc) para(s string, indent int) {
	if d.Markdown {
		d.gap()
		d.line(s)
		return
	}
	pad := strings.Repeat(" ", indent)
	for _, l := range wrap(s, d.width()-indent) {
		d.line(pad + d.inline(l))
	}
}

func (d *doc) bullets(items []string) {
	for _, s := range items {
		if d.Markdown {
			d.line("- " + s)
			continue
		}
		for i, l := range wrap(s, d.width()-4) {
			mark := "  "
			if i == 0 {
				mark = "- "
			}
			d.line("  " + mark + d.inline(l))
		}
	}
}

type row struct {
	name  string // may hold `code`
	cells []string
	share float64 // draws a bar when above zero
}

// table lines its rows up. In Markdown the first row of head names the columns.
func (d *doc) table(head []string, rows []row) {
	if len(rows) == 0 {
		return
	}
	if d.Markdown {
		d.gap()
		d.line("| " + strings.Join(head, " | ") + " |")
		d.line("|" + strings.Repeat(" --- |", len(head)))
		for _, r := range rows {
			l := "|"
			for _, c := range append([]string{r.name}, r.cells...) {
				l += " " + strings.ReplaceAll(c, "|", `\|`) + " |" // GitHub ends a cell there even inside code
			}
			d.line(l)
		}
		return
	}
	cols := make([]int, len(head))
	for _, r := range rows {
		cols[0] = max(cols[0], utf8.RuneCountInString(shown(r.name, d.Color)))
		for i, c := range r.cells {
			cols[i+1] = max(cols[i+1], utf8.RuneCountInString(shown(c, d.Color)))
		}
	}
	cols[0] = min(cols[0], d.width()-30)
	for _, r := range rows {
		name := shorten(r.name, cols[0], d.Color)
		l := "  " + d.inline(name) + strings.Repeat(" ", max(0, cols[0]-utf8.RuneCountInString(shown(name, d.Color))))
		for i, c := range r.cells {
			l += "  " + strings.Repeat(" ", max(0, cols[i+1]-utf8.RuneCountInString(shown(c, d.Color)))) + d.inline(c)
		}
		if r.share > 0 {
			l += "  " + d.paint(green, strings.Repeat("█", max(1, int(r.share*30+.5))))
		}
		d.line(strings.TrimRight(l, " "))
	}
}

// shown is the text without the marks that colour replaces.
func shown(s string, color bool) string {
	if color {
		return strings.ReplaceAll(s, "`", "")
	}
	return s
}

func shorten(s string, most int, color bool) string {
	if utf8.RuneCountInString(shown(s, color)) <= most {
		return s
	}
	code := strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`")
	r := []rune(strings.Trim(s, "`"))
	keep := most - 1
	if code && !color {
		keep -= 2
	}
	s = string(r[:max(1, min(len(r), keep))]) + "…"
	if code {
		s = "`" + s + "`"
	}
	return s
}

// patch shows lines to add to a file.
func (d *doc) patch(s string, indent int) {
	lines := strings.Split(cleanLines(s), "\n") // a script may need its tabs
	if !d.Markdown {
		for _, l := range lines {
			d.line(strings.Repeat(" ", indent+2) + d.paint(green, l))
		}
		return
	}
	fence := "```"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	d.line("")
	d.line("   " + fence + "yaml")
	for _, l := range lines {
		d.line("   " + l)
	}
	d.line("   " + fence)
}

func (d *doc) flush(w io.Writer) error {
	_, err := io.WriteString(w, strings.TrimRight(d.b.String(), "\n")+"\n")
	return err
}

// Schema is the version of the JSON. It goes up when a field changes meaning or goes away; new fields don't count.
const Schema = 1

// tidy copies a result with its text cleaned and with empty lists in place of missing ones, so that whoever reads it
// finds a list where there should be one.
func tidy(v reflect.Value) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	switch v.Kind() {
	case reflect.String:
		out.SetString(cleanLines(v.String()))
	case reflect.Pointer:
		if !v.IsNil() {
			out.Set(reflect.New(v.Type().Elem()))
			out.Elem().Set(tidy(v.Elem()))
		}
	case reflect.Slice:
		out.Set(reflect.MakeSlice(v.Type(), v.Len(), v.Len()))
		for i := range v.Len() {
			out.Index(i).Set(tidy(v.Index(i)))
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				out.Field(i).Set(tidy(v.Field(i)))
			}
		}
	}
	return out
}

// JSON writes a command's result for other programs.
func JSON(w io.Writer, command string, result any) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(struct {
		Schema  int    `json:"schema"`
		Command string `json:"command"`
		Result  any    `json:"result"`
	}{Schema, command, tidy(reflect.ValueOf(result)).Interface()})
}

func code(s string) string { return "`" + strings.ReplaceAll(Clean(s), "`", "'") + "`" }

func place(file string, line int) string {
	if line > 0 {
		return fmt.Sprintf("%s:%d", file, line)
	}
	return file
}
