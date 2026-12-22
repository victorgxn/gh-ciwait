package analyze

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// failing has the tests fail for these pushes, and for another one in twenty.
func failing(w *world, bad func(push int) bool, rerun string) {
	w.fail = func(push int, job string, attempt int) string {
		switch {
		case attempt > 1:
			return rerun
		case job == "test" && (bad(push) || push%20 == 3):
			return "Run npm test"
		}
		return ""
	}
}

// TestBrokenForAll has a day on which the tests failed whoever pushed.
func TestBrokenForAll(t *testing.T) {
	day := func(push int) bool { return push >= 40 && push < 48 && push != 44 }
	w := world{yaml: plain, pushes: 100, step: usual(with(quick, "Run npm test", 200.))}
	failing(&w, day, "stop")
	rep := Rank(w.history(t), prices())
	f := find(rep, "broken-for-all")
	if f == nil || rep.Blame == nil || *rep.Blame != (Blame{Common: 7, Own: 4}) {
		t.Fatalf("%+v, %+v, %s", f, rep.Blame, titles(rep))
	}
	if f.Title != "`test` failed for everyone on Nov 4" || f.Open || f.Step != "Run npm test" || f.File != ".github/workflows/ci.yml" || len(f.Examples) != 3 {
		t.Errorf("%+v", f)
	}
	for _, want := range []string{"Between Nov 4, 20:00 and Nov 5, 06:30 UTC, `test` failed at `Run npm test` for 7 of 8 pull requests. Of the other pushes, 4% fail there.", "It turned 7 pushes red, whose authors waited about 3m "} {
		if !strings.Contains(strings.Join(f.Why, "\n"), want) {
			t.Errorf("no %q in %q", want, f.Why)
		}
	}
	if !strings.Contains(f.Fix, "Run these checks on `main` after every merge") || !strings.Contains(f.Fix, "Enterprise Cloud") {
		t.Errorf("after a bad merge: %s", f.Fix)
	}

	w.yaml = strings.Replace(plain, "  pull_request:\n", "  pull_request:\n  merge_group:\n", 1)
	if f = find(Rank(w.history(t), prices()), "broken-for-all"); f == nil || !strings.Contains(f.Fix, "should have kept that out") {
		t.Errorf("with a merge queue: %+v", f)
	}

	w.yaml = plain
	failing(&w, day, "") // everyone ran it again, and it passed
	rep = Rank(w.history(t), prices())
	if f = find(rep, "broken-for-all"); f == nil || !strings.Contains(f.Fix, "Run again later, 7 of them passed with no change, so the cause was a download or a service.") {
		t.Errorf("after a bad hour of a service: %+v", f)
	}
	if f = find(rep, "flaky"); f == nil || !strings.HasPrefix(f.Why[0], "4 of 100 pushes") {
		t.Errorf("what failed for everyone isn't flaky: %+v", f)
	}
}

// TestBrokenNow has the tests fail for everyone up to the last push.
func TestBrokenNow(t *testing.T) {
	w := world{yaml: plain, pushes: 100, step: usual(with(quick, "Run npm test", 200.))}
	failing(&w, func(push int) bool { return push >= 95 }, "stop")
	rep := Rank(w.history(t), prices())
	f := rep.Findings[0]
	if f.ID != "broken-for-all" || !f.Open || !f.Strong || f.Title != "`test` has been failing for everyone since 06:30 UTC" || f.Touches != 1 || !strings.HasPrefix(f.Fix, "Repair this first") {
		t.Errorf("%+v", f)
	}
	failing(&w, func(push int) bool { return push >= 94 && push < 99 }, "stop")
	if f := find(Rank(w.history(t), prices()), "broken-for-all"); f == nil || f.Open {
		t.Errorf("the last push got through: %+v", f)
	}
}

// Failures in a row that say nothing about the others.
func TestNotBrokenForAll(t *testing.T) {
	for name, set := range map[string]func(*world){
		"one branch that keeps failing": func(w *world) {
			w.branch = func(push int) string {
				if push >= 40 && push < 48 {
					return "feat/stubborn"
				}
				return fmt.Sprint("feat/", push)
			}
		},
		"a bot's pull requests": func(w *world) {
			w.branch = func(push int) string {
				if push >= 40 && push < 48 {
					return fmt.Sprint("dependabot/npm_and_yarn/x-", push)
				}
				return fmt.Sprint("feat/", push)
			}
		},
	} {
		w := world{yaml: plain, pushes: 100, step: usual(quick)}
		failing(&w, func(push int) bool { return push >= 40 && push < 48 }, "stop")
		set(&w)
		if rep := Rank(w.history(t), prices()); find(rep, "broken-for-all") != nil || rep.Blame.Own != 12 {
			t.Errorf("%s: %+v, %+v", name, find(rep, "broken-for-all"), rep.Blame)
		}
	}

	w := world{yaml: plain, pushes: 100, step: usual(quick)} // a stack of branches that somebody pushed together
	failing(&w, func(push int) bool { return push >= 40 && push < 48 }, "stop")
	h := w.history(t)
	for i, r := range h.Runs {
		if r.Actor.Login = fmt.Sprint("dev", i%7); i >= 40 && i < 48 {
			r.Actor.Login = "stacker"
			by := h.Runs[40].Created.Add(time.Duration(i-40) * time.Second).Sub(r.Created)
			r.Created, r.Updated = r.Created.Add(by), r.Updated.Add(by)
			for k := range r.Jobs {
				j := &r.Jobs[k]
				j.Created, j.Start, j.End = j.Created.Add(by), j.Start.Add(by), j.End.Add(by)
			}
		}
	}
	if f := find(Rank(h, prices()), "broken-for-all"); f != nil {
		t.Errorf("a stack: %+v", f)
	}

	wrong := 0
	for seed := range 60 {
		w := world{yaml: plain, pushes: 120, seed: uint64(seed), step: usual(quick)}
		w.branch = func(push int) string { return fmt.Sprint("feat/", int(w.chance("branch", push)*60)) }
		w.fail = func(push int, job string, attempt int) string {
			switch {
			case attempt > 1:
				return "stop"
			case w.chance("fails", push, job) < .2:
				return map[string]string{"test": "Run npm test", "lint": "Run npm run lint"}[job]
			}
			return ""
		}
		if find(Rank(w.history(t), prices()), "broken-for-all") != nil {
			wrong++
		}
	}
	if wrong > 5 {
		t.Errorf("a third of the pushes fail by themselves: %d of 60 histories have something that was broken for all", wrong)
	}
}

// TestLostMachines has jobs that never got to their own steps, or stopped with none that failed.
func TestLostMachines(t *testing.T) {
	w := world{yaml: plain, pushes: 100, step: usual(with(quick, "Run npm test", 200.)), fail: func(push int, job string, attempt int) string {
		if attempt == 1 && job == "test" && push%25 == 4 {
			return "Set up job"
		}
		return ""
	}}
	h := w.history(t)
	cut := []int{17, 51, 80}
	for _, i := range cut {
		r := h.Runs[i]
		r.Conclusion = "failure"
		for k := range r.Jobs {
			if j := &r.Jobs[k]; j.Name == "test" {
				j.Conclusion = "failure"
				for s := range j.Steps[len(j.Steps)-2:] {
					j.Steps[len(j.Steps)-2+s].Conclusion = "cancelled"
				}
			}
		}
	}
	rep := Rank(h, prices())
	f := find(rep, "lost-machine")
	if f == nil || *rep.Blame != (Blame{Machine: 7}) || find(rep, "flaky") != nil {
		t.Fatalf("%+v, %+v, %s", f, rep.Blame, titles(rep))
	}
	if f.Title != "`test` fails because of its machine, not the code" || f.Why[0] != "In 7 of 100 pushes nothing else failed. How their 7 jobs ended: 4 at `Set up job` and 3 part-way, with no step to blame." || !strings.Contains(f.Fix, "githubstatus.com") {
		t.Errorf("%+v", f)
	}
	for i := range h.Runs {
		for k := range h.Runs[i].Jobs {
			h.Runs[i].Jobs[k].Labels = []string{"self-hosted"}
		}
	}
	if f = find(Rank(h, prices()), "lost-machine"); f == nil || !strings.HasPrefix(f.Fix, "Look for what stops these machines") {
		t.Errorf("own machines: %+v", f)
	}
	for _, i := range cut {
		for k := range h.Runs[i].Jobs {
			if j := &h.Runs[i].Jobs[k]; j.Name == "test" {
				j.Steps, j.Runner, j.Attempt = nil, "", 1
			}
		}
	}
	for _, i := range []int{4, 29, 54, 79} {
		h.Runs[i].Conclusion, h.Runs[i].Attempt = "success", 1
		h.Runs[i].Jobs = h.Runs[i-1].Jobs
	}
	if f = find(Rank(h, prices()), "lost-machine"); f == nil || !strings.Contains(f.Fix, "billing page") {
		t.Errorf("no machine at all: %+v", f)
	}
}
