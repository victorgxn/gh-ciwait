package github

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
)

const (
	perQuery = 25              // commits, or branches
	near     = 5 * time.Minute // a push starts its workflows within this; later runs of the same commit have another cause
)

// started is a run that GitHub knows a commit by.
type started struct {
	ID       int64     `json:"databaseId"`
	Event    string    `json:"event"`
	Created  time.Time `json:"createdAt"`
	Workflow struct {
		ID int64 `json:"databaseId"`
	} `json:"workflow"`
}

// commit is what a push left at the end of its branch.
type commit struct {
	runs     []started
	headline string
	parents  []parent
}

type parent struct {
	SHA    string `json:"oid"`
	Suites struct {
		Total int `json:"totalCount"` // none for a commit that was never the last of a push
	} `json:"checkSuites"`
}

// merged matches what git and GitHub call a commit that merges a branch into the current one.
var merged = regexp.MustCompile(`^Merge (?:remote-tracking )?branch '(?:origin/|upstream/)?([^']+)'`)

// updates reports whether a commit brings a branch into the one it was pushed to, and the push had nothing else.
func (c *commit) updates(branch string) bool {
	m := merged.FindStringSubmatch(c.headline)
	return m != nil && m[1] == branch && len(c.parents) == 2 && c.parents[0].Suites.Total > 0
}

// complete adds the runs that a listing left out. GitHub answers listings from its search, which now and then returns
// less than there is, and a push whose slowest workflow is missing looks fast. GraphQL reads what each commit started
// from elsewhere. Where it won't answer, the listing has to do. The same answer tells which pushes only bring the default
// branch in.
func (c *Client) complete(ctx context.Context, h *History, runs []*ci.Run, streams []*stream) error {
	type start struct {
		id    int64
		event string
	}
	want := map[start]*stream{}
	for _, s := range streams {
		want[start{s.id, s.event}] = s
	}
	have, first := map[int64]bool{}, map[string]time.Time{}
	var commits []string
	for _, r := range runs {
		at, seen := first[r.SHA]
		if !seen {
			commits = append(commits, r.SHA)
		}
		if have[r.ID] = true; !seen || r.Created.Before(at) {
			first[r.SHA] = r.Created
		}
	}
	type gap struct {
		id  int64
		sha string
		of  *stream
	}
	var gaps []gap
	var mu sync.Mutex
	err := c.each(ctx, (len(commits)+perQuery-1)/perQuery, func(ctx context.Context, i int) error {
		part := commits[i*perQuery : min(len(commits), (i+1)*perQuery)]
		about, err := c.commits(ctx, h.Repo, part)
		if err != nil {
			return ctx.Err()
		}
		mu.Lock()
		defer mu.Unlock()
		for k, sha := range part {
			if about[k].updates(h.DefaultBranch) {
				h.Updates[sha] = true
			}
			for _, r := range about[k].runs {
				if s := want[start{r.Workflow.ID, r.Event}]; s != nil && !have[r.ID] && r.Created.Sub(first[sha]).Abs() <= near {
					have[r.ID] = true
					gaps = append(gaps, gap{r.ID, sha, s})
				}
			}
		}
		return nil
	})
	if err != nil || len(gaps) == 0 {
		return err
	}
	lost := map[string]bool{}
	err = c.each(ctx, len(gaps), func(ctx context.Context, i int) error {
		g, r := gaps[i], &ci.Run{}
		err := c.get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d?exclude_pull_requests=true", h.Repo, g.id), r)
		mu.Lock()
		defer mu.Unlock()
		if err != nil { // better no push than half of one
			lost[g.sha] = true
			return ctx.Err()
		}
		if tidy(r, g.of.path); g.of.takes(r) {
			h.add([]*ci.Run{r})
		}
		return nil
	})
	drop := func(r *ci.Run) bool { return lost[r.SHA] }
	h.Runs, h.Unfinished = slices.DeleteFunc(h.Runs, drop), slices.DeleteFunc(h.Unfinished, drop)
	h.settle()
	return err
}

// commits reads what GitHub knows of each commit.
func (c *Client) commits(ctx context.Context, repo string, commits []string) ([]commit, error) {
	owner, name, _ := strings.Cut(repo, "/")
	vars, args, fields := map[string]any{"owner": owner, "name": name}, "", ""
	for i, sha := range commits {
		k := fmt.Sprintf("c%d", i)
		vars[k] = sha
		args += ", $" + k + ": GitObjectID!"
		fields += " " + k + ": object(oid: $" + k + ") { ...about }"
	}
	query := "query($owner: String!, $name: String!" + args + ") { repository(owner: $owner, name: $name) {" + fields + " } }\n" +
		"fragment about on Commit { messageHeadline parents(first: 2) { nodes { oid checkSuites(first: 1) { totalCount } } } " +
		"checkSuites(first: 100) { nodes { workflowRun { databaseId event createdAt workflow { databaseId } } } } }"
	var answer struct {
		Repository map[string]*struct {
			MessageHeadline string
			Parents         struct{ Nodes []parent }
			CheckSuites     struct {
				Nodes []struct {
					WorkflowRun *started
				}
			}
		}
	}
	if err := c.again(ctx, func() error { return c.GraphQL.DoWithContext(ctx, query, vars, &answer) }); err != nil {
		return nil, err
	}
	out := make([]commit, len(commits))
	for i := range commits {
		if o := answer.Repository[fmt.Sprintf("c%d", i)]; o != nil {
			out[i].headline, out[i].parents = o.MessageHeadline, o.Parents.Nodes
			for _, n := range o.CheckSuites.Nodes {
				if n.WorkflowRun != nil {
					out[i].runs = append(out[i].runs, *n.WorkflowRun)
				}
			}
		}
	}
	return out, nil
}
