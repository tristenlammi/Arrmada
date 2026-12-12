package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/jobs"
)

// JobRunner is the job runner as the HTTP layer uses it — an interface so handler tests
// can inject a fake that records what was submitted.
type JobRunner interface {
	Submit(ctx context.Context, spec jobs.Spec) (id int64, existing bool, err error)
	Get(ctx context.Context, id int64) (jobs.Job, error)
	List(ctx context.Context, f jobs.Filter) ([]jobs.Job, error)
	Cancel(ctx context.Context, id int64) error
}

// namedJob is a job as the list and the single-job read send it: the row, plus what the
// work is in words and the title it's for, linked (the sidebar's running-jobs list shows
// these without a read per title). Fields are only ever added to this shape.
type namedJob struct {
	jobs.Job
	Label     string `json:"label"`                // the kind in words (jobKindLabel)
	Title     string `json:"title,omitempty"`      // the movie, show, book or album it's for
	TitlePath string `json:"title_path,omitempty"` // that title's page, "" when there's none
}

func nameJob(ctx context.Context, n *jobNamer, j jobs.Job) namedJob {
	out := namedJob{Job: j, Label: jobKindLabel(j.Kind)}
	out.Title, out.TitlePath = n.target(ctx, j.Kind, j.Target)
	return out
}

// runningTask is a scheduled task running now (not a Run now: that is a job of its own).
type runningTask struct {
	Name      string     `json:"name"`
	Label     string     `json:"label"`
	StartedAt *time.Time `json:"started_at"`
}

// runningTasks lists the scheduled tasks running right now that are announced on the bus
// (task.started): visible ones a minute or more apart. Read from the scheduler's memory.
func (a *api) runningTasks() []runningTask {
	out := []runningTask{}
	if a.deps.Scheduler == nil {
		return out
	}
	for _, st := range a.deps.Scheduler.Snapshot() {
		if !st.Running || st.Hidden || st.JobID != 0 || st.IntervalSeconds < 60 {
			continue
		}
		out = append(out, runningTask{Name: st.Name, Label: st.Label, StartedAt: st.LastStart})
	}
	return out
}

// handleListJobs lists recent background jobs, newest first: ?kind, ?target, ?status (one,
// or several comma-separated: "queued,running"), ?limit (default 50, at most 500). Each
// row carries its kind in words and its title (namedJob). ?tasks=1 adds the scheduled
// tasks running now, as "tasks".
func (a *api) handleListJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	withTasks := q.Get("tasks") == "1"
	if a.deps.Jobs == nil {
		out := map[string]any{"jobs": []namedJob{}}
		if withTasks {
			out["tasks"] = a.runningTasks()
		}
		a.writeJSON(w, http.StatusOK, out)
		return
	}
	f := jobs.Filter{Kind: q.Get("kind"), Target: q.Get("target")}
	if st := q.Get("status"); strings.Contains(st, ",") {
		for _, one := range strings.Split(st, ",") {
			if one = strings.TrimSpace(one); one != "" {
				f.Statuses = append(f.Statuses, one)
			}
		}
	} else {
		f.Status = st
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			a.writeError(w, http.StatusBadRequest, "limit must be a positive number")
			return
		}
		f.Limit = n
	}
	list, err := a.deps.Jobs.List(r.Context(), f)
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not list jobs")
		return
	}
	names := newJobNamer(a)
	rows := make([]namedJob, 0, len(list))
	for _, j := range list {
		rows = append(rows, nameJob(r.Context(), names, j))
	}
	out := map[string]any{"jobs": rows}
	if withTasks {
		out["tasks"] = a.runningTasks()
	}
	a.writeJSON(w, http.StatusOK, out)
}

// handleGetJob is one job: status, progress, message, result and timings, named as the
// list names it. Buttons follow
// the work they started through here (or job.updated on the websocket).
func (a *api) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	if a.deps.Jobs == nil {
		a.writeError(w, http.StatusNotFound, "job not found")
		return
	}
	j, err := a.deps.Jobs.Get(r.Context(), id)
	if errors.Is(err, jobs.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load the job")
		return
	}
	a.writeJSON(w, http.StatusOK, nameJob(r.Context(), newJobNamer(a), j))
}

// handleCancelJob stops a queued or running job. 409 when it has already finished.
func (a *api) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	if a.deps.Jobs == nil {
		a.writeError(w, http.StatusNotFound, "job not found")
		return
	}
	switch err := a.deps.Jobs.Cancel(r.Context(), id); {
	case errors.Is(err, jobs.ErrNotFound):
		a.writeError(w, http.StatusNotFound, "job not found")
	case errors.Is(err, jobs.ErrFinished):
		a.writeError(w, http.StatusConflict, "that job has already finished")
	case err != nil:
		a.writeError(w, http.StatusInternalServerError, "could not cancel the job")
	default:
		a.writeJSON(w, http.StatusAccepted, map[string]any{"status": "cancelling", "job_id": id})
	}
}
