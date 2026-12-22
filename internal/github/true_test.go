package github

import (
	"context"
	"fmt"
	"testing"

	"github.com/victorgxn/gh-ciwait/internal/githubtest"
)

// GitHub's own scan came first, and says refs/pull/N/head where the others name the branch.
func TestChangesBehindAScan(t *testing.T) {
	var runs []githubtest.Run
	changes := map[string][]string{}
	for i, r := range pushesEvery(40, 0) {
		r.Branch = fmt.Sprint("fix/", i)
		changes[r.Branch] = []string{"README.md"}
		runs = append(runs, githubtest.Run{Workflow: 4, Minute: r.Minute, Took: 600, Event: "dynamic", SHA: r.SHA, Branch: fmt.Sprintf("refs/pull/%d/head", i)}, r)
	}
	c, _ := start(t, &githubtest.Server{Runs: runs, Jobs: 1, Changes: changes})
	o := opts()
	o.Changes = true
	h, err := c.Load(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Changes) != 40 {
		t.Errorf("the files of %d pushes are known, want 40", len(h.Changes))
	}
}
