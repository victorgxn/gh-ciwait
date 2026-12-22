// Package github reads a repository's Actions history: GET requests and GraphQL queries, never a write.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// REST and GraphQL are what is used of go-gh's clients.
type REST interface {
	RequestWithContext(ctx context.Context, method, path string, body io.Reader) (*http.Response, error)
}
type GraphQL interface {
	DoWithContext(ctx context.Context, query string, variables map[string]any, response any) error
}

// Client sends the requests, a few at a time, and slows down when GitHub asks.
type Client struct {
	REST    REST
	GraphQL GraphQL
	Workers int
	Log     func(string)     // told about waits; may be nil
	Now     func() time.Time // nil for the real time

	sent  atomic.Int64
	mu    sync.Mutex
	pause time.Time // no request before this
	hour  allowance
	sleep func(context.Context, time.Duration) error
}

// New returns a client that signs in the way gh does.
func New(host string, workers int) (*Client, error) {
	opts := api.ClientOptions{Host: host, Timeout: 60 * time.Second}
	rest, err := api.NewRESTClient(opts)
	if err != nil {
		return nil, fmt.Errorf("not signed in to GitHub: run `gh auth login` (%w)", err)
	}
	gql, err := api.NewGraphQLClient(opts)
	if err != nil {
		return nil, err
	}
	return &Client{REST: rest, GraphQL: gql, Workers: workers}, nil
}

// Requests is how many requests were sent.
func (c *Client) Requests() int { return int(c.sent.Load()) }

const (
	tries       = 5
	longestWait = 5 * time.Minute
)

// allowance is what GitHub lets the account ask for in an hour. It comes from the headers of every answer: the
// rate_limit endpoint has been seen to report thousands left when none were.
type allowance struct {
	limit, left int
	reset       time.Time
}

// spare is how many requests can still be sent while leaving a tenth of the hour's to the account's other tools.
func (a allowance) spare() int { return a.left - a.limit/10 }

// LimitError says that GitHub's hourly allowance is used up, or nearly.
type LimitError struct {
	Left  int
	Reset time.Time
}

func (e *LimitError) Error() string {
	why := "GitHub's hourly request limit is used up"
	if e.Left > 0 {
		why = fmt.Sprintf("GitHub allows %d more requests this hour, and your other tools may need them", e.Left)
	}
	return why + ". It resets at " + e.Reset.Local().Format("15:04") + "."
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.again(ctx, func() error {
		resp, err := c.REST.RequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		c.count(resp.Header)
		return json.NewDecoder(resp.Body).Decode(out)
	})
}

func (c *Client) count(h http.Header) {
	limit, e1 := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	left, e2 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, e3 := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil {
		return // an Enterprise Server without limits
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if at := time.Unix(reset, 0); at.After(c.hour.reset) || left < c.hour.left { // answers arrive out of order
		c.hour = allowance{limit, left, at}
	}
}

// again sends a request, and sends it again after a refusal or a fault that time can cure.
func (c *Client) again(ctx context.Context, send func() error) error {
	for try := 0; ; try++ {
		if err := c.turn(ctx); err != nil {
			return err
		}
		c.sent.Add(1)
		err := send()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wait, all, retry := c.delay(err, try)
		if !retry || try == tries-1 {
			return err
		}
		if wait > longestWait {
			return &LimitError{Reset: c.clock().Add(wait)}
		}
		if all { // a limit is for the account, so every worker waits
			c.mu.Lock()
			until := c.clock().Add(wait)
			if until.After(c.pause) {
				c.pause = until
				if c.Log != nil {
					c.Log(fmt.Sprintf("GitHub asked to slow down: waiting %s", wait.Round(time.Second)))
				}
			}
			c.mu.Unlock()
			continue
		}
		if err := c.nap(ctx, wait); err != nil {
			return err
		}
	}
}

// refusal is why GitHub said no, in its words. An organization with single sign-on also says where to allow the token.
func refusal(err error) string {
	var h *api.HTTPError
	if !errors.As(err, &h) {
		return err.Error()
	}
	if _, at, ok := strings.Cut(h.Headers.Get("X-GitHub-SSO"), "url="); ok {
		return h.Message + " Allow it in your browser: " + at
	}
	return h.Message
}

// delay says how long to wait after err, whether every request must, and whether trying again can help.
func (c *Client) delay(err error, try int) (wait time.Duration, all, retry bool) {
	backoff := time.Second<<try + time.Duration(rand.Int64N(int64(500*time.Millisecond)))
	var h *api.HTTPError
	if !errors.As(err, &h) {
		var g *api.GraphQLError
		return backoff, false, !errors.As(err, &g) // a broken connection, or an answer cut short
	}
	switch {
	case h.StatusCode == 429 || h.StatusCode == 403:
		if s, e := strconv.Atoi(h.Headers.Get("Retry-After")); e == nil {
			return time.Duration(s) * time.Second, true, true
		}
		if h.Headers.Get("X-RateLimit-Remaining") == "0" {
			if at, e := strconv.ParseInt(h.Headers.Get("X-RateLimit-Reset"), 10, 64); e == nil {
				return max(time.Second, time.Unix(at, 0).Sub(c.clock())+time.Second), true, true
			}
		}
		if h.StatusCode == 429 || strings.Contains(strings.ToLower(h.Message), "rate limit") {
			return time.Minute << try, true, true // GitHub's advice when it names no time
		}
		return 0, false, false
	case h.StatusCode >= 500:
		return backoff, false, true
	}
	return 0, false, false
}

func (c *Client) turn(ctx context.Context) error {
	for {
		c.mu.Lock()
		left, hour := c.pause.Sub(c.clock()), c.hour
		c.mu.Unlock()
		if hour.limit > 0 && hour.spare() <= 0 && hour.reset.After(c.clock()) {
			return &LimitError{hour.left, hour.reset}
		}
		if left <= 0 {
			return ctx.Err()
		}
		if err := c.nap(ctx, left); err != nil {
			return err
		}
	}
}

func (c *Client) clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) nap(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// each runs do for 0..n-1, Workers at a time, and stops at the first error.
func (c *Client) each(ctx context.Context, n int, do func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next, wg := atomic.Int64{}, sync.WaitGroup{}
	for range min(max(1, c.Workers), n) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if err := do(ctx, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

// all runs different requests at the same time, each to its end, and returns their errors in order.
func (c *Client) all(ctx context.Context, do ...func(context.Context) error) []error {
	errs, wg := make([]error, len(do)), sync.WaitGroup{}
	for i, f := range do {
		wg.Go(func() { errs[i] = f(ctx) })
	}
	wg.Wait()
	return errs
}

// status returns the HTTP status err carries, or 0.
func status(err error) int {
	var h *api.HTTPError
	if errors.As(err, &h) {
		return h.StatusCode
	}
	return 0
}
