package github

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/victorgxn/gh-ciwait/internal/ci"
)

// Cache keeps the jobs of finished runs, which never change, so only new runs are fetched next time. It also keeps what
// ran for older commits. Each entry is written as soon as it arrives: stopping a fetch loses nothing.
type Cache struct {
	mu   sync.Mutex
	file *os.File
	have map[key][]ci.Job
	ran  map[string][]ci.Run // by commit
}

type key struct {
	Run     int64 `json:"run"`
	Attempt int   `json:"attempt"`
}

type entry struct {
	key
	Jobs []ci.Job `json:"jobs"`
}

type ran struct {
	SHA  string   `json:"sha"`
	Runs []ci.Run `json:"runs"`
}

const (
	cacheName = "jobs-v1.jsonl"
	cacheMost = 6000 // runs; past this, the oldest half goes
)

// CacheDir is where the caches of every repository live: under XDG_CACHE_HOME when it is set, on every system.
func CacheDir() (string, error) {
	base := os.Getenv("XDG_CACHE_HOME")
	if base == "" {
		var err error
		if base, err = os.UserCacheDir(); err != nil {
			return "", err
		}
	}
	return filepath.Join(base, "gh-ciwait"), nil
}

// Caches lists the files kept under dir and how many bytes they take.
func Caches(dir string) (files []string, size int64, err error) {
	err = fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		switch depth := strings.Count(p, "/"); {
		case errors.Is(err, fs.ErrNotExist): // no cache yet, or another run just deleted this
			return nil
		case err != nil:
			return err
		case d.IsDir() && depth >= 2:
			return fs.SkipDir
		case !d.Type().IsRegular() || depth != 2:
			return nil
		}
		for _, name := range []string{"jobs-v*.jsonl", "shrink-*"} {
			if ours, _ := path.Match(name, d.Name()); ours {
				i, err := d.Info()
				if err != nil {
					return err
				}
				files, size = append(files, filepath.Join(dir, filepath.FromSlash(p))), size+i.Size()
			}
		}
		return nil
	})
	return
}

// ClearCaches deletes those files and the folders that this leaves empty. Anything else in them stays.
func ClearCaches(dir string) error {
	files, _, err := Caches(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(f)) // these fail when something is left
		_ = os.Remove(filepath.Dir(filepath.Dir(f)))
	}
	_ = os.Remove(dir)
	return nil
}

// OpenCache opens a repository's cache under dir, creating it if needed. Lines cut short by a crash are skipped.
func OpenCache(dir, host, repo string) (*Cache, error) {
	folder := filepath.Join(dir, strings.ReplaceAll(host, ":", "_"), strings.ReplaceAll(strings.ToLower(repo), "/", "__"))
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	name := filepath.Join(folder, cacheName)
	c, torn := &Cache{have: map[key][]ci.Job{}, ran: map[string][]ci.Run{}}, false
	if f, err := os.Open(name); err == nil {
		r := bufio.NewReaderSize(f, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			var e struct {
				entry
				ran
			}
			if err == nil && json.Unmarshal(line, &e) == nil {
				if e.Run != 0 {
					c.have[e.key] = e.Jobs
				} else if e.SHA != "" {
					c.ran[e.SHA] = e.Runs
				}
			}
			if err != nil {
				if err != io.EOF {
					_ = f.Close()
					return nil, err
				}
				torn = len(line) > 0
				break
			}
		}
		_ = f.Close()
	}
	if len(c.have) > cacheMost {
		if err := c.shrink(name); err != nil {
			return nil, err
		}
		torn = false
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	c.file = f
	if torn { // start on a fresh line, so the next run isn't lost with the one cut short
		if _, err := f.WriteString("\n"); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return c, nil
}

// shrink leaves the newer half of the jobs, and lets go of the rest: that is quickly read again.
func (c *Cache) shrink(name string) error {
	clear(c.ran)
	keys := make([]key, 0, len(c.have))
	for k := range c.have {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int { return int(max(-1, min(1, b.Run-a.Run))) })
	tmp, err := os.CreateTemp(filepath.Dir(name), "shrink-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	w := json.NewEncoder(tmp)
	for i, k := range keys {
		if i >= cacheMost/2 {
			delete(c.have, k)
			continue
		}
		if err := w.Encode(entry{k, c.have[k]}); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}

func (c *Cache) get(r *ci.Run) ([]ci.Job, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	j, ok := c.have[key{r.ID, r.Attempt}]
	return j, ok
}

func (c *Cache) put(r *ci.Run, jobs []ci.Job) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := key{r.ID, r.Attempt}
	c.have[k] = jobs
	return c.write(entry{k, jobs})
}

// of returns what ran for a commit, if it was kept.
func (c *Cache) of(sha string) (out []*ci.Run) {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.ran[sha] {
		out = append(out, &r)
	}
	return
}

func (c *Cache) keep(sha string, runs []*ci.Run) error {
	if c == nil {
		return nil
	}
	e := ran{SHA: sha}
	for _, r := range runs {
		e.Runs = append(e.Runs, *r)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ran[sha] = e.Runs
	return c.write(e)
}

func (c *Cache) write(e any) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := c.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("saving to the cache: %w (use --no-cache to go without)", err)
	}
	return nil
}

// Close closes the cache's file.
func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	return c.file.Close()
}
