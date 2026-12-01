package queue

import "testing"

func TestAdmission(t *testing.T) {
	t.Setenv("TLOCK_DIR", t.TempDir())
	const G = 1 << 30
	a, _ := Enqueue(Ticket{Class: "e2e", Reserve: 12 * G})
	b, _ := Enqueue(Ticket{Class: "unit", Reserve: 4 * G})
	c, _ := Enqueue(Ticket{Class: "unit", Reserve: 4 * G})
	admitted := func(h *Held) bool {
		ts, err := List()
		if err != nil {
			t.Fatal(err)
		}
		ok, _ := Admitted(ts, h.Ticket.Seq, 12*G)
		return ok
	}
	if !admitted(a) || admitted(b) || admitted(c) {
		t.Fatal("only the first ticket should be admitted")
	}
	a.Release()
	if !admitted(b) || !admitted(c) {
		t.Fatal("both small tickets should fit once the big one is gone")
	}
	d, _ := Enqueue(Ticket{Class: "e2e", Reserve: 12 * G})
	e, _ := Enqueue(Ticket{Class: "unit", Reserve: 4 * G})
	if admitted(d) || admitted(e) {
		t.Fatal("a small ticket must not overtake a waiting big one")
	}
	b.File().Close()
	c.Release()
	if !admitted(d) {
		t.Fatal("a ticket whose owner died should be reaped")
	}
}
