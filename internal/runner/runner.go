package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bradlycarpenter/tlock/internal/config"
	"github.com/bradlycarpenter/tlock/internal/queue"
	"github.com/fsnotify/fsnotify"
)

const heldEnv = "TLOCK_HELD"

type Options struct {
	Class   string
	NoWait  bool
	MaxWait time.Duration
	Args    []string
	Log     io.Writer
}

func logf(w io.Writer, format string, a ...any) {
	fmt.Fprintf(w, "tlock: "+format+"\n", a...)
}

func Run(cfg *config.Config, o Options) (int, error) {
	if len(o.Args) == 0 {
		return 2, errors.New("no command given")
	}
	if os.Getenv(heldEnv) != "" {
		return execDirect(o.Args)
	}
	command := strings.Join(o.Args, " ")
	cwd, _ := os.Getwd()
	class := o.Class
	if class == "" {
		if c, ok := cfg.MatchDeep(command, cwd); ok {
			class = c
		} else {
			class = cfg.DefaultClass
		}
	}
	if _, ok := cfg.Classes[class]; !ok {
		return 2, fmt.Errorf("unknown class %q", class)
	}

	held, err := queue.Enqueue(queue.Ticket{
		PID:     os.Getpid(),
		Class:   class,
		Reserve: cfg.Reservation(class),
		Command: command,
		Cwd:     cwd,
		Queued:  time.Now(),
		Agent:   os.Getenv("TLOCK_AGENT"),
	})
	if err != nil {
		return 2, fmt.Errorf("enqueue: %w", err)
	}
	defer held.Release()

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)

	waited, err := wait(cfg, held, o, sigs)
	if err != nil {
		return 3, err
	}
	if waited < 0 {
		return 128 + int(syscall.SIGTERM), nil
	}

	mem := int64(cfg.Classes[class].Memory)
	if waited > time.Second {
		logf(o.Log, "acquired #%d after %s (class=%s limit=%s)", held.Ticket.Seq, round(waited), class, config.FormatBytes(mem))
	} else {
		logf(o.Log, "acquired #%d (class=%s limit=%s)", held.Ticket.Seq, class, config.FormatBytes(mem))
	}
	return execute(cfg, held, class, mem, o, sigs)
}

func execDirect(args []string) (int, error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return 127, err
	}
	return 126, syscall.Exec(path, args, os.Environ())
}

// A negative duration means the wait was interrupted by a signal.
func wait(cfg *config.Config, held *queue.Held, o Options, sigs chan os.Signal) (time.Duration, error) {
	start := time.Now()
	watcher, err := fsnotify.NewWatcher()
	if err == nil {
		defer watcher.Close()
		_ = watcher.Add(queue.Dir())
	}
	var events chan fsnotify.Event
	if watcher != nil {
		events = watcher.Events
	}
	// Owners that die never delete their ticket, and the kernel releasing
	// their flock makes no inotify event, so poll as well.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var deadline <-chan time.Time
	if o.MaxWait > 0 {
		deadline = time.After(o.MaxWait)
	}

	lastAhead := ""
	for {
		tickets, err := queue.List()
		if err != nil {
			return 0, err
		}
		ok, ahead := queue.Admitted(tickets, held.Ticket.Seq, int64(cfg.Budget))
		if ok {
			return time.Since(start), nil
		}
		if o.NoWait {
			return 0, fmt.Errorf("busy: %s", describe(ahead))
		}
		if k := aheadKey(ahead); k != lastAhead {
			logf(o.Log, "queued #%d class=%s position=%d waiting for: %s", held.Ticket.Seq, held.Ticket.Class, len(ahead)+1, describe(ahead))
			lastAhead = k
		}
		select {
		case <-events:
		case <-tick.C:
		case <-deadline:
			return 0, fmt.Errorf("gave up after %s waiting for: %s", o.MaxWait, describe(ahead))
		case s := <-sigs:
			logf(o.Log, "left queue on %s", s)
			return -1, nil
		}
	}
}

func aheadKey(ts []queue.Ticket) string {
	var b strings.Builder
	for _, t := range ts {
		fmt.Fprintf(&b, "%d:%t ", t.Seq, t.Running())
	}
	return b.String()
}

func describe(ts []queue.Ticket) string {
	parts := make([]string, 0, len(ts))
	for _, t := range ts {
		state := "waiting " + round(time.Since(t.Queued)).String()
		if t.Running() {
			state = "running " + round(time.Since(t.Acquired)).String()
		}
		parts = append(parts, fmt.Sprintf("#%d %q in %s (%s, %s)", t.Seq, short(t.Command, 60), tilde(t.Cwd), t.Class, state))
	}
	return strings.Join(parts, "; ")
}

func execute(cfg *config.Config, held *queue.Held, class string, mem int64, o Options, sigs chan os.Signal) (int, error) {
	unit := fmt.Sprintf("tlock-%d-%d", held.Ticket.Seq, os.Getpid())
	args := o.Args
	useScope := cfg.Cgroup && mem > 0 && haveSystemdRun()
	if useScope {
		args = append([]string{
			"systemd-run", "--user", "--scope", "--quiet",
			"--unit=" + unit,
			"--description=tlock: " + short(held.Ticket.Command, 100),
			"-p", "MemoryMax=" + strconv.FormatInt(mem, 10),
			"-p", "MemorySwapMax=0",
			"-p", "OOMPolicy=kill",
			"--",
		}, args...)
	}

	// Pdeathsig fires when the forking OS thread exits, not the process, so
	// this goroutine must stay on one thread until the child is gone.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), heldEnv+"="+strconv.FormatInt(held.Ticket.Seq, 10))
	// The child inherits the ticket's flock so the slot stays taken even if
	// tlock itself is SIGKILLed while the command keeps running.
	cmd.ExtraFiles = []*os.File{held.File()}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}

	started := time.Now()
	if err := cmd.Start(); err != nil {
		return 127, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peak := make(chan int64, 1)
	go func() {
		cg := ""
		if useScope {
			cg = findCgroup(ctx, cmd.Process.Pid, unit)
		}
		_ = held.MarkAcquired(cg)
		peak <- trackPeak(ctx, cg)
	}()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var werr error
loop:
	for {
		select {
		case werr = <-done:
			break loop
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		}
	}
	cancel()
	maxMem := <-peak
	elapsed := round(time.Since(started))

	code := exitCode(cmd, werr)
	oom := useScope && scopeOOMed(unit)
	if oom {
		pk := mem
		if p := failedPeak(unit); p > 0 {
			pk = p
		}
		logf(o.Log, "OOM-KILLED #%d after %s: hit the %s memory limit of class %q (peak %s). The rest of the machine is fine. Reduce parallelism (e.g. --maxWorkers=2 / --workers=1), narrow the run, or raise [class.%s] memory in %s.",
			held.Ticket.Seq, elapsed, config.FormatBytes(mem), class, config.FormatBytes(pk), class, tilde(config.Path()))
		resetFailed(unit)
		if code == 0 {
			code = 137
		}
		return code, nil
	}
	resetFailed(unit)
	msg := fmt.Sprintf("done #%d exit=%d in %s", held.Ticket.Seq, code, elapsed)
	if maxMem > 0 {
		msg += " peak=" + config.FormatBytes(maxMem)
	}
	logf(o.Log, "%s", msg)
	return code, nil
}

func exitCode(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState == nil {
		return 1
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

func haveSystemdRun() bool {
	_, err := exec.LookPath("systemd-run")
	return err == nil && os.Getenv("XDG_RUNTIME_DIR") != ""
}

// systemd-run moves itself into the scope before exec'ing the command, so
// the child's cgroup flips to the unit shortly after start.
func findCgroup(ctx context.Context, pid int, unit string) string {
	for i := 0; i < 50; i++ {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(string(data))
		if idx := strings.Index(line, "::"); idx >= 0 && strings.Contains(line, unit) {
			return filepath.Join("/sys/fs/cgroup", line[idx+2:])
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(20 * time.Millisecond):
		}
	}
	return ""
}

func trackPeak(ctx context.Context, cg string) int64 {
	if cg == "" {
		return 0
	}
	var peak int64
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		if v := readInt(filepath.Join(cg, "memory.peak")); v > peak {
			peak = v
		}
		select {
		case <-ctx.Done():
			return peak
		case <-t.C:
		}
	}
}

func readInt(p string) int64 {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return v
}

func systemctlShow(unit, prop string) string {
	out, err := exec.Command("systemctl", "--user", "show", unit+".scope", "-p", prop, "--value").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func scopeOOMed(unit string) bool { return systemctlShow(unit, "Result") == "oom-kill" }

func failedPeak(unit string) int64 {
	v, _ := strconv.ParseInt(systemctlShow(unit, "MemoryPeak"), 10, 64)
	return v
}

func resetFailed(unit string) {
	_ = exec.Command("systemctl", "--user", "reset-failed", unit+".scope").Run()
}

func round(d time.Duration) time.Duration {
	if d > time.Minute {
		return d.Round(time.Second)
	}
	return d.Round(100 * time.Millisecond)
}

func short(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func tilde(p string) string {
	home, _ := os.UserHomeDir()
	if home != "" && strings.HasPrefix(p, home) {
		return "~" + p[len(home):]
	}
	return p
}

func Tilde(p string) string               { return tilde(p) }
func Short(s string, n int) string        { return short(s, n) }
func Round(d time.Duration) time.Duration { return round(d) }
