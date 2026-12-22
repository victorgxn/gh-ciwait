package github

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/victorgxn/gh-ciwait/internal/ci"
	"github.com/victorgxn/gh-ciwait/internal/workflow"
)

const (
	mostFiles = 100              // of a pull request; what a larger one changes stays unknown
	mostTime  = 25 * time.Second // the report can do without
)

// pull is a pull request of a branch.
type pull struct {
	CreatedAt time.Time
	ClosedAt  time.Time // zero while it is open
	HeadRepo  struct {
		Name string `json:"nameWithOwner"`
	} `json:"headRepository"` // empty once a fork is deleted, and so it is in the runs
	Files struct {
		TotalCount int
		Nodes      []struct{ Path string }
	}
}

// changes returns the files that each commit's pull request changes, as far as GraphQL tells. The names are today's:
// a pull request may have grown since the push.
func (c *Client) changes(ctx context.Context, repo string, runs []*ci.Run) map[string][]string {
	ctx, cancel := context.WithTimeout(ctx, mostTime)
	defer cancel()
	of := map[string][]*ci.Run{} // branch -> one run for each commit
	var branches []string
	seen := map[string]bool{}
	for _, r := range runs {
		if r.Branch == "" || seen[r.SHA] || r.Event == workflow.Dynamic { // GitHub's own scan names no branch
			continue
		}
		seen[r.SHA] = true
		if of[r.Branch] == nil {
			branches = append(branches, r.Branch)
		}
		of[r.Branch] = append(of[r.Branch], r)
	}
	out, mu := map[string][]string{}, sync.Mutex{}
	_ = c.each(ctx, (len(branches)+perQuery-1)/perQuery, func(ctx context.Context, i int) error {
		part := branches[i*perQuery : min(len(branches), (i+1)*perQuery)]
		pulls, err := c.pulls(ctx, repo, part)
		if err != nil {
			return ctx.Err()
		}
		mu.Lock()
		defer mu.Unlock()
		for k, b := range part {
			for _, r := range of[b] {
				at := slices.IndexFunc(pulls[k], func(p pull) bool {
					return strings.EqualFold(p.HeadRepo.Name, r.HeadRepo.FullName) && !p.CreatedAt.After(r.Created.Add(near)) &&
						(p.ClosedAt.IsZero() || p.ClosedAt.After(r.Created.Add(-near)))
				})
				if at < 0 || pulls[k][at].Files.TotalCount > mostFiles {
					continue
				}
				for _, f := range pulls[k][at].Files.Nodes {
					out[r.SHA] = append(out[r.SHA], f.Path)
				}
			}
		}
		return nil
	})
	return out
}

// pulls returns the last pull requests of each branch, newest first.
func (c *Client) pulls(ctx context.Context, repo string, branches []string) ([][]pull, error) {
	owner, name, _ := strings.Cut(repo, "/")
	vars, args, fields := map[string]any{"owner": owner, "name": name}, "", ""
	for i, b := range branches {
		k := fmt.Sprintf("b%d", i)
		vars[k] = b
		args += ", $" + k + ": String!"
		fields += " " + k + ": pullRequests(headRefName: $" + k + ", first: 5, orderBy: {field: CREATED_AT, direction: DESC}) { ...about }"
	}
	query := "query($owner: String!, $name: String!" + args + ") { repository(owner: $owner, name: $name) {" + fields + " } }\n" +
		"fragment about on PullRequestConnection { nodes { createdAt closedAt headRepository { nameWithOwner } files(first: 100) { totalCount nodes { path } } } }"
	var answer struct {
		Repository map[string]struct{ Nodes []pull }
	}
	if err := c.again(ctx, func() error { return c.GraphQL.DoWithContext(ctx, query, vars, &answer) }); err != nil {
		return nil, err
	}
	out := make([][]pull, len(branches))
	for i := range branches {
		out[i] = answer.Repository[fmt.Sprintf("b%d", i)].Nodes
	}
	return out, nil
}
