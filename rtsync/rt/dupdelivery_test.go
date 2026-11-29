package rt

import (
	"strings"
	"testing"
	"time"
)

func addLossType(t *testing.T, ls ...*laptop) {
	for _, l := range ls {
		l.eng.RemoveTriggers() // set-up rows, not shop changes
		mustExec(t, l.aro, "INSERT OR IGNORE INTO DocumentType(Id,Name,Code,DocumentCategoryId,WarehouseId,StockDirection) VALUES(5,'Loss and damage','400',4,1,2)")
		if _, err := l.eng.InstallTriggers(); err != nil {
			t.Fatal(err)
		}
	}
}

func lossDocs(t *testing.T, l *laptop) int64 {
	return count(t, l.aro, "SELECT count(*) FROM Document WHERE DocumentTypeId=5")
}

func TestDuplicateDeliveryReversedOnce(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	addLossType(t, a, b)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 12)
	time.Sleep(20 * time.Millisecond)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 12) // the same delivery, entered again on the office laptop
	syncBoth(t, a, b)
	var notes []string
	for _, l := range []*laptop{a, b} {
		n, err := l.eng.ReverseDuplicateDeliveries(0)
		if err != nil {
			t.Fatal(err)
		}
		notes = append(notes, n...)
	}
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	if len(notes) != 1 || !strings.Contains(notes[0], "26-100-500001") {
		t.Fatalf("notices %v", notes)
	}
	for _, l := range []*laptop{a, b} {
		if q := stockOf(t, l, 1); q != 112 {
			t.Fatalf("%s stock %v, want 112 (delivery of 12 counted once)", l.name, q)
		}
		if n := lossDocs(t, l); n != 1 {
			t.Fatalf("%s has %d correction documents", l.name, n)
		}
		if n := count(t, l.aro, "SELECT count(*) FROM Document WHERE Number IN ('26-100-000001','26-100-500001')"); n != 2 {
			t.Fatal("a delivery document was deleted")
		}
	}
	// Running again changes nothing.
	for _, l := range []*laptop{a, b} {
		if n, _ := l.eng.ReverseDuplicateDeliveries(0); len(n) != 0 {
			t.Fatalf("reversed twice: %v", n)
		}
	}
}

func TestWeakDeliveryMatchNotReversed(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	addLossType(t, a, b)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 12)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 12)
	mustExec(t, b.aro, "UPDATE Document SET CustomerId=1 WHERE Number='26-100-500001'") // different supplier
	b.stockDoc(t, docPurchase, "26-100-500002", 2, 5)                                   // different lines
	a.stockDoc(t, docPurchase, "26-100-000002", 2, 6)
	syncBoth(t, a, b)
	for _, l := range []*laptop{a, b} {
		if n, _ := l.eng.ReverseDuplicateDeliveries(0); len(n) != 0 {
			t.Fatalf("weak match reversed: %v", n)
		}
	}
	syncBoth(t, a, b)
	if lossDocs(t, a)+lossDocs(t, b) != 0 {
		t.Fatal("correction written for a weak match")
	}
}
