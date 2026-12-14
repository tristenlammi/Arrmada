// Package toolrun starts the helper tools Arrmada shells out to — ffmpeg, ffprobe,
// hdr10plus_tool, whisper-cli — the one way they should all be started.
//
// A bare exec.CommandContext gets none of what a long-running tool on a shared home server
// needs:
//
//   - Its own process group, killed as a whole when the context ends. CommandContext kills
//     only the process it started; anything that process spawned was left running.
//   - A lower CPU and disk priority (nice 19 and a lower I/O class), so Plex and everything
//     else interactive win the machine. Before this only the main encode was niced, and
//     nothing set an I/O priority at all: crop detection, the SSIM check and the HDR10+ read
//     hammered the array at full priority while someone was watching a film.
//   - A hook when the process starts and ends, so a caller can freeze it (Pause, SIGSTOP on
//     the whole group) and later continue it (Resume) — Convert's pause while Plex is
//     playing and outside the encode hours.
//
// Linux only, which is the deployment target. On other platforms (Windows and macOS dev
// machines) the class is ignored, cancelling kills only the started process, and Pause and
// Resume do nothing (CanPause is false).
//
// API, in short:
//
//	cmd := toolrun.Command(ctx, toolrun.Idle, "ffmpeg", args...)
//	cmd.OnStart = func(pgid int) { ... }   // optional: register for pausing
//	cmd.OnExit = func(pgid int) { ... }    // optional: unregister
//	out, err := cmd.CombinedOutput()       // or Run / Output / Start+Wait, StdoutPipe…
//
// Cmd embeds *exec.Cmd, so Stdin/Stdout/Stderr, Dir, Env and the pipe helpers work as usual;
// only Start, Wait, Run, Output and CombinedOutput are its own (they apply the class and
// call the hooks). Always use those, never the embedded exec.Cmd's.
package toolrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Class is how much of the machine a tool may take.
type Class int

const (
	// Normal leaves the priority alone. For light, short tools whose answer someone is
	// waiting on: ffprobe, an encoder self-test at startup, a --help probe.
	Normal Class = iota
	// Background is nice 19 with the lowest best-effort I/O level (7). For bulk work that
	// must still make steady progress on a busy disk: the encode itself, the final remux,
	// subtitle extraction and transcription.
	Background
	// Idle is nice 19 with the idle I/O class: the tool only gets the disk when nothing
	// else wants it. For side reads that can wait: quality checks, crop detection, the
	// HDR10+ read, the full-decode integrity check.
	Idle
)

func (c Class) String() string {
	switch c {
	case Background:
		return "background"
	case Idle:
		return "idle"
	}
	return "normal"
}

// Nice is the CPU niceness Background and Idle tools run at: the lowest priority there is.
const Nice = 19

// waitDelay bounds how long Wait waits for a tool's output pipes once the tool has exited
// or been killed. Without it a grandchild that kept a pipe open (outside the group) would
// hang Wait for ever; with the group kill that should never happen, so this is a backstop.
const waitDelay = 30 * time.Second

// ProbeTimeout bounds every ffprobe started through Command (unless the caller's context
// ends sooner, or the caller asked for another bound with CommandTimeout). ffprobe reads
// headers: on a healthy disk it answers in well under a second, on a spun-down array disk
// in seconds. Two minutes is only ever reached when the read is stuck — a stalled network
// mount — and then the probe must fail instead of holding a job (and shutdown) for ever.
const ProbeTimeout = 2 * time.Minute

// SampleTimeout bounds an ffmpeg that reads a short piece of a library file: a stretch of
// audio to listen to, a clip, a few seconds of picture to sample. Seconds of work; ten
// minutes is only reached when the read is stuck.
const SampleTimeout = 10 * time.Minute

// ReadTimeout bounds an ffmpeg that reads a whole library file without encoding video: a
// subtitle or audio extraction, a remux, a fingerprint. Even an 80 GB remux off one
// spinning disk is read in well under an hour; two hours is only reached when it's stuck.
const ReadTimeout = 2 * time.Hour

// ErrServed is a tool asked to read a file served from TorBox (a path inside a debrid
// mount, or a library link into one) outside the debrid code's own checks. Background
// jobs skip such files; this is the backstop for one that didn't.
var ErrServed = errors.New("toolrun: won't read a file served from TorBox")

type allowServedKey struct{}

// AllowServed marks ctx as the debrid code's own deliberate check (Delete (Locally)'s
// ffprobe comparison, the picker, the keeper): tools started with it may read mount paths.
// Nothing else may.
func AllowServed(ctx context.Context) context.Context {
	return context.WithValue(ctx, allowServedKey{}, true)
}

func servedAllowed(ctx context.Context) bool {
	v, _ := ctx.Value(allowServedKey{}).(bool)
	return v
}

// Cmd is a helper tool started through this package. See the package doc.
type Cmd struct {
	*exec.Cmd
	class Class
	ctx   context.Context
	// cancel releases the deadline CommandTimeout added (nil when there is none).
	cancel context.CancelFunc
	// OnStart, when set, is called right after the tool has started and been lowered to its
	// class, with its process group id (the same as its pid). Convert registers the group
	// here so its pause loop can freeze it.
	OnStart func(pgid int)
	// OnExit, when set, is called once Wait has returned (with the same id) — only for a
	// tool whose OnStart ran.
	OnExit func(pgid int)
	pgid   int
}

// Command is exec.CommandContext for a helper tool: its own process group, killed as a
// whole when ctx ends, and lowered to class once started. ffprobe is bounded by
// ProbeTimeout; every other tool only by ctx (use CommandTimeout to bound it).
func Command(ctx context.Context, class Class, name string, args ...string) *Cmd {
	var d time.Duration
	if isProbe(name) {
		d = ProbeTimeout
	}
	return CommandTimeout(ctx, d, class, name, args...)
}

// CommandTimeout is Command with the tool's whole process group killed once d has passed
// (d <= 0: no bound beyond ctx). Every ffmpeg reading a library file should have one, so a
// read stuck on a stalled disk or mount fails instead of hanging its job for ever.
func CommandTimeout(ctx context.Context, d time.Duration, class Class, name string, args ...string) *Cmd {
	var cancel context.CancelFunc
	if d > 0 {
		ctx, cancel = context.WithTimeout(ctx, d)
	}
	c := &Cmd{Cmd: exec.CommandContext(ctx, name, args...), class: class, ctx: ctx, cancel: cancel}
	c.WaitDelay = waitDelay
	ownGroup(c.Cmd)
	return c
}

// isProbe reports whether name is ffprobe (any path, with or without .exe).
func isProbe(name string) bool {
	b := strings.ToLower(filepath.Base(name))
	return b == "ffprobe" || b == "ffprobe.exe"
}

// servedArg is the first argument that is a TorBox path (see debridpath.SkipRead), or "".
// Only absolute paths are looked at; output files that don't exist yet answer no.
func servedArg(args []string) string {
	for _, a := range args {
		if a == "" || !filepath.IsAbs(a) {
			continue
		}
		if debridpath.SkipRead(a) {
			return a
		}
	}
	return ""
}

func (c *Cmd) release() {
	if c.cancel != nil {
		c.cancel()
	}
}

// Start starts the tool, lowers it to its class and calls OnStart. A tool asked to read a
// file served from TorBox fails with ErrServed (unless ctx came from AllowServed).
func (c *Cmd) Start() error {
	if c.ctx == nil || !servedAllowed(c.ctx) {
		if len(c.Args) > 1 {
			if p := servedArg(c.Args[1:]); p != "" {
				c.release()
				return fmt.Errorf("%w: %s", ErrServed, filepath.Base(p))
			}
		}
	}
	if err := c.Cmd.Start(); err != nil {
		c.release()
		return err
	}
	c.pgid = c.Process.Pid
	lower(c.pgid, c.class)
	if c.OnStart != nil {
		c.OnStart(c.pgid)
	}
	return nil
}

// Wait waits for the tool to exit and calls OnExit.
func (c *Cmd) Wait() error {
	err := c.Cmd.Wait()
	c.release()
	if c.OnExit != nil && c.pgid != 0 {
		c.OnExit(c.pgid)
	}
	return err
}

// Run starts the tool and waits for it.
func (c *Cmd) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

// Output runs the tool and returns its standard output. Like exec.Cmd.Output, a failure's
// standard error is kept on the *exec.ExitError when Stderr wasn't set.
func (c *Cmd) Output() ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("toolrun: Stdout already set")
	}
	var out bytes.Buffer
	c.Stdout = &out
	var stderr *bytes.Buffer
	if c.Stderr == nil {
		stderr = &bytes.Buffer{}
		c.Stderr = stderr
	}
	err := c.Run()
	var ee *exec.ExitError
	if stderr != nil && errors.As(err, &ee) {
		ee.Stderr = stderr.Bytes()
	}
	return out.Bytes(), err
}

// CombinedOutput runs the tool and returns its standard output and error together.
func (c *Cmd) CombinedOutput() ([]byte, error) {
	if c.Stdout != nil || c.Stderr != nil {
		return nil, errors.New("toolrun: Stdout or Stderr already set")
	}
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	err := c.Run()
	return b.Bytes(), err
}

// Pause freezes a tool's whole process group (SIGSTOP). It keeps its place: Resume
// continues it exactly where it stopped. A no-op where CanPause is false.
func Pause(pgid int) error { return pauseGroup(pgid) }

// Resume continues a group frozen by Pause (SIGCONT).
func Resume(pgid int) error { return resumeGroup(pgid) }
