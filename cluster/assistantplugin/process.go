// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/assistantplugin/wire"
)

// Limits bound one plugin process (F2, T18).
type Limits struct {
	// Threads: the engine's threads and the process's GOMAXPROCS.
	Threads int
	// MemoryCapBytes: the resident memory the process is killed above (VmRSS, read every
	// RSSPollInterval while it runs); also its GOMEMLIMIT.
	MemoryCapBytes int64
	// ReadyTimeout bounds the start: the init frame to the ready frame (the model is verified and
	// mapped in it).
	ReadyTimeout time.Duration
}

// RSSPollInterval is how often the resident memory of a running plugin is read.
const RSSPollInterval = 500 * time.Millisecond

// cancelGrace is how long a cancelled ask may take to answer before its process is killed.
var cancelGrace = 5 * time.Second

// testEnv is added to a plugin's environment by the tests only.
var testEnv []string

// stderrMaxLine bounds one line of the plugin's stderr; stderrMaxLines how many are logged per
// minute (F4: a looping plugin never floods the log).
const (
	stderrMaxLine  = 4 << 10
	stderrMaxLines = 120
)

// Process is one running plugin.
type Process struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	frames  chan wire.Frame
	exited  chan struct{}
	stop    chan struct{}
	readers sync.WaitGroup // the stdout and stderr readers: done before Wait closes their pipes
	logf    func(level int, format string, args ...any)

	mu       sync.Mutex
	exitErr  error
	killedBy string
	peakRSS  int64
	rss      int64
	started  time.Time
	ready    wire.Ready
}

// Log levels of the logf hook (the config.Lvl* values).
const (
	LvlErr  = 1
	LvlWarn = 2
	LvlInfo = 3
	LvlDbg  = 4
)

// StartProcess starts bin, sends init and waits for its ready frame. The process runs at the lowest
// CPU priority (nice 19) and is the first one the kernel kills under memory pressure
// (oom_score_adj 1000), in its own process group (a kill takes its threads and any child); its
// environment holds nothing of replication-manager's.
func StartProcess(bin string, init wire.Init, lim Limits, logf func(level int, format string, args ...any)) (*Process, error) {
	if logf == nil {
		logf = func(int, string, ...any) {}
	}
	cmd := exec.Command(bin) // #nosec G204 -- the verified plugin binary, no argument
	cmd.Dir = init.DataDir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"GOMAXPROCS=" + strconv.Itoa(max(1, lim.Threads)),
		"GOMEMLIMIT=" + strconv.FormatInt(max(64<<20, lim.MemoryCapBytes), 10),
	}
	cmd.Env = append(cmd.Env, testEnv...)
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Process{cmd: cmd, stdin: stdin, frames: make(chan wire.Frame, 64), exited: make(chan struct{}),
		stop: make(chan struct{}), logf: logf, started: time.Now()}
	// the lowest priority and the first victim of the OOM killer: before the model is mapped
	if err := lowerPriority(cmd.Process.Pid); err != nil {
		logf(LvlWarn, "Vigie: plugin pid %d: %v", cmd.Process.Pid, err)
	}
	p.readers.Add(2)
	go func() { defer p.readers.Done(); p.readFrames(stdout) }()
	go func() { defer p.readers.Done(); p.readStderr(stderr) }()
	go func() {
		// Wait closes the pipes: called once both readers have reached their end, so a frame the
		// plugin wrote just before it exited (its last answer) is never lost (os/exec). The plugin
		// starts no child that would keep its stdout or stderr open; if one did, the process
		// group kill (Kill) ends it.
		p.readers.Wait()
		err := cmd.Wait()
		p.mu.Lock()
		p.exitErr = err
		p.mu.Unlock()
		close(p.exited)
		p.closeStop()
	}()
	go p.watchMemory(lim.MemoryCapBytes)

	if err := p.write(wire.Frame{Type: wire.FrameInit, Init: &init}); err != nil {
		p.Kill("init not written: " + err.Error())
		return nil, fmt.Errorf("assistant plugin init: %w", err)
	}
	timer := time.NewTimer(lim.ReadyTimeout)
	defer timer.Stop()
	ready := func(f wire.Frame) (bool, error) {
		if f.Type != wire.FrameReady || f.Ready == nil {
			return false, nil
		}
		p.mu.Lock()
		p.ready = *f.Ready
		p.mu.Unlock()
		if f.Ready.Wire != wire.WireVersion {
			p.Kill("wire refused")
			return true, wire.WireMismatch("plugin "+bin, f.Ready.Wire)
		}
		if f.Ready.Error != "" {
			p.Kill("not ready")
			return true, fmt.Errorf("assistant plugin not ready: %s", f.Ready.Error)
		}
		return true, nil
	}
	for {
		select {
		case f := <-p.frames:
			if ok, err := ready(f); ok {
				if err != nil {
					return nil, err
				}
				return p, nil
			}
		case <-p.exited:
			// its frames were all read before: a ready frame it wrote before it exited is there
			for f := range p.pending() {
				if ok, err := ready(f); ok && err != nil {
					return nil, err
				}
			}
			return nil, fmt.Errorf("assistant plugin exited before it could answer: %s", p.ExitReason())
		case <-timer.C:
			p.Kill("not ready in " + lim.ReadyTimeout.String())
			return nil, fmt.Errorf("assistant plugin not ready in %s", lim.ReadyTimeout)
		}
	}
}

// pending yields the frames read and not taken yet, without waiting: once the process has exited
// (its readers done), they are all the frames it wrote.
func (p *Process) pending() func(yield func(wire.Frame) bool) {
	return func(yield func(wire.Frame) bool) {
		for {
			select {
			case f := <-p.frames:
				if !yield(f) {
					return
				}
			default:
				return
			}
		}
	}
}

// readFrames forwards the plugin's frames until its stdout closes. A line over the bound, or one
// that is not a frame, is dropped; the reader never blocks past the process (stop).
func (p *Process) readFrames(stdout io.Reader) {
	r := wire.NewReader(stdout)
	for {
		f, err := wire.ReadFrame(r)
		switch {
		case err == nil:
		case errors.Is(err, wire.ErrFrameTooLong):
			p.logf(LvlWarn, "Vigie: a frame of the plugin over %d bytes was dropped", wire.MaxFrameBytes)
			continue
		case errors.Is(err, wire.ErrBadFrame):
			p.logf(LvlDbg, "Vigie: plugin stdout: %v", err)
			continue
		default: // EOF or a read error: the process is ending
			return
		}
		if f.Type == wire.FrameProgress {
			// a progress frame is never waited for: dropped when the channel is full (late frames
			// of a cancelled question), so the reader always reaches the end of the pipe and the
			// process's exit is always seen
			select {
			case p.frames <- f:
			default:
			}
			continue
		}
		select {
		case p.frames <- f:
		case <-p.stop:
			return
		}
	}
}

// readStderr logs the plugin's own lines at debug level, bounded per line (the rest of a longer
// line dropped) and per minute, and reads to the end: a plugin never blocks on a full stderr pipe.
func (p *Process) readStderr(stderr io.Reader) {
	br := bufio.NewReaderSize(stderr, stderrMaxLine)
	window, n := time.Now(), 0
	for {
		line, more, err := br.ReadLine()
		if err != nil {
			return
		}
		if time.Since(window) > time.Minute {
			window, n = time.Now(), 0
		}
		if n++; n <= stderrMaxLines {
			p.logf(LvlDbg, "Vigie plugin: %s", line)
		}
		for more && err == nil {
			_, more, err = br.ReadLine()
		}
	}
}

// watchMemory reads the process's resident memory while it runs and kills it above the cap.
func (p *Process) watchMemory(capBytes int64) {
	t := time.NewTicker(RSSPollInterval)
	defer t.Stop()
	pid := p.cmd.Process.Pid
	for {
		select {
		case <-p.exited:
			return
		case <-t.C:
			rss := residentBytes(pid)
			if rss <= 0 {
				continue
			}
			p.mu.Lock()
			p.rss = rss
			if rss > p.peakRSS {
				p.peakRSS = rss
			}
			p.mu.Unlock()
			if capBytes > 0 && rss > capBytes {
				p.Kill(fmt.Sprintf("resident memory %s over the cap %s", MB(rss), MB(capBytes)))
				return
			}
		}
	}
}

// write sends one frame.
func (p *Process) write(f wire.Frame) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return wire.WriteFrame(p.stdin, f)
}

// Ready is the plugin's ready frame.
func (p *Process) Ready() wire.Ready {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

// Alive says whether the process still runs.
func (p *Process) Alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// RSS is the last resident memory read and its peak.
func (p *Process) RSS() (rss, peak int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rss, p.peakRSS
}

// Started is when the process started.
func (p *Process) Started() time.Time { return p.started }

// Kill kills the process group now, once, recording why (the core's reason, never the kernel's).
func (p *Process) Kill(reason string) {
	p.mu.Lock()
	if p.killedBy == "" {
		p.killedBy = reason
	}
	p.mu.Unlock()
	select {
	case <-p.exited:
	default:
		killGroup(p.cmd)
		// the frame reader released first (it may wait on a full channel), then the next question
		// must find the process gone, not one still exiting: 2 s at most
		p.closeStop()
		select {
		case <-p.exited:
		case <-time.After(2 * time.Second):
		}
	}
	p.closeStop()
}

// closeStop releases the frame reader, once.
func (p *Process) closeStop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
}

// Stop ends the process cleanly: stdin closed (the plugin exits at EOF), killed if it still runs
// after the grace.
func (p *Process) Stop() {
	_ = p.stdin.Close()
	select {
	case <-p.exited:
	case <-time.After(cancelGrace):
		p.Kill("stopped")
	}
}

// killed says whether the core killed the process (its memory cap, a timeout, a stop).
func (p *Process) killed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killedBy != ""
}

// ExitReason says why the process ended: the core's kill reason, else how it exited.
func (p *Process) ExitReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.killedBy != "" {
		return "killed by replication-manager: " + p.killedBy
	}
	if p.exitErr != nil {
		return exitDescription(p.exitErr)
	}
	return "exited"
}

// ErrCancelled ends an ask cancelled by its user.
var ErrCancelled = errors.New("cancelled")

// ErrEndedUnread: the process ended without a frame for the question (it ended between two
// questions and never read this one): the question can be asked again to a fresh process.
var ErrEndedUnread = errors.New("the assistant process ended before it read the question")

// Ask sends one question and waits for its answer: progress frames go to progress. When ctx ends
// (the timeout, or the user's cancel) a cancel frame is sent and the answer awaited for the grace,
// then the process is killed: the next question starts a fresh one.
func (p *Process) Ask(ctx context.Context, ask wire.Ask, progress func(wire.Progress)) (wire.Answer, error) {
	for range p.pending() { // frames left by an earlier question (late progress, a late answer)
	}
	if err := p.write(wire.Frame{Type: wire.FrameAsk, Ask: &ask}); err != nil {
		// a process that ended on its own between two questions (its stdin closed) never read
		// this one: worth asking a fresh one, as on the exit path below
		byCore := p.killed()
		p.Kill("ask not written: " + err.Error())
		if !byCore {
			return wire.Answer{}, fmt.Errorf("%w: %v", ErrEndedUnread, err)
		}
		return wire.Answer{}, fmt.Errorf("assistant plugin: %w", err)
	}
	var grace <-chan time.Time
	done := ctx.Done()
	read := false // a frame of this question came: the process read it
	for {
		select {
		case f := <-p.frames:
			switch {
			case f.Type == wire.FrameProgress && f.Progress != nil && f.Progress.ID == ask.ID:
				read = true
				if progress != nil {
					progress(*f.Progress)
				}
			case f.Type == wire.FrameAnswer && f.Answer != nil && f.Answer.ID == ask.ID:
				if grace != nil {
					return *f.Answer, ctxErr(ctx)
				}
				return *f.Answer, nil
			}
		case <-p.exited:
			// its frames were all read before: an answer it wrote just before it exited is there
			for f := range p.pending() {
				if f.Type == wire.FrameAnswer && f.Answer != nil && f.Answer.ID == ask.ID {
					if grace != nil {
						return *f.Answer, ctxErr(ctx) // as on the live path: the cancel stands
					}
					return *f.Answer, nil
				}
				read = read || (f.Type == wire.FrameProgress && f.Progress != nil && f.Progress.ID == ask.ID)
			}
			if !read && !p.killed() {
				// it ended on its own before reading the question: worth asking a fresh one; never
				// after a kill of the core (its memory cap, a timeout): that would only repeat it
				return wire.Answer{}, fmt.Errorf("%w: %s", ErrEndedUnread, p.ExitReason())
			}
			return wire.Answer{}, fmt.Errorf("the assistant process ended: %s", p.ExitReason())
		case <-done:
			done = nil
			_ = p.write(wire.Frame{Type: wire.FrameCancel, Cancel: &wire.Cancel{ID: ask.ID}})
			grace = time.After(cancelGrace)
		case <-grace:
			err := ctxErr(ctx)
			p.Kill(err.Error() + ", no answer to the cancel")
			return wire.Answer{}, err
		}
	}
}

// ctxErr names how an ask's context ended.
func ctxErr(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), ErrCancelled) {
		return ErrCancelled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("timeout")
	}
	return ctx.Err()
}

// StartLowest starts cmd as the plugin is started: its own process group, nice 19, the OOM
// killer's first victim. For a helper process of the assistant's (the clone of its data): its
// memory and its CPU never come out of the monitor's.
func StartLowest(cmd *exec.Cmd) error {
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = lowerPriority(cmd.Process.Pid)
	return nil
}

// KillGroup kills a process started by StartLowest, its children with it.
func KillGroup(cmd *exec.Cmd) { killGroup(cmd) }

// ExitDescription names how a process ended (its code, or the signal that killed it).
func ExitDescription(err error) string { return exitDescription(err) }
