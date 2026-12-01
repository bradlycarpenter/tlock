package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type Bytes int64

func (b *Bytes) UnmarshalText(text []byte) error {
	v, err := ParseBytes(string(text))
	if err != nil {
		return err
	}
	*b = Bytes(v)
	return nil
}

func (b Bytes) String() string { return FormatBytes(int64(b)) }

type Class struct {
	Memory Bytes `toml:"memory"`
}

type Rule struct {
	Pattern string `toml:"pattern"`
	Class   string `toml:"class"`
	re      *regexp.Regexp
}

type Config struct {
	Budget       Bytes            `toml:"budget"`
	DefaultClass string           `toml:"default_class"`
	Cgroup       bool             `toml:"cgroup"`
	Classes      map[string]Class `toml:"class"`
	Rules        []Rule           `toml:"rule"`
}

const Example = `# Total memory that concurrent runs may reserve. A run starts once the
# memory of every run ahead of it plus its own fits in the budget.
budget = "12G"

default_class = "unit"

# Cap each run at its class's memory, so a runaway run is killed instead of
# the whole session. Linux: a systemd scope with MemoryMax. macOS: a watchdog
# that kills the run's process tree once it goes over.
cgroup = true

[class.unit]
memory = "4G"

[class.types]
memory = "4G"

[class.full]
memory = "12G"

[class.e2e]
memory = "12G"

# Rules pick the class from the command and decide which Bash commands the
# Claude Code hook wraps. The command is split on && || ; | and newlines, and
# leading VAR=x / env / time / timeout N are dropped, so patterns are matched
# against each segment from its start (anchor them with ^). First match wins.
# Patterns are Go regexps.
[[rule]]
class = "e2e"
pattern = '^((npx|bunx|pnpm\s+(exec|dlx)|yarn)\s+)?(playwright|cypress)\b|^(pnpm|npm|yarn|bun|turbo)(\s+-\S+(\s+[^-\s]\S*)?)*\s+(run\s+)?\S*e2e'

[[rule]]
class = "types"
pattern = '^((npx|bunx|pnpm\s+exec|yarn)\s+)?(tsc|vue-tsc|tsgo)\b|^(pnpm|npm|yarn|bun|turbo)(\s+-\S+(\s+[^-\s]\S*)?)*\s+(run\s+)?(check-types|typecheck|type-check|tsc|lint:types)\b'

[[rule]]
class = "unit"
pattern = '^(((npx|bunx|pnpm\s+exec|yarn)\s+)?(jest|vitest|mocha)\b|(pnpm|npm|yarn|bun)(\s+-\S+(\s+[^-\s]\S*)?)*\s+(run\s+)?test\b).*(\S\.(test|spec)\.[cm]?[jt]sx?\b|\s(-t|--testNamePattern|--grep)\s)'

[[rule]]
class = "full"
pattern = '^((npx|bunx|pnpm\s+exec|yarn)\s+)?(jest|vitest|mocha)\b|^(pnpm|npm|yarn|bun|turbo)(\s+-\S+(\s+[^-\s]\S*)?)*\s+(run\s+)?test\b|^(go\s+test|cargo\s+(test|nextest)|pytest|python3?\s+-m\s+pytest)\b'
`

func Path() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "tlock", "config.toml")
}

func Load() (*Config, error) {
	var c Config
	if _, err := toml.Decode(Example, &c); err != nil {
		return nil, fmt.Errorf("built-in config: %w", err)
	}
	data, err := os.ReadFile(Path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var user Config
		md, err := toml.Decode(string(data), &user)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", Path(), err)
		}
		if md.IsDefined("budget") {
			c.Budget = user.Budget
		}
		if md.IsDefined("default_class") {
			c.DefaultClass = user.DefaultClass
		}
		if md.IsDefined("cgroup") {
			c.Cgroup = user.Cgroup
		}
		for name, cl := range user.Classes {
			c.Classes[name] = cl
		}
		if md.IsDefined("rule") {
			c.Rules = user.Rules
		}
	}
	for i := range c.Rules {
		re, err := regexp.Compile(c.Rules[i].Pattern)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", c.Rules[i].Pattern, err)
		}
		c.Rules[i].re = re
		if _, ok := c.Classes[c.Rules[i].Class]; !ok {
			return nil, fmt.Errorf("rule %q: unknown class %q", c.Rules[i].Pattern, c.Rules[i].Class)
		}
	}
	if _, ok := c.Classes[c.DefaultClass]; !ok {
		return nil, fmt.Errorf("default_class %q is not defined", c.DefaultClass)
	}
	if c.Budget <= 0 {
		return nil, errors.New("budget must be positive")
	}
	return &c, nil
}

func (c *Config) Match(cmd string) (string, bool) {
	segs := Segments(cmd)
	for _, r := range c.Rules {
		for _, seg := range segs {
			if r.re.MatchString(seg) {
				return r.Class, true
			}
		}
	}
	return "", false
}

var (
	segSplit = regexp.MustCompile(`&&|\|\||[;|\n]`)
	segLead  = regexp.MustCompile(`^((bash|sh|zsh)\s+(-\w+\s+)*-c\s+['"]?|\(+\s*|\{\s+|\w+=\S*\s+|(env|time|exec|command|do|then|else|stdbuf(\s+-\S+)*)\s+|nice\s+(-n\s*-?\d+\s+)?|timeout\s+(-\S+\s+)*\S+\s+|flock\s+(-\S+\s+)*\S+\s+|doppler\s+run\b.*?\s--\s+|dotenv\b.*?\s--\s+)`)
	scriptRe = regexp.MustCompile(`^(?:(?:bash|sh|zsh)\s+(?:-\S+\s+)*)?((?:\./|/|~/|\.\./)?[\w./~-]+\.(?:sh|bash))\b`)
)

// MatchDeep also looks one level into shell scripts the command runs, since
// agents often put the real test invocation in a helper script.
func (c *Config) MatchDeep(cmd, cwd string) (string, bool) {
	if class, ok := c.Match(cmd); ok {
		return class, true
	}
	home, _ := os.UserHomeDir()
	for _, seg := range Segments(cmd) {
		m := scriptRe.FindStringSubmatch(seg)
		if m == nil {
			continue
		}
		p := m[1]
		switch {
		case strings.HasPrefix(p, "~/"):
			p = filepath.Join(home, p[2:])
		case !filepath.IsAbs(p):
			p = filepath.Join(cwd, p)
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) > 256<<10 {
			continue
		}
		if class, ok := c.Match(string(data)); ok {
			return class, true
		}
	}
	return "", false
}

func Segments(cmd string) []string {
	var out []string
	for _, seg := range segSplit.Split(cmd, -1) {
		seg = strings.TrimSpace(seg)
		for {
			loc := segLead.FindStringIndex(seg)
			if loc == nil {
				break
			}
			seg = strings.TrimSpace(seg[loc[1]:])
		}
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

// Reservation is what a run of class counts against the budget; a class
// larger than the budget runs alone rather than never.
func (c *Config) Reservation(class string) int64 {
	m := int64(c.Classes[class].Memory)
	if m <= 0 || m > int64(c.Budget) {
		return int64(c.Budget)
	}
	return m
}

func ParseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "I")
	mult := int64(1)
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult > 1 {
			s = s[:n-1]
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(f * float64(mult)), nil
}

func FormatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + "G"
	case n >= 1<<20:
		return strconv.FormatInt(n>>20, 10) + "M"
	case n >= 1<<10:
		return strconv.FormatInt(n>>10, 10) + "K"
	}
	return strconv.FormatInt(n, 10)
}
