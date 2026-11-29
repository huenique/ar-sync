package rt

import (
	"path/filepath"
	"testing"
)

// rawDates reads date columns as stored text (the driver would parse them).
func rawDates(t *testing.T, l *laptop, number string) string {
	t.Helper()
	var s string
	if err := l.aro.QueryRow(`SELECT D.Date||'|'||D.StockDate||'|'||D.DateCreated||'|'||D.DateUpdated||'|'||P.Date||'|'||P.DateCreated
		FROM Document D JOIN Payment P ON P.DocumentId=D.Id WHERE D.Number=?`, number).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDatesTravelAsStoredText(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	b.sell(t, "26-200-500001", 1, 1, line{"Nail 2in", 1, 10})
	mustExec(t, b.aro, "UPDATE Document SET DateUpdated='2026-11-29T10:00:00' WHERE Number='26-200-500001'") // any stored shape
	syncBoth(t, a, b)
	want, got := rawDates(t, b, "26-200-500001"), rawDates(t, a, "26-200-500001")
	if got != want {
		t.Fatalf("dates changed in transit:\n office %s\n till   %s", want, got)
	}
}

func TestReconcileKeepsDateText(t *testing.T) {
	r := newRecon(t)
	r.bro.sell(t, "26-200-000009", 1, 1, line{"Cement", 1, 260})
	want := rawDates(t, r.bro, "26-200-000009")
	_, out := r.run(true)
	m := &laptop{aro: rawOpen(t, out)}
	defer m.aro.Close()
	if got := rawDates(t, m, "26-200-000009"); got != want {
		t.Fatalf("reconcile changed dates:\n office %s\n merged %s", want, got)
	}
	_ = filepath.Base(out)
}
