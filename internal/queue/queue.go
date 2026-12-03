package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type Ticket struct {
	Seq      int64     `json:"seq"`
	PID      int       `json:"pid"`
	Class    string    `json:"class"`
	Reserve  int64     `json:"reserve"`
	Command  string    `json:"command"`
	Cwd      string    `json:"cwd"`
	Queued   time.Time `json:"queued"`
	Agent    string    `json:"agent,omitempty"`
	Acquired time.Time `json:"-"`
	Cgroup   string    `json:"-"`
}

type sidecar struct {
	Acquired time.Time `json:"acquired"`
	Cgroup   string    `json:"cgroup,omitempty"`
}

func (t Ticket) Running() bool { return !t.Acquired.IsZero() }

func Dir() string {
	if d := os.Getenv("TLOCK_DIR"); d != "" {
		return d
	}
	if run := RuntimeDir(); run != "" {
		return filepath.Join(run, "tlock")
	}
	if cache, err := os.UserCacheDir(); err == nil {
		return filepath.Join(cache, "tlock", "queue")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("tlock-%d", os.Getuid()))
}

func RuntimeDir() string {
	if run := os.Getenv("XDG_RUNTIME_DIR"); run != "" {
		return run
	}
	run := fmt.Sprintf("/run/user/%d", os.Getuid())
	fi, err := os.Stat(run)
	if err != nil || !fi.IsDir() {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return ""
	}
	return run
}

func EnsureDir() (string, error) {
	dir := Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return "", fmt.Errorf("%s is not a directory", dir)
	case ok && int(st.Uid) != os.Getuid():
		return "", fmt.Errorf("%s is owned by uid %d, not you", dir, st.Uid)
	case fi.Mode().Perm()&0o077 != 0:
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

type Held struct {
	Ticket Ticket
	dir    string
	file   *os.File
}

func (h *Held) File() *os.File { return h.file }

func Enqueue(t Ticket) (*Held, error) {
	dir, err := EnsureDir()
	if err != nil {
		return nil, err
	}
	seqf, err := os.OpenFile(filepath.Join(dir, ".seq"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer seqf.Close()
	if err := unix.Flock(int(seqf.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}
	buf := make([]byte, 32)
	n, _ := seqf.ReadAt(buf, 0)
	last, _ := strconv.ParseInt(strings.TrimSpace(string(buf[:n])), 10, 64)
	t.Seq = last + 1

	tmp := filepath.Join(dir, fmt.Sprintf(".tmp-%d", os.Getpid()))
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	data, _ := json.Marshal(t)
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, ticketPath(dir, t.Seq)); err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, err
	}
	if err := seqf.Truncate(0); err != nil {
		return nil, err
	}
	if _, err := seqf.WriteAt([]byte(strconv.FormatInt(t.Seq, 10)), 0); err != nil {
		return nil, err
	}
	return &Held{Ticket: t, dir: dir, file: f}, nil
}

func ticketPath(dir string, seq int64) string {
	return filepath.Join(dir, fmt.Sprintf("%012d.json", seq))
}

func sidecarPath(dir string, seq int64) string {
	return filepath.Join(dir, fmt.Sprintf(".%012d.run", seq))
}

func (h *Held) MarkAcquired(cgroup string) error {
	h.Ticket.Acquired = time.Now()
	h.Ticket.Cgroup = cgroup
	data, _ := json.Marshal(sidecar{Acquired: h.Ticket.Acquired, Cgroup: cgroup})
	p := sidecarPath(h.dir, h.Ticket.Seq)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (h *Held) Release() {
	os.Remove(sidecarPath(h.dir, h.Ticket.Seq))
	os.Remove(ticketPath(h.dir, h.Ticket.Seq))
	h.file.Close()
}

func List() ([]Ticket, error) {
	dir := Dir()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Ticket
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		seq, err := strconv.ParseInt(strings.TrimSuffix(name, ".json"), 10, 64)
		if err != nil {
			continue
		}
		t, alive, err := read(dir, seq)
		if err != nil || !alive {
			continue
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func read(dir string, seq int64) (Ticket, bool, error) {
	var t Ticket
	p := ticketPath(dir, seq)
	f, err := os.Open(p)
	if err != nil {
		return t, false, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err == nil {
		os.Remove(p)
		os.Remove(sidecarPath(dir, seq))
		return t, false, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return t, false, err
	}
	if err := json.Unmarshal(data, &t); err != nil {
		return t, false, err
	}
	if sc, err := os.ReadFile(sidecarPath(dir, seq)); err == nil {
		var s sidecar
		if json.Unmarshal(sc, &s) == nil {
			t.Acquired = s.Acquired
			t.Cgroup = s.Cgroup
		}
	}
	return t, true, nil
}

func Admitted(tickets []Ticket, seq int64, budget int64) (bool, []Ticket) {
	var used int64
	var ahead []Ticket
	for _, t := range tickets {
		used += t.Reserve
		if t.Seq == seq {
			return used <= budget || len(ahead) == 0, ahead
		}
		ahead = append(ahead, t)
	}
	return false, ahead
}

func State(tickets []Ticket, budget int64) []string {
	out := make([]string, len(tickets))
	for i, t := range tickets {
		ok, _ := Admitted(tickets, t.Seq, budget)
		switch {
		case t.Running():
			out[i] = "running"
		case ok:
			out[i] = "ready"
		default:
			out[i] = "waiting"
		}
	}
	return out
}
