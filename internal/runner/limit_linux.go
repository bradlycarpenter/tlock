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

func newLimiter(unit, command string, mem int64) limiter {
	_, err := exec.LookPath("systemd-run")
	if err != nil || os.Getenv("XDG_RUNTIME_DIR") == "" {
		return noLimit{}
	}
	return &scope{unit: unit, desc: command, mem: mem}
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

// systemd-run moves itself into the scope before exec'ing the command, so
// the child's cgroup flips to the unit shortly after start.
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

func (s *scope) finish() (bool, int64) {
	defer exec.Command("systemctl", "--user", "reset-failed", s.unit+".scope").Run()
	if s.show("Result") != "oom-kill" {
		return false, 0
	}
	v, _ := strconv.ParseInt(s.show("MemoryPeak"), 10, 64)
	return true, v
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
