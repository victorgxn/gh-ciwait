package github

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/githubtest"
)

// TestChanges reads what each pull request changes, and which commits only bring main in.
func TestChanges(t *testing.T) {
	runs := pushesEvery(40, 0)
	for i := range runs {
		runs[i].Branch = fmt.Sprint("fix/", i)
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprint(i, ".md")
	}
	f := &githubtest.Server{Runs: runs, Changes: map[string][]string{"fix/3": {"README.md", "docs/a.md"}, "fix/4": many, "fix/39": {"main.go"}},
		Merges: map[string]string{"sha007": "Merge branch 'main' into fix/7", "sha008": "Merge remote-tracking branch 'origin/main' into fix/8", "sha009": "Merge branch 'fix/2' into fix/9"}}
	c, _ := start(t, f)
	o := opts()
	o.Changes = true
	h, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Changes) != 2 || !slices.Equal(h.Changes["sha003"], []string{"README.md", "docs/a.md"}) || !slices.Equal(h.Changes["sha039"], []string{"main.go"}) {
		t.Errorf("changes: %v", h.Changes)
	}
	if len(h.Updates) != 2 || !h.Updates["sha007"] || !h.Updates["sha008"] {
		t.Errorf("updates: %v", h.Updates)
	}

	o.Changes, f.NoGraph = false, true
	if h, err = c.Load(context.Background(), o); err != nil || len(h.Changes)+len(h.Updates) > 0 || len(h.Runs) != 40 {
		t.Errorf("without GraphQL: %v, %v, %v", err, h.Changes, h.Updates)
	}
}

// TestUpdates tells a merge of main from everything that looks like one.
func TestUpdates(t *testing.T) {
	pushed, not := parent{SHA: "a"}, parent{SHA: "b"}
	pushed.Suites.Total = 4
	for _, c := range []struct {
		headline string
		parents  []parent
		want     bool
	}{
		{"Merge branch 'main' into feat/x", []parent{pushed, pushed}, true},
		{"Merge branch 'main' of github.com:acme/shop into feat/x", []parent{pushed, not}, true},
		{"Merge remote-tracking branch 'upstream/main'", []parent{pushed, not}, true},
		{"Merge branch 'main' into feat/x", []parent{not, pushed}, false}, // the push had commits of its own before it
		{"Merge branch 'maintenance' into feat/x", []parent{pushed, pushed}, false},
		{"Merge branch 'main' into feat/x", []parent{pushed}, false}, // squashed
		{"Merge pull request #12 from acme/main", []parent{pushed, pushed}, false},
	} {
		if got := (&commit{headline: c.headline, parents: c.parents}).updates("main"); got != c.want {
			t.Errorf("%s with %d parents: %v", c.headline, len(c.parents), got)
		}
	}
}

// TestStrict reads whether branches have to be up to date, where the rules say so.
func TestStrict(t *testing.T) {
	const rule = `{"type":"required_status_checks","parameters":{"strict_required_status_checks_policy":%v,"required_status_checks":[{"context":"test (1)"}]}}`
	yes, no := true, false
	for name, c := range map[string]struct {
		rules, classic string
		want           *bool
	}{
		"strict":                   {fmt.Sprintf(rule, true), "", &yes},
		"not strict":               {fmt.Sprintf(rule, false), "", &no},
		"either":                   {fmt.Sprintf(rule, false) + "," + fmt.Sprintf(rule, true), "", &yes},
		"classic doesn't say":      {"", `"test (1)"`, nil},
		"nor does it with a rule":  {fmt.Sprintf(rule, false), `"test (1)"`, nil},
		"a strict rule wins":       {fmt.Sprintf(rule, true), `"test (1)"`, &yes},
		"nothing is required here": {"", "", nil},
	} {
		c1, _ := start(t, &githubtest.Server{Runs: pushesEvery(20, 0), Rules: c.rules, Classic: c.classic})
		h, err := c1.Load(context.Background(), opts())
		if err != nil {
			t.Fatal(err)
		}
		if (h.Strict == nil) != (c.want == nil) || h.Strict != nil && *h.Strict != *c.want {
			t.Errorf("%s: %v", name, h.Strict)
		}
	}
}

// TestPullOfTheTime picks the pull request that was open when the push came.
func TestPullOfTheTime(t *testing.T) {
	runs := pushesEvery(3, 0)
	runs[0].Minute = -45 // to the older pull request of the same branch
	c, _ := start(t, &githubtest.Server{Runs: runs, Changes: map[string][]string{"fix/a": {"new.go"}}})
	o := opts()
	o.Changes, o.Since = true, t0.Add(-24*time.Hour)
	h, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Changes["sha000"], []string{"old.go"}) || !slices.Equal(h.Changes["sha001"], []string{"new.go"}) {
		t.Errorf("%v", h.Changes)
	}
}
