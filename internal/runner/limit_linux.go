package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bradlycarpenter/tlock/internal/queue"
)

func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}

type scope struct {
	unit, desc string
	mem        int64
	cg         string
}

func newLimiter(unit, command string, mem int64) (limiter, string) {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return noLimit{}, "systemd-run not found"
	}
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		run := queue.RuntimeDir()
		if run == "" {
			return noLimit{}, "no systemd user session (no XDG_RUNTIME_DIR or /run/user/<uid>)"
		}
		os.Setenv("XDG_RUNTIME_DIR", run)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "systemctl", "--user", "show", "-p", "Version", "--value").Run(); err != nil {
		return noLimit{}, "can't reach the systemd user manager"
	}
	return &scope{unit: unit, desc: command, mem: mem}, ""
}

func (s *scope) wrap(args []string) []string {
	return append([]string{
		"systemd-run", "--user", "--scope", "--quiet",
		"--unit=" + s.unit,
		"--description=tlock: " + short(s.desc, 100),
		"-p", "MemoryMax=" + strconv.FormatInt(s.mem, 10),
		"-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=kill",
		"--",
	}, args...)
}

func (s *scope) started(ctx context.Context, pid int) string {
	for i := 0; i < 50; i++ {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(string(data))
		if idx := strings.Index(line, "::"); idx >= 0 && strings.Contains(line, s.unit) {
			s.cg = filepath.Join("/sys/fs/cgroup", line[idx+2:])
			return s.cg
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(20 * time.Millisecond):
		}
	}
	return ""
}

func (s *scope) track(ctx context.Context) int64 {
	if s.cg == "" {
		return 0
	}
	var peak int64
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		if v := readInt(filepath.Join(s.cg, "memory.peak")); v > peak {
			peak = v
		}
		select {
		case <-ctx.Done():
			return peak
		case <-t.C:
		}
	}
}

func (s *scope) finish(killed bool) (bool, int64) {
	defer exec.Command("systemctl", "--user", "reset-failed", s.unit+".scope").Run()
	if !killed {
		return false, 0
	}
	if s.cg != "" && oomKills(filepath.Join(s.cg, "memory.events")) > 0 {
		v, _ := strconv.ParseInt(s.show("MemoryPeak"), 10, 64)
		return true, v
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		switch s.show("Result") {
		case "oom-kill":
			v, _ := strconv.ParseInt(s.show("MemoryPeak"), 10, 64)
			return true, v
		case "", "success":
			continue
		default:
			return false, 0
		}
	}
	return false, 0
}

func oomKills(p string) int64 {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

func (s *scope) show(prop string) string {
	out, err := exec.Command("systemctl", "--user", "show", s.unit+".scope", "-p", prop, "--value").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func CurrentMemory(t queue.Ticket) int64 {
	if t.Cgroup == "" {
		return 0
	}
	return readInt(t.Cgroup + "/memory.current")
}

func readInt(p string) int64 {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return v
}
