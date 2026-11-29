package rt

import (
	"strings"
	"testing"
	"time"
)

// Document types in the test seed (Aronium's defaults).
const (
	docPurchase  = 1
	docInventory = 3
)

// stockDoc writes a purchase or inventory count the way Aronium does: the
// document, its line, then the stock change, in one transaction.
func (l *laptop) stockDoc(t *testing.T, docType int, number string, pid int64, delta float64) {
	t.Helper()
	tx, err := l.aro.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now().Format("2006-01-02 15:04:05.0000000")
	day := time.Now().Format("2006-01-02") + " 00:00:00"
	r, err := tx.Exec(`INSERT INTO Document (Number, UserId, Date, StockDate, Total, DateCreated, DateUpdated, DocumentTypeId, WarehouseId)
		VALUES (?,1,?,?,0,?,?,?,1)`, number, day, now, now, now, docType)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := r.LastInsertId()
	if _, err := tx.Exec(`INSERT INTO DocumentItem (DocumentId, ProductId, Quantity, Price) VALUES (?,?,?,0)`, doc, pid, delta); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE Stock SET Quantity = Quantity + ? WHERE ProductId=? AND WarehouseId=1", delta, pid); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func (l *laptop) notices(t *testing.T) []string {
	t.Helper()
	ns, err := l.eng.TakeNotices()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range ns {
		if n.Kind != "double-entry" {
			t.Fatalf("notice kind %q", n.Kind)
		}
		out = append(out, n.Text)
	}
	return out
}

func stockOf(t *testing.T, l *laptop, pid int64) float64 {
	t.Helper()
	var q float64
	if err := l.aro.QueryRow("SELECT Quantity FROM Stock WHERE ProductId=? AND WarehouseId=1", pid).Scan(&q); err != nil {
		t.Fatal(err)
	}
	return q
}

// stamp makes a laptop give its pending changes their clock (the peer's next
// pull does this), so a test can move them back in time.
func (l *laptop) stamp(t *testing.T) {
	t.Helper()
	if _, err := l.eng.Extract(l.sent, 1); err != nil {
		t.Fatal(err)
	}
}

func backdate(t *testing.T, l *laptop, d time.Duration) {
	t.Helper()
	l.stamp(t)
	mustExec(t, l.aro, "UPDATE _rt_log SET hlc = hlc - ? WHERE tbl='Stock'", int64(d/time.Millisecond)<<hlcShift)
}

const nailWarn = "Possible double entry: Nail 2in +2 was entered on both laptops. Check stock."

func wantNotices(t *testing.T, l *laptop, want ...string) {
	t.Helper()
	got := l.notices(t)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s notices:\n got %q\nwant %q", l.name, got, want)
	}
}

func TestDupStockBothAtOnce(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a, nailWarn)
	wantNotices(t, b, nailWarn)
	// Applied anyway: nothing is undone or blocked.
	if q := stockOf(t, a, 1); q != 104 {
		t.Fatalf("stock %v, want 104", q)
	}
	checkSame(t, a, b)
}

func TestDupStockOneAfterTheOther(t *testing.T) {
	// B's entry reaches A before A enters the same delivery: A must still
	// warn (it finds B's change when its own is stamped), and so must B.
	a, b := newPair(t, newSeedFile(t))
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	syncBoth(t, a, b)
	wantNotices(t, a, nailWarn)
	wantNotices(t, b, nailWarn)
	// Nothing more on later passes.
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	checkSame(t, a, b)
}

func TestDupStockCountAndManualEdit(t *testing.T) {
	// A stock count travels as "set to": it is not a double entry. A direct
	// edit entered after the count is added on top of it, on both laptops.
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, docInventory, "26-300-000001", 2, -3) // counted 47
	time.Sleep(5 * time.Millisecond)
	mustExec(t, b.aro, "UPDATE Stock SET Quantity = Quantity - 3 WHERE ProductId=2")
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	if qa, qb := stockOf(t, a, 2), stockOf(t, b, 2); qa != 44 || qb != 44 {
		t.Fatalf("stock A %v B %v, want 44 on both", qa, qb)
	}
}

// count sets a product's stock the way an inventory count does.
func (l *laptop) count(t *testing.T, number string, pid int64, qty float64) {
	t.Helper()
	now := time.Now().Format("2006-01-02 15:04:05.0000000")
	tx, _ := l.aro.Begin()
	defer tx.Rollback()
	r, err := tx.Exec(`INSERT INTO Document (Number, UserId, Date, StockDate, Total, DateCreated, DateUpdated, DocumentTypeId, WarehouseId)
		VALUES (?,1,?,?,0,?,?,?,1)`, number, now, now, now, now, docInventory)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := r.LastInsertId()
	tx.Exec(`INSERT INTO DocumentItem (DocumentId, ProductId, Quantity, Price) VALUES (?,?,?,0)`, doc, pid, qty)
	tx.Exec("UPDATE Stock SET Quantity = ? WHERE ProductId=? AND WarehouseId=1", qty, pid)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestStockCountBothLaptopsConverge(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	// Both count the same item (50 on the shelf... 47 after a breakage).
	a.count(t, "26-300-000001", 2, 47)
	time.Sleep(5 * time.Millisecond)
	b.count(t, "26-300-500001", 2, 47)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	if qa, qb := stockOf(t, a, 2), stockOf(t, b, 2); qa != 47 || qb != 47 {
		t.Fatalf("both counted 47: A %v B %v", qa, qb)
	}
	wantNotices(t, a)
	wantNotices(t, b)
}

func TestStockCountKeepsLaterSalesDropsEarlierOnes(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	b.sell(t, "26-200-500001", 1, 1, line{"Rebar 10mm", 1, 154}) // before the count: already on the shelf count
	time.Sleep(5 * time.Millisecond)
	a.count(t, "26-300-000001", 2, 40)
	time.Sleep(5 * time.Millisecond)
	b.sell(t, "26-200-500002", 1, 1, line{"Rebar 10mm", 2, 154}) // after the count
	a.sell(t, "26-200-000001", 1, 1, line{"Rebar 10mm", 1, 154}) // after the count, on the till
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	if qa, qb := stockOf(t, a, 2), stockOf(t, b, 2); qa != 37 || qb != 37 {
		t.Fatalf("stock A %v B %v, want 37 (40 counted, then -2 and -1)", qa, qb)
	}
}

func TestDupStockOutsideWindow(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	backdate(t, b, 11*time.Minute)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	if q := stockOf(t, b, 1); q != 104 {
		t.Fatalf("stock %v, want 104", q)
	}
	// B's old entry already on A when A enters the same thing.
	b.stockDoc(t, docPurchase, "26-100-500002", 2, 3)
	backdate(t, b, 11*time.Minute)
	syncBoth(t, a, b)
	a.stockDoc(t, docPurchase, "26-100-000002", 2, 3)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
}

func TestDupStockWindowConfigurable(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	a.eng.SetDupWindow(20 * time.Minute)
	b.eng.SetDupWindow(20 * time.Minute)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	backdate(t, b, 11*time.Minute)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	syncBoth(t, a, b)
	wantNotices(t, a, nailWarn)
	wantNotices(t, b, nailWarn)
}

func TestDupStockDifferentQuantity(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 3)
	// Same size, opposite sign, is a different change too.
	a.stockDoc(t, docPurchase, "26-100-000002", 3, 5)
	mustExec(t, b.aro, "UPDATE Stock SET Quantity = Quantity - 5 WHERE ProductId=3")
	// Same quantity, different product.
	a.stockDoc(t, docPurchase, "26-100-000003", 2, 7)
	mustExec(t, b.aro, "UPDATE Stock SET Quantity = Quantity + 7 WHERE ProductId=1")
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	// The same, one after the other (the peer's change already here when the
	// own one is entered).
	b.stockDoc(t, docPurchase, "26-100-500002", 2, 4)
	syncBoth(t, a, b)
	a.stockDoc(t, docPurchase, "26-100-000004", 2, 6)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
}

func TestDupStockSameLaptop(t *testing.T) {
	// Two equal deliveries on one laptop are two real deliveries.
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	a.stockDoc(t, docPurchase, "26-100-000002", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	if q := stockOf(t, b, 1); q != 104 {
		t.Fatalf("stock %v, want 104", q)
	}
}

func TestDupStockEachEntryPairsOnce(t *testing.T) {
	// One delivery on A, the same delivery twice on B: one pair, one warning each.
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	b.stockDoc(t, docPurchase, "26-100-500002", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a, nailWarn)
	wantNotices(t, b, nailWarn)
}

func TestDupStockSalesIgnored(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	// Two sales of the same item, one on each laptop: normal.
	a.sell(t, "26-200-000001", 1, 1, line{"Nail 2in", 2, 10})
	b.sell(t, "26-200-500001", 1, 1, line{"Nail 2in", 2, 10})
	syncBoth(t, a, b)
	// A sale on one laptop and a loss of the same size on the other: still not
	// a double entry (only one of them is a stock entry).
	a.sell(t, "26-200-000002", 1, 1, line{"Cement", 1, 260})
	mustExec(t, b.aro, "UPDATE Stock SET Quantity = Quantity - 1 WHERE ProductId=3")
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
	if q := stockOf(t, a, 1); q != 96 {
		t.Fatalf("stock %v, want 96", q)
	}
	checkSame(t, a, b)
}

func TestDupStockRefundIgnored(t *testing.T) {
	// A refund (Sales category, type 220) puts stock back: not a delivery.
	a, b := newPair(t, newSeedFile(t))
	a.stockDoc(t, 4, "26-220-000001", 1, 2)
	b.stockDoc(t, 4, "26-220-500001", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	wantNotices(t, a)
	wantNotices(t, b)
}

func TestDupTextSafe(t *testing.T) {
	got := DupText("PVC pipe 1/2\" x 10ft\r\n\tblue", 2.5)
	want := "Possible double entry: PVC pipe 1/2'' x 10ft blue +2.5 was entered on both laptops. Check stock."
	if got != want {
		t.Fatalf("got %q", got)
	}
	if strings.ContainsAny(got, "\"\r\n\t") {
		t.Fatal("unsafe characters left")
	}
	long := DupText(strings.Repeat("x", 200), -1)
	if len(long) > 160 || !strings.Contains(long, "... -1 was") {
		t.Fatalf("long name not cut: %q", long)
	}
	if DupText("", 3) != "Possible double entry: a product +3 was entered on both laptops. Check stock." {
		t.Fatal("empty name")
	}
}

func TestDupStockQuotedNameEndToEnd(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	mustExec(t, a.aro, `UPDATE Product SET Name='PVC 1/2" elbow' WHERE Id=1`)
	syncBoth(t, a, b)
	a.stockDoc(t, docPurchase, "26-100-000001", 1, 2)
	b.stockDoc(t, docPurchase, "26-100-500001", 1, 2)
	syncBoth(t, a, b)
	syncBoth(t, a, b)
	w := "Possible double entry: PVC 1/2'' elbow +2 was entered on both laptops. Check stock."
	wantNotices(t, a, w)
	wantNotices(t, b, w)
}
