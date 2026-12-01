package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMatch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"pnpm test": "full",
		"cd apps/web && pnpm test 2>&1 | tail -40":         "full",
		"pnpm --filter web test":                           "full",
		"pnpm -F @acme/api run test -- --runInBand":        "full",
		"CI=1 npx jest":                                    "full",
		"pnpm test src/foo.test.ts":                        "unit",
		"npx vitest run -t 'parses dates'":                 "unit",
		"pnpm exec playwright test":                        "e2e",
		"pnpm test:e2e":                                    "e2e",
		"turbo run e2e --filter web":                       "e2e",
		"pnpm check-types":                                 "types",
		"turbo run check-types":                            "types",
		"npx tsc --noEmit":                                 "types",
		"timeout 600 pnpm test":                            "full",
		"go test ./...":                                    "full",
		"grep jest package.json":                           "",
		"git commit -m 'run pnpm test before merge'":       "",
		"cat vitest.config.ts":                             "",
		"pnpm install":                                     "",
		"rg tsc":                                           "",
		"echo hi | tee test.log":                           "",
		"flock /x/.suite.lock pnpm e2e:web":                "e2e",
		"doppler run -p a -c dev -- pnpm --filter web e2e": "e2e",
		"for p in a b; do pnpm --filter $p test; done":     "full",
		"flock /x/.lock git pull":                          "",
		"bash -c pnpm e2e:web 2>&1 | tail -15":             "e2e",
		"bash -c 'pnpm test 2>&1 | grep FAIL'":             "full",
		"bash -c pnpm check-types":                         "types",
	}
	for cmd, want := range cases {
		got, _ := c.Match(cmd)
		if got != want {
			t.Errorf("%q: got %q, want %q", cmd, got, want)
		}
	}
}

func TestMatchDeep(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "run-one.sh"), []byte("#!/bin/bash\ncd $1\nnpx vitest run --reporter=json > out.log\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"bash run-one.sh pkg", "./run-one.sh pkg", "for p in a b; do " + dir + "/run-one.sh $p /tmp/x; done"} {
		if got, _ := c.MatchDeep(cmd, dir); got != "full" {
			t.Errorf("%q: got %q", cmd, got)
		}
	}
	if got, _ := c.MatchDeep("bash missing.sh", dir); got != "" {
		t.Errorf("missing script matched %q", got)
	}
}
