package runner

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/bradlycarpenter/tlock/internal/config"
)

func setup(t *testing.T) *config.Config {
	t.Helper()
	// Under a tlock-wrapped go test this is set, and Run would exec over the test binary.
	t.Setenv(heldEnv, "")
	t.Setenv("TLOCK_DIR", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Classes["tiny"] = config.Class{Memory: 64 << 20}
	return cfg
}

func TestExitCode(t *testing.T) {
	cfg := setup(t)
	var log bytes.Buffer
	code, err := Run(cfg, Options{Class: "unit", Args: []string{"sh", "-c", "exit 7"}, Log: &log})
	if err != nil || code != 7 {
		t.Fatalf("code=%d err=%v log=%s", code, err, log.String())
	}
	if !strings.Contains(log.String(), "done #1 exit=7") {
		t.Fatalf("log: %s", log.String())
	}
}

func TestMemoryLimit(t *testing.T) {
	cfg := setup(t)
	if _, ok := newLimiter("tlock-test", "", 1).(noLimit); ok {
		t.Skip("no memory limiter on this machine")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not found")
	}
	var log bytes.Buffer
	hog := "import time; b = b'x' * (512 << 20); time.sleep(10)"
	code, err := Run(cfg, Options{Class: "tiny", Args: []string{"python3", "-c", hog}, Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if code != 137 || !strings.Contains(log.String(), "OOM-KILLED") {
		t.Fatalf("code=%d log=%s", code, log.String())
	}
}
