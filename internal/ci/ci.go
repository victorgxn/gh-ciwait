// Package ci holds the parts of GitHub's Actions answers that the analysis reads.
package ci

import "time"

// Step is one step of a job, as GitHub's jobs API lists it.
type Step struct {
	Name       string    `json:"name"`
	Conclusion string    `json:"conclusion,omitempty"`
	Start      time.Time `json:"started_at,omitzero"`
	End        time.Time `json:"completed_at,omitzero"`
}

// Ran reports whether the step did any work.
func (s Step) Ran() bool {
	return s.Conclusion != "skipped" && s.Conclusion != "" && !s.Start.IsZero() && !s.End.Before(s.Start)
}

// Seconds is how long the step took. GitHub keeps whole seconds.
func (s Step) Seconds() float64 { return s.End.Sub(s.Start).Seconds() }

// Job is one job of one attempt of a run.
type Job struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Attempt    int       `json:"run_attempt"`
	Conclusion string    `json:"conclusion,omitempty"`
	Created    time.Time `json:"created_at,omitzero"`
	Start      time.Time `json:"started_at,omitzero"`
	End        time.Time `json:"completed_at,omitzero"`
	Labels     []string  `json:"labels,omitempty"`
	Runner     string    `json:"runner_name,omitempty"`
	Steps      []Step    `json:"steps,omitempty"`
}

// Ran reports whether the job got a machine. A job cancelled in the queue has times too, but no runner.
func (j Job) Ran() bool {
	if j.Conclusion == "" || j.Conclusion == "skipped" || j.Start.IsZero() || j.End.Before(j.Start) || j.Created.IsZero() {
		return false
	}
	if j.Runner == "" && len(j.Steps) == 0 && (j.Conclusion == "cancelled" || len(j.Labels) == 0) {
		return false // GitHub settled it without a machine
	}
	return true
}

// Seconds is how long the job held its machine.
func (j Job) Seconds() float64 { return j.End.Sub(j.Start).Seconds() }

// OK reports whether the job lets a pull request merge.
func (j Job) OK() bool {
	return j.Conclusion == "success" || j.Conclusion == "skipped" || j.Conclusion == "neutral"
}

// Failed reports whether the job ended red by itself. A cancelled job didn't.
func (j Job) Failed() bool {
	return j.Conclusion == "failure" || j.Conclusion == "timed_out" || j.Conclusion == "startup_failure"
}

// Run is one workflow run. Jobs holds every attempt's jobs, and is only complete when Read is true.
type Run struct {
	ID         int64     `json:"id"`
	WorkflowID int64     `json:"workflow_id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Attempt    int       `json:"run_attempt"`
	Created    time.Time `json:"created_at"`
	Updated    time.Time `json:"updated_at"`
	SHA        string    `json:"head_sha"`
	Branch     string    `json:"head_branch"`
	Actor      struct {
		Login string `json:"login"`
	} `json:"actor"`
	HeadRepo struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`

	Jobs []Job `json:"-"`
	Read bool  `json:"-"`
}

// Done reports whether the run has finished.
func (r *Run) Done() bool { return r.Status == "completed" }

// First returns the jobs of the run's first attempt, the one that starts when someone pushes.
func (r *Run) First() []Job {
	var out []Job
	for _, j := range r.Jobs {
		if j.Attempt <= 1 {
			out = append(out, j)
		}
	}
	return out
}
