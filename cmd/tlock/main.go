package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bradlycarpenter/tlock/internal/config"
	"github.com/bradlycarpenter/tlock/internal/hook"
	"github.com/bradlycarpenter/tlock/internal/queue"
	"github.com/bradlycarpenter/tlock/internal/runner"
	"github.com/fsnotify/fsnotify"
)

const usage = `tlock: a memory-budgeted queue for test runs

  tlock run [--class C] [--no-wait] [--max-wait D] [--agent NAME] -- CMD...
      Wait for room in the budget, run CMD in a memory-capped systemd scope,
      exit with its exit code. Class is picked from the rules when omitted.
  tlock status [--json]   who is running and who is waiting
  tlock watch             live status
  tlock hook [--deny]     Claude Code PreToolUse hook (reads JSON on stdin)
  tlock config            print the config path and the built-in defaults
  tlock version           print the version

Config: ` + "%s" + `
`

func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

func mustLoad() *config.Config {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tlock:", err)
		os.Exit(2)
	}
	return cfg
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, config.Path())
		os.Exit(2)
	}
	sub, args := os.Args[1], os.Args[2:]
	switch sub {
	case "run":
		os.Exit(cmdRun(mustLoad(), args))
	case "status":
		os.Exit(cmdStatus(mustLoad(), args))
	case "watch":
		os.Exit(cmdWatch(mustLoad()))
	case "hook":
		fs := flag.NewFlagSet("hook", flag.ExitOnError)
		deny := fs.Bool("deny", false, "block and instruct instead of rewriting")
		_ = fs.Parse(args)
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintf(os.Stderr, "tlock: config error, not queueing this command: %v\n", err)
			os.Exit(0)
		}
		os.Exit(hook.Run(cfg, os.Stdin, os.Stdout, os.Stderr, *deny))
	case "config":
		fmt.Printf("# %s\n%s", config.Path(), config.Example)
	case "version", "--version":
		fmt.Println("tlock", version())
	case "-h", "--help", "help":
		fmt.Printf(usage, config.Path())
	default:
		fmt.Fprintf(os.Stderr, "tlock: unknown command %q\n", sub)
		os.Exit(2)
	}
}

func cmdRun(cfg *config.Config, args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	class := fs.String("class", "", "class from the config")
	noWait := fs.Bool("no-wait", false, "fail with exit 3 instead of queueing")
	maxWait := fs.Duration("max-wait", 0, "give up (exit 3) after waiting this long")
	agent := fs.String("agent", "", "label shown in status")
	_ = fs.Parse(args)
	if *agent != "" {
		os.Setenv("TLOCK_AGENT", *agent)
	}
	code, err := runner.Run(cfg, runner.Options{
		Class:   *class,
		NoWait:  *noWait,
		MaxWait: *maxWait,
		Args:    fs.Args(),
		Log:     os.Stderr,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tlock:", err)
	}
	return code
}

type statusEntry struct {
	queue.Ticket
	State    string     `json:"state"`
	Acquired *time.Time `json:"acquired,omitempty"`
	Memory   int64      `json:"memory,omitempty"`
}

func entries(cfg *config.Config) ([]statusEntry, error) {
	tickets, err := queue.List()
	if err != nil {
		return nil, err
	}
	states := queue.State(tickets, int64(cfg.Budget))
	out := make([]statusEntry, len(tickets))
	for i, t := range tickets {
		e := statusEntry{Ticket: t, State: states[i]}
		if t.Running() {
			a := t.Acquired
			e.Acquired = &a
			e.Memory = runner.CurrentMemory(t)
		}
		out[i] = e
	}
	return out, nil
}

func cmdStatus(cfg *config.Config, args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine-readable output")
	_ = fs.Parse(args)
	es, err := entries(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tlock:", err)
		return 1
	}
	if *asJSON {
		if es == nil {
			es = []statusEntry{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"budget": int64(cfg.Budget), "runs": es})
		return 0
	}
	fmt.Print(render(cfg, es))
	return 0
}

func render(cfg *config.Config, es []statusEntry) string {
	var b strings.Builder
	var reserved int64
	for _, e := range es {
		if e.State == "running" {
			reserved += e.Reserve
		}
	}
	fmt.Fprintf(&b, "budget %s, reserved %s by running jobs\n", cfg.Budget, config.FormatBytes(reserved))
	if len(es) == 0 {
		b.WriteString("idle\n")
		return b.String()
	}
	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tSTATE\tFOR\tCLASS\tMEM\tAGENT\tDIR\tCOMMAND")
	for _, e := range es {
		since := e.Queued
		if e.Acquired != nil {
			since = *e.Acquired
		}
		mem := config.FormatBytes(e.Reserve)
		if e.Memory > 0 {
			mem = config.FormatBytes(e.Memory) + "/" + mem
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			e.Seq, e.State, runner.Round(time.Since(since)).Truncate(time.Second), e.Class, mem,
			dash(e.Agent), runner.Tilde(e.Cwd), runner.Short(e.Command, 70))
	}
	tw.Flush()
	return b.String()
}

func cmdWatch(cfg *config.Config) int {
	_, _ = queue.EnsureDir()
	w, err := fsnotify.NewWatcher()
	if err == nil {
		defer w.Close()
		_ = w.Add(queue.Dir())
	}
	var events chan fsnotify.Event
	if w != nil {
		events = w.Events
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		es, err := entries(cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tlock:", err)
			return 1
		}
		fmt.Print("\033[H\033[2J" + time.Now().Format("15:04:05") + "  " + render(cfg, es))
		select {
		case <-events:
			time.Sleep(50 * time.Millisecond)
		case <-tick.C:
		}
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
