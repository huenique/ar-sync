package node

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

type toastLog struct{ texts []string }

func (c *toastLog) fn(kind, text string, buttons ...string) {
	if kind == "double-entry" {
		c.texts = append(c.texts, text)
	}
}

func TestDoubleEntryToastOnBothLaptops(t *testing.T) {
	a, b := pair(t, "")
	if a.n.cfg.DupWindowSec != 600 {
		t.Fatalf("default window %d s, want 600", a.n.cfg.DupWindowSec)
	}
	var ta, tb toastLog
	var la, lb bytes.Buffer
	a.n.Notify, b.n.Notify = ta.fn, tb.fn
	a.n.log, b.n.log = log.New(&la, "", 0), log.New(&lb, "", 0)
	ctx := context.Background()

	// The same two deliveries typed in on both laptops (direct stock edits),
	// and a sale on each, which must not warn.
	for _, s := range []*side{a, b} {
		execSQL(t, s.aro, "UPDATE Stock SET Quantity = Quantity + 2 WHERE ProductId=1")
		execSQL(t, s.aro, "UPDATE Stock SET Quantity = Quantity + 5 WHERE ProductId=2")
	}
	sale(t, a.aro, "A1", 1, 1)
	sale(t, b.aro, "B1", 1, 1)
	settle()
	for i := 0; i < 3; i++ {
		a.n.Step(ctx)
		b.n.Step(ctx)
		settle()
	}
	want := []string{
		"Possible double entry: Nail +2 was entered on both laptops. Check stock.",
		"Possible double entry: Rebar +5 was entered on both laptops. Check stock.",
	}
	for name, got := range map[string][]string{"A": ta.texts, "B": tb.texts} {
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s toasts %q, want %q (both shown, not merged by the once-per-kind limit)", name, got, want)
		}
	}
	for name, buf := range map[string]*bytes.Buffer{"A": &la, "B": &lb} {
		if !strings.Contains(buf.String(), "notice [double-entry] "+want[1]) {
			t.Fatalf("%s log has no double-entry line:\n%s", name, buf.String())
		}
	}
	// Applied anyway on both: 1000 + 2 + 2 - 1 - 1.
	if v := scalar(t, a.aro, "SELECT Quantity FROM Stock WHERE ProductId=1"); v != "1002" {
		t.Fatalf("A stock %s", v)
	}
	if v := scalar(t, b.aro, "SELECT Quantity FROM Stock WHERE ProductId=1"); v != "1002" {
		t.Fatalf("B stock %s", v)
	}
}
