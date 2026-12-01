package runner

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bradlycarpenter/tlock/internal/queue"
)

func sysProcAttr() *syscall.SysProcAttr { return nil }

// macOS has no enforced per-process memory limit, so a watchdog polls the
// run's process tree and kills it once it goes over. Allocation faster than
// the poll interval can overshoot before the kill lands.
type watchdog struct {
	mem  int64
	pid  int
	oom  atomic.Bool
	peak atomic.Int64
}

const pollEvery = 250 * time.Millisecond

func newLimiter(_, _ string, mem int64) limiter { return &watchdog{mem: mem} }

func (w *watchdog) wrap(args []string) []string { return args }

func (w *watchdog) started(_ context.Context, pid int) string {
	w.pid = pid
	return ""
}

func (w *watchdog) track(ctx context.Context) int64 {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		rss, pids := tree(w.pid)
		if rss > w.peak.Load() {
			w.peak.Store(rss)
		}
		if rss > w.mem && !w.oom.Load() {
			w.oom.Store(true)
			for _, p := range pids {
				_ = syscall.Kill(p, syscall.SIGKILL)
			}
		}
		select {
		case <-ctx.Done():
			return w.peak.Load()
		case <-t.C:
		}
	}
}

func (w *watchdog) finish() (bool, int64) { return w.oom.Load(), w.peak.Load() }

func CurrentMemory(t queue.Ticket) int64 {
	if !t.Running() {
		return 0
	}
	rss, _ := tree(t.PID)
	return rss
}

// tree returns the resident memory of root and its descendants, and their
// pids. Processes that daemonize away from root are not counted.
func tree(root int) (int64, []int) {
	if root <= 0 {
		return 0, nil
	}
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,rss=").Output()
	if err != nil {
		return 0, nil
	}
	kids := map[int][]int{}
	rss := map[int]int64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		ppid, _ := strconv.Atoi(f[1])
		kb, _ := strconv.ParseInt(f[2], 10, 64)
		kids[ppid] = append(kids[ppid], pid)
		rss[pid] = kb << 10
	}
	if _, ok := rss[root]; !ok {
		return 0, nil
	}
	var total int64
	pids := []int{root}
	for i := 0; i < len(pids); i++ {
		total += rss[pids[i]]
		pids = append(pids, kids[pids[i]]...)
	}
	return total, pids
}
