// Package githubtest is a small GitHub for tests: it answers the program's requests from a list of runs, through
// go-gh's own client.
package githubtest

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// Epoch is minute 0 of every run.
var Epoch = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type Run struct {
	Workflow           int // 1 is CI, 2 is Labels, 3 is Nightly, 4 is GitHub's own CodeQL scan, which has no file
	Minute, Took       int // when it was created, and how many seconds it took
	Event, SHA, Branch string
	Status, Conclusion string // completed and success, unless set
	Attempt            int
}

// Server is the repository acme/shop.
type Server struct {
	Files   map[string]string   // under .github/workflows; CI, Labels and Nightly unless set
	Runs    []Run               // the id is the index + 1
	Rules   string              // JSON of the default branch's rules
	Classic string              // JSON strings: the checks its classic protection requires
	Pulls   map[int]string      // JSON of pull requests
	Jobs    int                 // of each run, 130 unless set: more than a page
	Names   map[int]string      // by workflow, what its jobs are called; "test (0)", "test (1)" and so on unless set
	Left    int                 // of an hourly allowance of 5000, before the first request; 0 for no allowance at all
	NoGraph bool                // GraphQL's own allowance is used up
	Skips   func(Run) bool      // what listings leave out, though GitHub has it
	Changes map[string][]string // by branch, the files that its pull request changes
	Merges  map[string]string   // by commit, the headline of one that merges a branch into one that was pushed before

	// Fail may refuse a request; n counts them from 1.
	Fail func(n int, path string) (status int, header map[string]string)

	mu    sync.Mutex
	asked []string
}

func (f *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked = append(f.asked, r.URL.Path+"?"+r.URL.RawQuery)
	refuse, header := 0, map[string]string(nil)
	if f.Fail != nil {
		refuse, header = f.Fail(len(f.asked), r.URL.Path)
	}
	n := len(f.asked)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.Left > 0 {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(max(0, f.Left-n)))
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
	}
	if refuse != 0 {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(refuse)
		fmt.Fprint(w, `{"message":"no"}`)
		return
	}
	p, q := strings.TrimPrefix(r.URL.Path, "/repos/acme/shop"), r.URL.Query()
	switch {
	case r.URL.Path == "/graphql" && f.NoGraph:
		fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit already exceeded for user ID 1."}]}`)
	case p == "/contents/.github/workflows" && len(f.Files) > 0:
		var all []map[string]string
		for name := range f.Files {
			all = append(all, map[string]string{"name": name, "path": ".github/workflows/" + name, "type": "file"})
		}
		f.json(w, all)
	case strings.HasPrefix(p, "/contents/.github/workflows/") && f.Files[path.Base(p)] != "":
		f.json(w, map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(f.Files[path.Base(p)]))})
	case r.URL.Path == "/graphql":
		var ask struct{ Variables map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&ask); err != nil {
			panic(err)
		}
		if _, ok := ask.Variables["c0"]; ok {
			f.json(w, map[string]any{"data": map[string]any{"repository": f.suites(ask.Variables)}})
			return
		}
		if _, ok := ask.Variables["b0"]; ok {
			f.json(w, map[string]any{"data": map[string]any{"repository": f.pulls(ask.Variables)}})
			return
		}
		type blob struct {
			Text string `json:"text"`
		}
		type item struct {
			Name   string `json:"name"`
			Object blob   `json:"object"`
		}
		var items []item
		for name, text := range f.Files {
			items = append(items, item{name, blob{text}})
		}
		f.json(w, map[string]any{"data": map[string]any{"repository": map[string]any{"object": map[string]any{"entries": items}}}})
	case p == "":
		fmt.Fprint(w, `{"full_name":"acme/shop","default_branch":"main","private":true,"html_url":"https://github.com/acme/shop"}`)
	case p == "/actions/workflows":
		var all []map[string]any
		for i, name := range []string{"CI", "Labels", "Nightly", "CodeQL"} {
			if i < 3 || slices.ContainsFunc(f.Runs, func(r Run) bool { return r.Workflow == 4 }) {
				all = append(all, map[string]any{"id": i + 1, "name": name, "path": paths[i]})
			}
		}
		f.json(w, map[string]any{"workflows": all})
	case strings.HasPrefix(p, "/rules/"):
		fmt.Fprint(w, "["+f.Rules+"]")
	case strings.HasPrefix(p, "/branches/"):
		fmt.Fprintf(w, `{"protection":{"required_status_checks":{"contexts":[%s]}}}`, f.Classic)
	case p == "/actions/runs", regexp.MustCompile(`^/actions/workflows/\d+/runs$`).MatchString(p):
		wf := 0
		if p != "/actions/runs" {
			wf, _ = strconv.Atoi(strings.Split(p, "/")[3])
		}
		page, _ := strconv.Atoi(cmp.Or(q.Get("page"), "1"))
		from, to := window(q.Get("created"))
		var all []map[string]any
		for i, x := range f.Runs {
			at := Epoch.Add(time.Duration(x.Minute) * time.Minute)
			if wf != 0 && (x.Workflow != wf || x.Event != q.Get("event")) || wf == 0 && x.SHA != q.Get("head_sha") || at.Before(from) || at.After(to) || f.Skips != nil && f.Skips(x) {
				continue
			}
			all = append(all, f.run(i))
		}
		slices.Reverse(all) // newest first
		total := len(all)
		if q.Get("per_page") == "1" {
			total *= 2 // the week holds twice the runs of the window
		}
		all = all[min(len(all), (page-1)*100):min(len(all), page*100)]
		f.json(w, map[string]any{"total_count": total, "workflow_runs": all})
	case strings.HasPrefix(p, "/actions/runs/") && !strings.HasSuffix(p, "/jobs"):
		f.json(w, f.run(number(p)-1))
	case strings.HasSuffix(p, "/jobs"):
		id, _ := strconv.Atoi(strings.Split(p, "/")[3])
		x := f.Runs[id-1]
		at := Epoch.Add(time.Duration(x.Minute) * time.Minute)
		page, _ := strconv.Atoi(q.Get("page"))
		total := cmp.Or(f.Jobs, 130)
		var jobs []map[string]any
		for i := (page - 1) * 100; i < min(page*100, total); i++ {
			jobs = append(jobs, map[string]any{"id": id*1000 + i, "name": cmp.Or(f.Names[x.Workflow], fmt.Sprintf("test (%d)", i)), "run_attempt": 1, "conclusion": cmp.Or(x.Conclusion, "success"),
				"created_at": at, "started_at": at.Add(time.Second), "completed_at": at.Add(time.Duration(x.Took) * time.Second), "steps": nil, "labels": []string{"ubuntu-latest"}, "runner_name": "GitHub Actions 1"})
		}
		f.json(w, map[string]any{"total_count": total, "jobs": jobs})
	case strings.HasPrefix(p, "/pulls/") && f.Pulls[number(p)] != "":
		fmt.Fprint(w, f.Pulls[number(p)])
	default:
		w.WriteHeader(404)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}
}

// run is what GitHub says about one.
func (f *Server) run(i int) map[string]any {
	x := f.Runs[i]
	at := Epoch.Add(time.Duration(x.Minute) * time.Minute)
	return map[string]any{"id": i + 1, "workflow_id": x.Workflow, "event": x.Event, "status": cmp.Or(x.Status, "completed"), "conclusion": cmp.Or(x.Conclusion, "success"),
		"run_attempt": max(1, x.Attempt), "created_at": at, "updated_at": at.Add(time.Duration(x.Took) * time.Second), "head_sha": x.SHA,
		"head_branch": x.Branch, "path": paths[x.Workflow-1] + []string{"@refs/pull/1/merge", ""}[min(1, x.Workflow-1)], // some answers add the ref
		"head_repository": map[string]string{"full_name": "acme/shop"}}
}

// suites is what GraphQL knows about commits: every run of each, and the checks of other apps.
func (f *Server) suites(commits map[string]string) map[string]any {
	out := map[string]any{}
	for k, sha := range commits {
		if !strings.HasPrefix(k, "c") {
			continue
		}
		nodes := []map[string]any{{"workflowRun": nil}}
		for i, x := range f.Runs {
			if x.SHA == sha {
				nodes = append(nodes, map[string]any{"workflowRun": map[string]any{"databaseId": i + 1, "event": x.Event,
					"createdAt": Epoch.Add(time.Duration(x.Minute) * time.Minute), "workflow": map[string]any{"databaseId": x.Workflow}}})
			}
		}
		one := map[string]any{"checkSuites": map[string]any{"nodes": nodes}, "messageHeadline": "Fix it", "parents": map[string]any{"nodes": []any{}}}
		if m := f.Merges[sha]; m != "" {
			pushed := map[string]any{"oid": "before", "checkSuites": map[string]int{"totalCount": 3}}
			one["messageHeadline"], one["parents"] = m, map[string]any{"nodes": []any{pushed, pushed}}
		}
		if out[k] = one; len(nodes) == 1 {
			out[k] = nil
		}
	}
	return out
}

// pulls is what GraphQL knows about branches: the pull request of each, and an older one that is closed.
func (f *Server) pulls(branches map[string]string) map[string]any {
	out := map[string]any{}
	for k, b := range branches {
		if !strings.HasPrefix(k, "b") {
			continue
		}
		one := func(from time.Time, closed any, files []string) map[string]any {
			nodes := []map[string]string{}
			for _, p := range files[:min(100, len(files))] {
				nodes = append(nodes, map[string]string{"path": p})
			}
			return map[string]any{"createdAt": from, "closedAt": closed, "headRepository": map[string]string{"nameWithOwner": "acme/shop"}, "files": map[string]any{"totalCount": len(files), "nodes": nodes}}
		}
		nodes := []any{}
		if files := f.Changes[b]; files != nil {
			nodes = append(nodes, one(Epoch, nil, files), one(Epoch.Add(-time.Hour), Epoch.Add(-time.Minute*30), []string{"old.go"}))
		}
		out[k] = map[string]any{"nodes": nodes}
	}
	return out
}

var paths = []string{".github/workflows/ci.yml", ".github/workflows/labels.yml", ".github/workflows/nightly.yml", "dynamic/github-code-scanning/codeql"}

// window reads GitHub's `created` filter: a range, or one end of it.
func window(s string) (from, to time.Time) {
	parse := func(s string) time.Time {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			panic("a filter that GitHub wouldn't take: " + s)
		}
		return t
	}
	to = Epoch.AddDate(1, 0, 0)
	if a, b, ok := strings.Cut(s, ".."); ok {
		return parse(a), parse(b)
	}
	if after, ok := strings.CutPrefix(s, ">="); ok {
		return parse(after), to
	}
	if before, ok := strings.CutPrefix(s, "<="); ok {
		return from, parse(before)
	}
	if s != "" {
		panic("a filter that GitHub wouldn't take: " + s)
	}
	return
}

func (f *Server) json(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v) // the client hangs up when another request failed
}

func (f *Server) Count(part string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.asked {
		if strings.Contains(a, part) {
			n++
		}
	}
	return
}

func number(p string) int {
	n, _ := strconv.Atoi(p[strings.LastIndex(p, "/")+1:])
	return n
}

// Requests is how many arrived.
func (f *Server) Requests() int { return f.Count("") }

type to struct{ host string }

func (t to) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", t.host
	return http.DefaultTransport.RoundTrip(r)
}

const (
	CI      = "name: CI\non: {pull_request: , push: {branches: [main, 'feat/*']}}\njobs:\n  test:\n    strategy: {matrix: {n: [1]}}\n    runs-on: ubuntu-latest\n    steps: [{run: make test}]\n"
	Labels  = "name: Labels\non: {pull_request_target: {types: [opened, synchronize, labeled]}}\njobs:\n  label:\n    runs-on: ubuntu-latest\n    steps: [{run: ./label}]\n"
	Nightly = "on: {schedule: [{cron: '0 3 * * *'}]}\njobs:\n  x:\n    runs-on: ubuntu-latest\n    steps: [{run: make}]\n"
)

// Start serves until the test ends and returns clients for it.
func (f *Server) Start(t testing.TB) (*api.RESTClient, *api.GraphQLClient) {
	t.Helper()
	if f.Files == nil {
		f.Files = map[string]string{"ci.yml": CI, "labels.yml": Labels, "nightly.yml": Nightly, "notes.txt": "x", "broken.yml": "jobs: ["}
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	opts := api.ClientOptions{Host: "github.com", AuthToken: "none", Transport: to{u.Host}}
	rest, err := api.NewRESTClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	gql, err := api.NewGraphQLClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	return rest, gql
}

// Every makes n pushes, that many minutes apart: a CI run each, and extra label runs that fill the label listing
// faster.
func Every(minutes, n, labelRuns int) (out []Run) {
	for i := range n {
		sha := fmt.Sprintf("sha%03d", i)
		out = append(out, Run{Workflow: 1, Minute: i * minutes, Took: 300, Event: "pull_request", SHA: sha, Branch: "fix/a"})
		for range labelRuns {
			out = append(out, Run{Workflow: 2, Minute: i * minutes, Took: 5, Event: "pull_request_target", SHA: sha, Branch: "fix/a"})
		}
	}
	return
}
