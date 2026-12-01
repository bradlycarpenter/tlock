package hook

import "testing"

func TestWrap(t *testing.T) {
	t.Setenv("SHELL", "/bin/bash")
	cases := map[string]string{
		"pnpm test":                        "tlock run --class full --agent main -- pnpm test",
		"cd a && pnpm test | tail -5":      "cd a && tlock run --class full --agent main -- bash -c 'pnpm test | tail -5'",
		"cd a && cd 'b c' && pnpm test":    "cd a && cd 'b c' && tlock run --class full --agent main -- pnpm test",
		"cd $(git rev-parse) && pnpm test": "tlock run --class full --agent main -- bash -c 'cd $(git rev-parse) && pnpm test'",
		"npx jest -t 'it's'":               `tlock run --class full --agent main -- bash -c 'npx jest -t '\''it'\''s'\'''`,
		"CI=1 pnpm test":                   "tlock run --class full --agent main -- bash -c 'CI=1 pnpm test'",
	}
	for in, want := range cases {
		if got := Wrap(in, "main", "full"); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
	t.Setenv("SHELL", "/usr/bin/zsh")
	if got, want := Wrap("pnpm test | tail", "main", "full"), "tlock run --class full --agent main -- zsh -c 'pnpm test | tail'"; got != want {
		t.Errorf("zsh: got %s", got)
	}
}

func TestAlreadyWrapped(t *testing.T) {
	cases := map[string]bool{
		"tlock run -- pnpm test":                      true,
		"cd a && tlock run --class full -- pnpm test": true,
		"~/.local/bin/tlock run -- go test ./...":     true,
		"cd tlock && go test ./...":                   false,
		"go test ./... 2>&1 | grep tlock":             false,
		"tlock status":                                false,
	}
	for cmd, want := range cases {
		if got := alreadyWrapped(cmd); got != want {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
}
