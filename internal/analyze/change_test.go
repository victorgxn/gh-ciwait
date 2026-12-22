package analyze

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
)

func TestTrendFindsWhenAJobChanged(t *testing.T) {
	for seed := range uint64(10) {
		w := world{yaml: plain, seed: seed, pushes: 120, step: func(push int, job, step string, luck float64) float64 {
			switch {
			case step == "Run npm test" && push >= 80:
				return 80 * luck
			case step == "Install dependencies" && job == "lint" && push >= 40:
				return 2 * luck
			}
			return usual(quick)(push, job, step, luck)
		}}
		r := Trends(w.history(t))
		if len(r.Moves) != 2 || r.Moves[0].Job != "test" || r.Moves[0].Step != "Run npm test" || r.Moves[1].Job != "lint" || r.Moves[1].Step != "Install dependencies" {
			t.Fatalf("seed %d: %+v", seed, r.Moves)
		}
		if at := start.Add(80 * 90 * time.Minute); r.Moves[0].To.Sub(at).Abs() > 6*time.Hour {
			t.Errorf("seed %d: test changed at %v, found %v", seed, at, r.Moves[0].To)
		}
		if !strings.Contains(r.Moves[0].Link, "/commits/main?since=2026-11-0") {
			t.Errorf("link: %s", r.Moves[0].Link)
		}
		if r.Wait == nil || r.Wait.After-r.Wait.Before < 25 || len(r.Weeks) < 7 {
			t.Errorf("wait: %+v, %d stretches", r.Wait, len(r.Weeks))
		}
	}
}

// TestManyJobsRaiseNoFalseAlarm has 40 jobs whose times jump around and never change for good.
func TestManyJobsRaiseNoFalseAlarm(t *testing.T) {
	var file strings.Builder
	file.WriteString("name: CI\non: pull_request\njobs:\n")
	for i := range 40 {
		fmt.Fprintf(&file, "  job%d: {runs-on: ubuntu-latest, steps: [{name: Work, run: ./work}]}\n", i)
	}
	alarms := 0
	for seed := range uint64(20) {
		w := world{yaml: file.String(), seed: seed, pushes: 100, step: func(_ int, _, _ string, luck float64) float64 { return 60 * math.Pow(luck, 4) }}
		h := w.history(t)
		if r := Trends(h); len(r.Moves) > 0 {
			alarms++
			t.Logf("seed %d: %+v", seed, r.Moves)
		}
		if f := find(Rank(h, prices()), "slower"); f != nil {
			t.Errorf("seed %d: %s", seed, f.Title)
		}
	}
	if alarms > 3 {
		t.Errorf("%d of 20 quiet histories raised an alarm", alarms)
	}
}

func TestCompare(t *testing.T) {
	cut := start.Add(60*90*time.Minute - time.Minute)
	at := func(change func(int, string, string, float64) float64, seed uint64, more ...func(*world)) *Comparison {
		w := world{yaml: plain, seed: seed, pushes: 100, step: func(push int, job, step string, luck float64) float64 {
			if push >= 60 {
				return change(push, job, step, luck)
			}
			return usual(quick)(push, job, step, luck)
		}}
		for _, m := range more {
			m(&w)
		}
		c, err := Compare(w.history(t), cut, "")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	wrong := 0
	for seed := range uint64(60) {
		if c := at(usual(quick), seed); c.Verdict != Unclear {
			wrong++
		}
	}
	if wrong > 3 {
		t.Errorf("%d of 60 comparisons of nothing found a difference", wrong)
	}
	for seed := range uint64(10) {
		c := at(usual(with(quick, "Run npm test", 25.)), seed)
		if c.Verdict != Faster || c.Shift > -14 || c.Shift < -26 || c.Before.Pushes != 60 || c.After.Pushes != 40 {
			t.Errorf("20 s faster: %+v", c)
		}
		if c = at(usual(with(quick, "Run npm test", 65.)), seed); c.Verdict != Slower {
			t.Errorf("20 s slower: %+v", c)
		}
	}
	c := at(usual(quick), 1, func(w *world) {
		w.fail = func(push int, job string, attempt int) string {
			switch {
			case attempt > 1:
				return "stop"
			case push >= 60 && push%3 == 0 && job == "test":
				return "Run npm test"
			}
			return ""
		}
	})
	if c.Redder == 0 || c.After.Red != 14 || c.Before.Red != 0 {
		t.Errorf("a third of the pushes turned red: %+v", c)
	}
}

// TestCompareSetsLikeAgainstLike has pushes that run the tests and pushes that skip them, as when only the docs change.
func TestCompareSetsLikeAgainstLike(t *testing.T) {
	cut := start.Add(60*90*time.Minute - time.Minute)
	compare := func(seed uint64, before, after, faster float64) *Comparison {
		w := world{yaml: plain, seed: seed, pushes: 120}
		w.step = func(push int, job, step string, luck float64) float64 {
			took := usual(with(quick, "Run npm test", 240.))(push, job, step, luck)
			if push >= 60 && step == "Run npm test" {
				took *= faster
			}
			return took
		}
		w.skips = func(push int, job string) bool {
			share := before
			if push >= 60 {
				share = after
			}
			return job == "test" && w.chance("docs", push) >= share
		}
		c, err := Compare(w.history(t), cut, "")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hidden, plainly := 0, 0
	for seed := range uint64(40) {
		// The tests got a fifth faster, and half of the pushes run them.
		c := compare(seed, .5, .5, .8)
		if len(c.Kinds) != 2 || c.Kinds[0].Job != "test" || c.Kinds[1].Job != "lint" || c.Kinds[0].Before+c.Kinds[1].Before != 60 || c.Kinds[0].Was-c.Kinds[0].Now < 30 || math.Abs(c.Kinds[1].Was-c.Kinds[1].Now) > 5 {
			t.Fatalf("seed %d: %+v", seed, c.Kinds)
		}
		switch {
		case c.Verdict == Faster && c.Only == "test" && c.Shift < -35 && c.Shift > -65:
			hidden++
		case c.Verdict == Faster && c.Only == "":
			plainly++
		case c.Verdict == Slower:
			t.Errorf("seed %d: slower, %+v", seed, c)
		}
	}
	if hidden+plainly < 36 || hidden < 15 {
		t.Errorf("the faster tests were found in %d of 40, %d of them only among the pushes that run them", hidden+plainly, hidden)
	}

	wrong, filtered := 0, 0
	for seed := range uint64(40) { // nothing changed but the mix, by chance or because of a new filter
		if c := compare(seed, .5, .5, 1); c.Verdict != Unclear {
			wrong++
		}
		c := compare(seed, 1, .4, 1)
		switch notes := strings.Join(c.Notes, " "); {
		case c.Verdict == Faster && c.Only == "" && strings.Contains(notes, "Pushes that run `test` take about as long as before. What changed is how many do: 100% of them before"):
			filtered++
		case c.Verdict != Unclear:
			t.Errorf("seed %d: a filter that skips the tests: %s %s %s", seed, c.Verdict, c.Only, notes)
		}
	}
	if filtered < 37 {
		t.Errorf("a filter that skips the tests was found %d times in 40", filtered)
	}
	if wrong > 3 {
		t.Errorf("%d of 40 comparisons of nothing found a difference", wrong)
	}
}

// TestCompareOnAnotherDay has times that also move, or only move, some way from the change that is asked about.
func TestCompareOnAnotherDay(t *testing.T) {
	compare := func(seed uint64, tests func(push int) float64) *Comparison {
		w := world{yaml: plain, seed: seed, pushes: 130, step: func(push int, job, step string, luck float64) float64 {
			return usual(with(quick, "Run npm test", tests(push)))(push, job, step, luck)
		}}
		c, err := Compare(w.history(t), start.Add(70*90*time.Minute-time.Minute), "")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	other, both, wrong := 0, 0, 0
	for seed := range uint64(20) {
		// The tests got faster 30 pushes before the change, which did nothing.
		c := compare(seed, func(push int) float64 {
			if push >= 40 {
				return 60
			}
			return 100
		})
		notes := strings.Join(c.Notes, " ")
		if c.Verdict != Unclear {
			wrong++
		}
		if strings.Contains(notes, "did move, but around Nov 4") || strings.Contains(notes, "did move, but around Nov 5") {
			other++
		} else {
			t.Logf("seed %d: %s by %.0f s: %s", seed, c.Verdict, c.Shift, notes)
		}
		// The change took 20 s off, and 30 pushes later something else took off 50 more.
		c = compare(seed, func(push int) float64 {
			switch {
			case push >= 100:
				return 30
			case push >= 70:
				return 80
			}
			return 100
		})
		if notes = strings.Join(c.Notes, " "); c.Verdict == Faster && c.Shift < -12 && c.Shift > -30 && strings.Contains(notes, "also moved around Nov 8") {
			both++
		} else {
			t.Logf("seed %d: %s by %.0f s: %s", seed, c.Verdict, c.Shift, notes)
		}
	}
	if other < 17 || both < 16 || wrong > 1 {
		t.Errorf("of 20, %d were told to look at the other day, and %d got the change's own share", other, both)
	}
}

func TestCompareSaysWhatNoLongerRuns(t *testing.T) {
	h := world{yaml: plain, pushes: 80, step: usual(with(quick, "Run npm run lint", 15.))}.history(t)
	at := h.Runs[40].Created
	for _, r := range h.Runs[40:] { // faster, because the tests are gone and lint checks nothing
		r.Jobs = slices.DeleteFunc(r.Jobs, func(j ci.Job) bool { return j.Name == "test" })
		for i := range r.Jobs {
			j := &r.Jobs[i]
			j.Steps = slices.DeleteFunc(j.Steps, func(s ci.Step) bool { return s.Name == "Run npm run lint" })
		}
	}
	c, err := Compare(h, at, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"lint › Run npm run lint", "test"}; c.Verdict != Faster || !slices.Equal(c.Gone, want) || len(c.New) > 0 || !strings.Contains(strings.Join(c.Notes, " "), "check lost") {
		t.Errorf("gone %q, new %q, %s: %v", c.Gone, c.New, c.Verdict, c.Notes)
	}
	if c, err = Compare(h, at, "lint"); err != nil || c.Verdict != Unclear || c.What != "lint" || len(c.Gone) != 1 {
		t.Errorf("only lint: %+v %v", c, err)
	}
	if _, err := Compare(h, at, "nope"); err == nil || !strings.Contains(err.Error(), "`lint` and `test`") {
		t.Errorf("unknown job: %v", err)
	}
	if c, _ := Compare(h, h.Runs[76].Created, ""); c.Verdict != TooFew {
		t.Errorf("4 pushes after: %+v", c)
	}
}
