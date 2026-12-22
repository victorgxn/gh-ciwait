package analyze

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// TestJobsThatEndTogether has jobs of about the same length side by side. A change to one brings next to nothing, so
// the advice has to be about all of them, and its figure what the same pushes gain when all of them are fixed.
func TestJobsThatEndTogether(t *testing.T) {
	const head = "name: CI\non: pull_request\njobs:\n  lint: {runs-on: x, steps: [{run: npm run lint}]}\n"
	job := func(name, run string) string {
		return fmt.Sprintf("  %s:\n    runs-on: x\n    steps: [{name: Install dependencies, run: npm ci}, {name: Check %s, run: %s}]\n", name, name, run)
	}
	for _, c := range []struct {
		jobs   []string
		took   map[string]float64
		halved []string // what the advice should shorten
	}{
		{[]string{"unit", "e2e"}, map[string]float64{"Check unit": 400, "Check e2e": 390}, []string{"unit", "e2e"}},
		{[]string{"unit", "e2e", "api"}, map[string]float64{"Check unit": 400, "Check e2e": 380, "Check api": 390}, []string{"unit", "e2e", "api"}},
		{[]string{"unit", "e2e", "api"}, map[string]float64{"Check unit": 400, "Check e2e": 380, "Check api": 150}, []string{"unit", "e2e"}},
		{[]string{"unit", "e2e"}, map[string]float64{"Check unit": 400, "Check e2e": 120}, nil},
		{[]string{"unit", "e2e"}, map[string]float64{"Check unit": 50, "Check e2e": 48}, nil},
	} {
		yaml, fixed := head, map[string]float64{}
		for _, j := range c.jobs {
			yaml += job(j, "npx vitest")
			fixed["Check "+j] = c.took["Check "+j]
		}
		for _, j := range c.halved {
			fixed["Check "+j] /= 2
		}
		for seed := range uint64(5) {
			w := world{yaml: yaml, seed: seed, pushes: 100, step: usual(with(c.took, "Install dependencies", 15.))}
			h := w.history(t)
			rep := Rank(h, prices())
			f := find(rep, "level")
			if c.halved == nil {
				if f != nil {
					t.Errorf("%v, seed %d: %+v", c.took, seed, f)
				}
				continue
			}
			if f == nil || !f.Strong || &rep.Findings[0] != f || len(f.Parts) != len(c.halved) {
				t.Fatalf("%v, seed %d: %+v of %s", c.took, seed, f, titles(rep))
			}
			for _, j := range c.halved {
				if !strings.Contains(f.Title, code(j)) {
					t.Errorf("%v, seed %d: nothing about %s in %q", c.took, seed, j, f.Title)
				}
			}
			for _, o := range rep.Findings[1:] {
				if o.ID == "split-tests" && o.Strong {
					t.Errorf("%v, seed %d: said twice: %s", c.took, seed, titles(rep))
				}
			}
			w.step = usual(with(fixed, "Install dependencies", 15.))
			was, n := waited(h, f.Since)
			now, _ := waited(w.history(t), f.Since)
			if promised, real := f.Weekly/(rep.PerWeek/float64(n)), was-now; math.Abs(promised-real) > .1*real {
				t.Errorf("%v, seed %d: promised %.0f s a push, really %.0f", c.took, seed, promised/float64(n), real/float64(n))
			}
		}
	}
}
