package report

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/analyze"
)

func span2(from, to time.Time) string {
	const d = "Jan 2"
	if from.Year() != to.Year() {
		return from.Format(d+", 2006") + " to " + to.Format(d+", 2006")
	}
	if from.YearDay() == to.YearDay() {
		return "on " + from.Format(d)
	}
	return from.Format(d) + " to " + to.Format(d)
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Rank writes the report of what to fix first.
func Rank(w io.Writer, r *analyze.Report, s Style) error {
	d := &doc{Style: s, free: r.Free}
	d.title(fmt.Sprintf("How long a push to %s waits for CI", Clean(r.Repo)))
	if r.Sampled {
		d.para(fmt.Sprintf("%s spread over %s, out of about %s a week.", count(r.Pushes, "push", "pushes"), span2(r.From, r.To), thousands(r.PerWeek)), 0)
	} else {
		d.para(fmt.Sprintf("%s, %s, about %s a week.", count(r.Pushes, "push", "pushes"), span2(r.From, r.To), thousands(r.PerWeek)), 0)
	}
	d.gap()
	if r.Median > 0 {
		what := "every job to end"
		if n := len(r.WaitsFor); n > 0 {
			what = "the " + count(n, "required check", "required checks")
		}
		d.para(fmt.Sprintf("Half of the pushes wait over %s for %s, and 1 in 10 over %s.", d.strong(analyze.Dur(r.Median)), what, d.strong(analyze.Dur(r.P90))), 0)
		if c := r.Changed; c != nil {
			what := ""
			switch n := len(c.What); {
			case n > 3:
				what = Clean(strings.Join(c.What[:2], ", ")) + fmt.Sprintf(" and %d more", n-2)
			case n > 1:
				what = Clean(strings.Join(c.What[:n-1], ", ") + " and " + c.What[n-1])
			case n == 1:
				what = Clean(c.What[0])
			}
			d.gap()
			d.para(fmt.Sprintf("That is since %s, when %s changed: before, half of them waited over %s. The rest of this report is about the %s since then too.", c.At.Format("Jan 2"), what, analyze.Dur(c.Before), count(c.Green, "green push", "green pushes")), 0)
		}
		for _, b := range r.Bursts {
			d.gap()
			when := "on " + b.From.Format("Jan 2") + " between " + b.From.Format("15:04") + " and " + b.To.Format("15:04") + " UTC"
			if b.From.YearDay() != b.To.YearDay() {
				when = "between " + b.From.Format("Jan 2, 15:04") + " and " + b.To.Format("Jan 2, 15:04") + " UTC"
			}
			d.para(fmt.Sprintf("That leaves out %s made %s, when machines ran short: half of them waited over %s. It looks like an incident (githubstatus.com lists GitHub's) or a burst, such as a bot opening many pull requests at once, and not like something to fix in the workflows.", count(b.Pushes, "push", "pushes"), when, analyze.Dur(b.Median)), 0)
		}
		if r.Changed != nil || len(r.Bursts) > 0 {
			d.gap()
		}
	}
	d.para(outcome(r)+"."+blame(r), 0)
	if r.Median == 0 {
		d.gap()
		d.para("So there is no wait to measure. Read further back with --pushes or --since, or look at another event, as in --event push.", 0)
	}

	if len(r.Parts) > 0 {
		d.head("Where the wait goes")
		var rows []row
		for _, p := range r.Parts {
			rows = append(rows, row{name: p.Name, cells: []string{analyze.Percent(p.Share), analyze.Dur(p.Seconds)}, share: p.Share})
		}
		d.table([]string{"Part", "Share", "A push"}, rows)
	}
	if len(r.Last) > 0 {
		d.head("Which job ends last")
		var rows []row
		for i, l := range r.Last {
			if i == 4 || i > 0 && l.Share < .03 {
				break
			}
			rows = append(rows, row{name: code(l.Name), cells: []string{analyze.Percent(l.Share), "runs " + analyze.Dur(l.Seconds)}})
		}
		d.table([]string{"Job", "Of the pushes", "Time"}, rows)
	}

	top := s.Top
	if top <= 0 {
		top = 3
	}
	strong := 0
	for _, f := range r.Findings {
		if f.Strong && strong < top {
			strong++
		}
	}
	switch {
	case strong == 0 && r.Median > 0:
		d.head("Nothing big to fix")
		text := "No change found here would take much off the wait, alone or with others."
		if len(r.Findings) > 0 {
			text += " The rest is below, if you want to polish."
		}
		d.para(text, 2)
	case strong > 0:
		d.head("Start here")
		for i := range strong {
			if i == 1 {
				d.head("Then")
			} else if i > 1 {
				d.gap()
			}
			d.finding(i+1, &r.Findings[i])
		}
		if t := r.Together; t != nil && t.Median < t.Before-5 && slices.Max(t.Findings) <= strong {
			d.gap()
			since := ""
			if !t.Since.IsZero() {
				since = " since " + t.Since.Format("Jan 2")
			}
			d.para(fmt.Sprintf("Savings overlap, so they don't add up. Numbers %s together would take the median wait%s from %s to %s.", join(t.Findings), since, analyze.Dur(t.Before), analyze.Dur(t.Median)), 0)
		}
	}
	if rest := r.Findings[strong:]; len(rest) > 0 {
		d.head("Smaller")
		var items []string
		for i, f := range rest {
			if i == 8 {
				items = append(items, count(len(rest)-i, "more is", "more are")+" in the JSON output.")
				break
			}
			items = append(items, Clean(f.Title)+": "+gain(&f)+d.tail(&f))
		}
		d.bullets(items)
	}

	if r.Minutes >= 1 {
		d.head("Machine time")
		total := fmt.Sprintf("The jobs that these pushes start take about %s minutes a month", thousands(r.Minutes))
		switch {
		case r.Dollars >= 1:
			total += fmt.Sprintf(": %s at GitHub's list prices of %s, before what your plan includes", usd(r.Dollars), analyze.PricesRead)
		case r.Free:
			total += ", free because the repository is public"
		}
		d.para(total+".", 2)
		if len(r.Machines) > 1 && !r.Free {
			var rows []row
			for i, m := range r.Machines {
				if i == 5 || m.Share < .01 {
					break
				}
				c := []string{analyze.Percent(m.Share)}
				if r.Dollars >= 1 {
					c = append(c, usd(m.Dollars))
				}
				rows = append(rows, row{name: code(m.Name), cells: c})
			}
			head := []string{"Runner", "Minutes"}
			if r.Dollars >= 1 {
				head = append(head, "A month")
			}
			d.table(head, rows)
		}
	}
	d.notes(r.Notes)
	return d.flush(w)
}

func (d *doc) strong(s string) string {
	if d.Markdown {
		return "**" + s + "**"
	}
	return s
}

func outcome(r *analyze.Report) string {
	lead := fmt.Sprintf("%d of %d went green at the first attempt", r.Green, r.Pushes)
	if r.Green == 0 {
		lead = "None went green at the first attempt"
	}
	var rest []string
	for _, p := range []struct {
		n    int
		what string
	}{{r.Red, "%d went red"}, {r.Cancelled, "%d got cancelled"}, {r.Held, "%d had to wait for an approval or a free slot first"},
		{r.Blank, "%d never started"}, {r.Idle, "%d had none of those jobs to run"}} {
		if p.n > 0 {
			rest = append(rest, fmt.Sprintf(p.what, p.n))
		}
	}
	switch {
	case len(rest) == 0:
		return lead
	case r.Green == 0:
		lead += ":"
		if len(rest) == 1 {
			return lead + " " + rest[0]
		}
		return lead + " " + strings.Join(rest[:len(rest)-1], ", ") + " and " + rest[len(rest)-1]
	case len(rest) == 1:
		return lead + ", and " + rest[0]
	}
	return lead + ", " + strings.Join(rest[:len(rest)-1], ", ") + " and " + rest[len(rest)-1]
}

// blame says what turned the red pushes red, when it wasn't only what they changed.
func blame(r *analyze.Report) string {
	b := r.Blame
	if b == nil || b.Common+b.Machine+b.Luck == 0 {
		return ""
	}
	var what []string
	for _, p := range []struct {
		n         int
		one, many string
	}{
		{b.Common, "failed on something that was broken for everyone", ""},
		{b.Machine, "failed because a machine did", ""},
		{b.Luck, "passed when it ran again", "passed when they ran again"},
	} {
		if p.n == 1 || p.n > 0 && p.many == "" {
			what = append(what, fmt.Sprint(p.n, " ", p.one))
		} else if p.n > 0 {
			what = append(what, fmt.Sprint(p.n, " ", p.many))
		}
	}
	text := " Of the red ones, " + what[0]
	if n := len(what); n > 1 {
		text = " Of the red ones, " + strings.Join(what[:n-1], ", ") + " and " + what[n-1]
	}
	switch b.Own {
	case 0:
		return text + "."
	case 1:
		return text + ". As far as the runs tell, 1 failed on something of its own."
	}
	return text + fmt.Sprintf(". As far as the runs tell, %d failed on something of their own.", b.Own) // not "the other": some may have failed where it wasn't read
}

func join(n []int) string {
	var s []string
	for _, v := range n {
		s = append(s, fmt.Sprint(v))
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

func usd(x float64) string {
	if x < 0 {
		return "-" + usd(-x)
	}
	if x >= 1000 {
		return "$" + thousands(x)
	}
	return fmt.Sprintf("$%.0f", x)
}

// thousands writes an estimate: two digits that matter, and the rest zeros.
func thousands(x float64) string {
	if x >= 100 {
		unit := math.Pow(10, math.Floor(math.Log10(x))-1)
		x = math.Round(x/unit) * unit
	}
	s := fmt.Sprintf("%.0f", x)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// gain says what a finding is worth.
func gain(f *analyze.Finding) string {
	if f.Weekly <= 0 {
		var out []string
		if m := math.Abs(f.Minutes); m >= 1 {
			out = append(out, thousands(m)+" minutes of machine time a month")
		}
		if f.Dollars >= 1 {
			out = append(out, usd(f.Dollars))
		}
		if len(out) == 0 {
			return "rare so far"
		}
		return "frees " + strings.Join(out, ", ")
	}
	what := analyze.Dur(f.Saves) + " on " + analyze.Percent(f.Touches) + " of pushes"
	switch f.Basis {
	case analyze.UpTo:
		return "up to " + what
	case analyze.Likely:
		return "about " + what
	}
	return what
}

func (d *doc) tail(f *analyze.Finding) string {
	if f.File == "" {
		return ""
	}
	return " (" + d.where(f.File, f.Line) + ")"
}

// where names a line of a file. A terminal gets it bare, which most turn into a link.
func (d *doc) where(file string, line int) string {
	if d.Markdown {
		return code(place(file, line))
	}
	return place(Clean(file), line)
}

func (d *doc) finding(n int, f *analyze.Finding) {
	lead := gain(f)
	if f.Weekly > 0 {
		lead = "Saves " + lead + ", " + analyze.Long(f.Weekly) + " of waiting a week"
		if f.Basis == analyze.UpTo {
			lead += " at most"
		}
		lead += "."
		switch {
		case f.Dollars <= -1:
			lead += fmt.Sprintf(" Costs about %s more a month in machines.", usd(-f.Dollars))
		case f.Minutes <= -1 && !d.free:
			lead += fmt.Sprintf(" Uses about %s more machine minutes a month.", thousands(-f.Minutes))
		}
	} else {
		lead = strings.ToUpper(lead[:1]) + lead[1:] + "."
	}
	if d.Markdown {
		d.line(fmt.Sprintf("%d. **%s**  ", n, Clean(f.Title)))
		d.line("   " + lead + "  ")
		for _, w := range f.Why {
			d.line("   " + Clean(w) + "  ")
		}
		d.line("   **Fix:** " + Clean(f.Fix))
		for i := range f.Parts {
			d.line("   - " + d.part(&f.Parts[i]))
		}
	} else {
		for i, l := range wrap(Clean(f.Title), d.width()-3) {
			mark := "   "
			if i == 0 {
				mark = fmt.Sprintf("%-3s", fmt.Sprintf("%d.", n))
			}
			d.line(d.paint(bold, mark) + d.inline(l))
		}
		for _, l := range wrap(lead, d.width()-3) {
			d.line("   " + d.paint(green, l))
		}
		for _, w := range f.Why {
			d.para(Clean(w), 3)
		}
		d.para("Fix: "+Clean(f.Fix), 3)
		for i := range f.Parts {
			for k, l := range wrap(d.part(&f.Parts[i]), d.width()-5) {
				d.line([]string{"   - ", "     "}[min(k, 1)] + d.inline(l))
			}
		}
	}
	if f.Patch != "" {
		d.patch(f.Patch, 3)
	}
	var where []string
	if f.File != "" {
		where = append(where, d.where(f.File, f.Line))
	}
	if n := len(f.Examples); n > 0 {
		where = append(where, "for example "+f.Examples[n-1]) // the newest: its log is still there
	}
	if len(where) == 0 {
		return
	}
	if d.Markdown {
		d.line("")
		d.line("   " + strings.Join(where, ", "))
		return
	}
	for _, l := range where {
		d.line("   " + d.paint(dim, l))
	}
}

// part is one of the changes that only help together.
func (d *doc) part(f *analyze.Finding) string {
	return Clean(f.Title) + ". " + Clean(f.Fix) + d.tail(f)
}

func (d *doc) notes(notes []string) {
	if len(notes) == 0 {
		return
	}
	d.head("Good to know")
	var out []string
	for _, n := range notes {
		out = append(out, Clean(n))
	}
	d.bullets(out)
}

// Trend writes what changed speed, and when.
func Trend(w io.Writer, t *analyze.Trend, s Style) error {
	d := &doc{Style: s}
	d.title(fmt.Sprintf("What changed speed in the CI of %s", Clean(t.Repo)))
	d.para(fmt.Sprintf("%s, %s. %s ran often enough to tell.", count(t.Pushes, "push", "pushes"), span2(t.From, t.To), count(t.Jobs, "job", "jobs")), 0)
	if len(t.Weeks) > 1 {
		d.head("The wait over time")
		top := 0.0
		for _, k := range t.Weeks {
			top = max(top, k.Median)
		}
		var rows []row
		for _, k := range t.Weeks {
			r := row{name: "from " + k.From.Format("Jan 2"), cells: []string{count(k.Pushes, "push", "pushes"), analyze.Percent(k.Red) + " red", "-"}}
			if k.Median > 0 {
				r.cells[2], r.share = analyze.Dur(k.Median), k.Median/top
			}
			rows = append(rows, r)
		}
		d.table([]string{"When", "Pushes", "Red", "Median wait"}, rows)
	}
	if t.Wait != nil {
		d.gap()
		d.para(fmt.Sprintf("The whole wait got %s around %s: %s before, %s since.", direction(t.Wait), t.Wait.To.Format("Jan 2"), analyze.Dur(t.Wait.Before), analyze.Dur(t.Wait.After)), 0)
	}
	if len(t.Moves) == 0 {
		d.gap()
		d.para("No job changed speed for good in this window. Runs differ from one another, but no more than chance explains.", 0)
		return d.flush(w)
	}
	for i := range t.Moves {
		m := &t.Moves[i]
		if i == 0 && m.After > m.Before {
			d.head("Slower")
		} else if m.After < m.Before && (i == 0 || t.Moves[i-1].After > t.Moves[i-1].Before) {
			d.head("Faster")
		}
		name := code(m.Job)
		if m.Step != "" {
			name = code(m.Step) + " in " + name
		}
		text := fmt.Sprintf("%s: %s, from %s to %s, around %s.", name, direction(m), analyze.Dur(m.Before), analyze.Dur(m.After), m.To.Format("Jan 2"))
		if m.File != "" {
			text += " " + d.where(m.File, m.Line) + "."
		}
		d.bullets([]string{text + " Merged then: " + m.Link})
	}
	return d.flush(w)
}

func direction(m *analyze.Move) string {
	if m.After < m.Before {
		return analyze.Dur(m.Before-m.After) + " faster"
	}
	return analyze.Dur(m.After-m.Before) + " slower"
}

// Compare writes the verdict on one change.
func Compare(w io.Writer, c *analyze.Comparison, s Style) error {
	side := func(pushes int, median float64) string {
		if pushes == 0 {
			return "-"
		}
		return analyze.Dur(median)
	}
	d := &doc{Style: s}
	what := "the wait for CI"
	if c.What != "wait" {
		what = code(c.What)
	}
	d.title(fmt.Sprintf("Did %s change?", what))
	of := "the change at " + c.At.UTC().Format("Jan 2, 15:04 UTC")
	if c.Pull > 0 {
		of = fmt.Sprintf("#%d, %s, merged on %s", c.Pull, code(c.Title), c.At.UTC().Format("Jan 2, 15:04 UTC"))
	}
	d.para(fmt.Sprintf("%s: pushes before and after %s.", Clean(c.Repo), of), 0)
	d.gap()
	verdict := ""
	switch c.Verdict {
	case analyze.Faster, analyze.Slower:
		near, far := math.Abs(c.Low), math.Abs(c.High)
		verdict = fmt.Sprintf("%s by %s (between %s and %s)", strings.ToUpper(string(c.Verdict[:1]))+string(c.Verdict[1:]), analyze.Dur(c.Shift), analyze.Dur(min(near, far)), analyze.Dur(max(near, far)))
		if c.Only != "" {
			verdict += " for the pushes that run " + code(c.Only)
		}
		verdict += "."
	case analyze.TooFew:
		verdict = "Too early to say."
	default:
		verdict = "No difference that these pushes can show."
	}
	paint := yellow
	if c.Verdict == analyze.Faster {
		paint = green
	}
	if d.Markdown {
		d.para("**"+verdict+"**", 0)
	} else {
		for _, l := range wrap(verdict, d.width()) {
			d.line(d.paint(bold+paint, shown(l, d.Color)))
		}
	}
	if c.Verdict == analyze.Unclear && c.Low < 0 && c.High > 0 {
		d.para(fmt.Sprintf("If there is one, it is no more than %s faster or %s slower.", analyze.Dur(c.Low), analyze.Dur(c.High)), 0)
	}
	d.gap()
	red := func(s analyze.Side) string {
		if s.All == 0 {
			return "-"
		}
		return fmt.Sprintf("%d of %d red", s.Red, s.All)
	}
	d.table([]string{"", "Timed", "Median", "Failed"}, []row{
		{name: "before", cells: []string{count(c.Before.Pushes, "push", "pushes"), analyze.Dur(c.Before.Median), red(c.Before)}},
		{name: "after", cells: []string{count(c.After.Pushes, "push", "pushes"), analyze.Dur(c.After.Median), red(c.After)}}})
	if len(c.Kinds) > 1 {
		d.gap()
		d.para("Pushes don't all run the same jobs, so a different mix moves the median by itself. By the longest job they ran:", 0)
		d.gap()
		var rows []row
		for i, k := range c.Kinds {
			if i == 4 {
				break
			}
			rows = append(rows, row{name: code(k.Job), cells: []string{fmt.Sprintf("%d before, %d after", k.Before, k.After), side(k.Before, k.Was) + " → " + side(k.After, k.Now)}})
		}
		d.table([]string{"Longest job", "Timed", "Median"}, rows)
	}
	if c.Redder > 0 {
		d.gap()
		d.para(fmt.Sprintf("Pushes fail more often since then. If nothing had changed, this many failures would come up %s of the time.", analyze.Percent(c.Redder)), 0)
	}
	for _, l := range []struct {
		head  string
		names []string
	}{{"No longer runs", c.Gone}, {"Runs now, and didn't before", c.New}} {
		if len(l.names) == 0 {
			continue
		}
		d.head(l.head)
		var items []string
		for i, n := range l.names {
			if i == 10 {
				items = append(items, count(len(l.names)-i, "more", "more"))
				break
			}
			items = append(items, code(n))
		}
		d.bullets(items)
	}
	d.notes(c.Notes)
	return d.flush(w)
}
