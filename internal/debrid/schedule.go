package debrid

import (
	"context"
	"time"

	"github.com/tristenlammi/arrmada/internal/scheduler"
)

// TaskScheduler is the part of the scheduler the sweep task needs (scheduler.Scheduler).
type TaskScheduler interface {
	Register(name string, every time.Duration, runAtStart bool, fn scheduler.TaskFunc, opts ...scheduler.Option)
	Unregister(name string) bool
}

// SweepTask is the cache sweep's task name.
const SweepTask = "debrid-cache-sweep"

// AttachScheduler hands the service the scheduler and registers the sweep task if the
// switch is already On or Paused. From then on the task follows the switch: registered
// when it goes On or Paused, unregistered when it goes Off, so an install with debrid Off
// (never used, or turned off again) has no such task on the Tasks page or anywhere else.
func (s *Service) AttachScheduler(ctx context.Context, sch TaskScheduler) {
	s.taskMu.Lock()
	s.sched = sch
	s.taskMu.Unlock()
	s.syncTask(ctx)
}

// syncTask makes the task's registration match the switch.
func (s *Service) syncTask(ctx context.Context) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if s.sched == nil {
		return
	}
	switch active := s.Active(ctx); {
	case active && !s.registered:
		// Runs at once (the first check after turning on); after that, an hourly tick
		// sweeps when the last sweep is a day old.
		s.sched.Register(SweepTask, time.Hour, true, s.SweepIfDue,
			scheduler.Label("Check the library against TorBox"),
			scheduler.Description("Once a day, asks TorBox which of the torrents your films and episodes came from it has cached, and marks the files it holds exactly. Run now checks at once. Information only: it never downloads, links or deletes anything. Only listed while TorBox is on or paused."))
		s.registered = true
	case !active && s.registered:
		s.sched.Unregister(SweepTask)
		s.registered = false
	}
}
