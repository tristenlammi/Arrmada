package subtitles

import (
	"context"
	"errors"
)

// The "Use local AI" switch (Settings → Subtitles, #155). Off, nothing uses whisper: no
// subtitle is generated or translated, no untagged audio is identified, and a language only
// the AI could make waits (ResultAIOff) until it's switched on again. Installed models stay
// where they are. Embedded extraction and OpenSubtitles carry on.

// keyAIEnabled is the switch. On by default: the AI already needs a model downloaded
// before it does anything.
const keyAIEnabled = "subs_ai_enabled"

// ErrAIOff refuses a redo that asks for the AI while it's switched off.
var ErrAIOff = errors.New("local AI is switched off — turn it on under Settings → Subtitles")

// Service.aiSwitch values; 0 is "not read yet".
const (
	aiSwitchOn  = 1
	aiSwitchOff = 2
)

// AIEnabled reports whether the local AI is switched on (it also needs a model). The
// setting is read once and kept: the library view asks for every file.
func (s *Service) AIEnabled() bool {
	switch s.aiSwitch.Load() {
	case aiSwitchOn:
		return true
	case aiSwitchOff:
		return false
	}
	on := s.settings == nil || s.settings.GetBool(context.Background(), keyAIEnabled, true)
	s.aiSwitch.CompareAndSwap(0, aiSwitchOf(on))
	return on
}

func aiSwitchOf(on bool) int32 {
	if on {
		return aiSwitchOn
	}
	return aiSwitchOff
}

// SetAIEnabled switches the local AI. Off empties the AI backlog and stops the job it is
// working on. Either way, languages waiting on the AI are looked at afresh by the next
// sweep; on also picks the background identification up again.
func (s *Service) SetAIEnabled(ctx context.Context, on bool) error {
	if s.AIEnabled() == on {
		return nil
	}
	if err := s.settings.SetBool(ctx, keyAIEnabled, on); err != nil {
		return err
	}
	s.aiSwitch.Store(aiSwitchOf(on))
	ctx = context.WithoutCancel(ctx)
	if !on {
		s.event("info", "Local AI switched off")
		s.ClearLane(LaneGPU)
		for _, id := range s.runningGPU() {
			_ = s.Cancel(id) // ErrJobNotActive: it finished on its own
		}
	} else {
		s.event("info", "Local AI switched on")
	}
	s.ClearBackoff(ctx, EventModel)
	if on && s.IdentifyAudioOn(ctx) && !s.identifyPending() {
		go s.identifyLibrary(ctx)
	}
	return nil
}

// runningGPU lists the AI jobs being worked on now.
func (s *Service) runningGPU() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	for _, j := range s.jobs {
		if j.lane() == LaneGPU && j.State == StateRunning {
			ids = append(ids, j.ID)
		}
	}
	return ids
}

// aiOff is the aiRunner while the switch is off: it can do nothing.
type aiOff struct{}

func (aiOff) available() bool  { return false }
func (aiOff) canRun(bool) bool { return false }
func (aiOff) Backend() string  { return "" }
func (aiOff) Device() string   { return "" }
func (aiOff) generate(context.Context, string, string, string, string, string, bool, int, func(int)) error {
	return ErrAIOff
}
