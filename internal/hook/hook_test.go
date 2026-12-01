package hook

import "testing"

func TestWrap(t *testing.T) {
	cases := map[string]string{
		"pnpm test":                   "tlock run --class full --agent main -- pnpm test",
		"cd a && pnpm test | tail -5": "tlock run --class full --agent main -- bash -c 'cd a && pnpm test | tail -5'",
		"npx jest -t 'it's'":          `tlock run --class full --agent main -- bash -c 'npx jest -t '\''it'\''s'\'''`,
		"CI=1 pnpm test":              "tlock run --class full --agent main -- bash -c 'CI=1 pnpm test'",
	}
	for in, want := range cases {
		if got := Wrap(in, "main", "full"); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
}
