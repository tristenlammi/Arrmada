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
	func() {
		s.taskMu.Lock()
		defer s.taskMu.Unlock()
		s.sched = sch
	}()
	s.syncTask(ctx)
}

// syncTask makes the tasks' registration, and the serving paths (serve.go), match the
// switch.
func (s *Service) syncTask(ctx context.Context) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	s.syncServing(ctx)
	s.syncRepointTask(ctx)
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

// AttachServing hands the service the scheduler for the repoint sweep (Phase 2), which,
// like the cache sweep, exists only while the switch is On or Paused.
func (s *Service) AttachServing(ctx context.Context, sch TaskScheduler) {
	func() {
		s.taskMu.Lock()
		defer s.taskMu.Unlock()
		s.serveSched = sch
	}()
	s.syncTask(ctx)
	// A Delete (Locally) the last run was in the middle of: its local file goes back now,
	// not five minutes from now. Off, nothing is read.
	s.RecoverOffloads(ctx)
	// Turning off, when a restart interrupted it, carries on.
	if s.TurningOff(ctx) {
		s.continueSoon()
	}
}

// syncRepointTask makes the repoint task's registration match the switch. The caller
// holds taskMu.
func (s *Service) syncRepointTask(ctx context.Context) {
	if s.serveSched == nil {
		return
	}
	switch active := s.Active(ctx); {
	case active && !s.repointRegistered:
		s.registerKeeper()
		s.syncEquivTask(true)
		// Every 5 minutes, links on Arrmada's mount move to TorBox's own once its WebDAV
		// lists them, so playback stops depending on Arrmada.
		s.serveSched.Register(RepointTask, 5*time.Minute, false, s.RepointIfActive,
			scheduler.Label("Move TorBox links to TorBox's own mount"),
			scheduler.Description("Every 5 minutes, points each film or episode served from TorBox at TorBox's own WebDAV mount once it lists the file with the right size, so it keeps playing while Arrmada is down. Only moves links; never touches a local file. Only listed while TorBox is on or paused."))
		s.repointRegistered = true
	case !active && s.repointRegistered:
		s.serveSched.Unregister(RepointTask)
		s.repointRegistered = false
		if s.keeperRegistered {
			s.serveSched.Unregister(KeeperTask)
			s.keeperRegistered = false
		}
		s.syncEquivTask(false)
	}
}

// registerKeeper puts the keeper on the serving scheduler (the caller holds taskMu): hourly
// and at start, only while On or Paused.
func (s *Service) registerKeeper() {
	if s.keeperRegistered {
		return
	}
	s.serveSched.Register(KeeperTask, time.Hour, true, s.KeepIfActive,
		scheduler.Label("Keep TorBox's items in the account"),
		scheduler.Description("Every hour, checks that the TorBox items your films and episodes play from are still in the account (TorBox removes items nobody has read for 30 days), and adds back any that went. One it can't add back is listed on the Debrid card and its titles are searched for again. Never touches a local file. Only listed while TorBox is on or paused."))
	s.keeperRegistered = true
}
