package rt

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recon builds base, till (A) and office (B) files from the test seed. The
// base gets one sale, then both laptops start from it.
type recon struct {
	base, a, b string
	aro, bro   *laptop
	restored   time.Time
	lines      map[string]int64
	t          *testing.T
}

func newRecon(t *testing.T) *recon {
	t.Helper()
	dir := t.TempDir()
	r := &recon{t: t, base: newSeedFile(t)}
	bl := &laptop{name: "base", path: r.base, aro: rawOpen(t, r.base)}
	bl.sell(t, "26-200-000001", 1, 1, line{"Nail 2in", 5, 10})
	mustExec(t, bl.aro, "INSERT INTO Payment (DocumentId, PaymentTypeId, Amount, RoundingAdjustment, Date, UserId, DateCreated) VALUES (1,2,1,0,'2026-11-19 00:00:00',1,'2026-11-19 10:00:00')")
	bl.aro.Close()
	r.a, r.b = filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db")
	copyFile(t, r.base, r.a)
	copyFile(t, r.base, r.b)
	r.aro = &laptop{name: "A", path: r.a, aro: rawOpen(t, r.a)}
	r.bro = &laptop{name: "B", path: r.b, aro: rawOpen(t, r.b)}
	t.Cleanup(func() { r.aro.aro.Close(); r.bro.aro.Close() })
	b := rawOpen(t, r.base)
	r.lines = map[string]int64{}
	for _, tb := range []string{"Document", "DocumentItem", "Payment", "Product", "Customer"} {
		r.lines[tb] = count(t, b, "SELECT IFNULL(max(Id),0) FROM "+tb)
	}
	b.Close()
	time.Sleep(1100 * time.Millisecond) // dates are to the second
	r.restored = time.Now()
	time.Sleep(1100 * time.Millisecond)
	return r
}

func (r *recon) run(accept bool) (*ReconcileReport, string) {
	r.t.Helper()
	out := filepath.Join(r.t.TempDir(), "merged.db")
	rep, err := Reconcile(ReconcileInput{Base: r.base, Mine: r.b, Theirs: r.a, Out: out, Lines: r.lines,
		RestoredAt: r.restored, Node: "office", Accept: accept})
	if err != nil {
		r.t.Fatal(err)
	}
	return rep, out
}

func TestReconcileOfficeSalesAndProductLandOnTill(t *testing.T) {
	r := newRecon(t)
	// The till sells twice; the office sells twice with the same Ids, adds a
	// product and sells it, and closes its register (Z) — like Nov 27-28.
	r.aro.sell(t, "26-200-000002", 1, 1, line{"Nail 2in", 1, 10})
	r.aro.sell(t, "26-200-000003", 1, 1, line{"Cement", 2, 260})
	r.bro.sell(t, "26-200-000002", 1, 2, line{"Rebar 10mm", 3, 154})
	mustExec(t, r.bro.aro, "INSERT INTO Product(Name,Code,Price) VALUES('Hinge','H1',45)")
	mustExec(t, r.bro.aro, "INSERT INTO Stock(ProductId,WarehouseId,Quantity) VALUES(4,1,1)")
	r.bro.sell(t, "26-200-000003", 1, 1, line{"Hinge", 1, 45})
	r.bro.endOfDay(t)

	rep, out := r.run(true)
	if !rep.Written || hasFail(rep.Checks) {
		t.Fatalf("not written: %+v", rep)
	}
	if rep.Inserts["Document"] != 2 || rep.Inserts["Product"] != 1 || rep.Inserts["Payment"] != 2 {
		t.Fatalf("inserts %v", rep.Inserts)
	}
	if len(rep.Updates) != 0 {
		t.Fatalf("Z report on the office laptop must not count as edits: %v", rep.Updates)
	}
	m := rawOpen(t, out)
	defer m.Close()
	if n := count(t, m, "SELECT count(*) FROM Document"); n != 5 {
		t.Fatalf("documents %d, want 5", n)
	}
	// The office's Hinge sale points at the copied Hinge, not at some till product 4.
	if n := count(t, m, "SELECT count(*) FROM DocumentItem I JOIN Product P ON P.Id=I.ProductId WHERE P.Name='Hinge'"); n != 1 {
		t.Fatalf("hinge lines %d", n)
	}
	// Stock: base 100/50/20; nails -5 at base, -1 till; rebar -3 office; cement -2 till; hinge 1-1.
	want := map[string]float64{"Nail 2in": 94, "Rebar 10mm": 47, "Cement": 18, "Hinge": 0}
	for name, q := range want {
		var got float64
		m.QueryRow("SELECT SUM(S.Quantity) FROM Stock S JOIN Product P ON P.Id=S.ProductId WHERE P.Name=?", name).Scan(&got)
		if got != q {
			t.Errorf("stock %s = %g, want %g", name, got, q)
		}
	}
	// Office sales land outside any till Z, and no sync tables are left.
	if n := count(t, m, "SELECT count(*) FROM Payment WHERE ZReportId IS NOT NULL"); n != 0 {
		t.Fatalf("office Z leaked into the till: %d", n)
	}
	if n := count(t, m, "SELECT count(*) FROM sqlite_master WHERE name LIKE '\\_rt\\_%' ESCAPE '\\'"); n != 0 {
		t.Fatalf("%d _rt_ objects left", n)
	}
	if !strings.Contains(strings.Join(rep.Items, "\n"), "receipt numbers") {
		t.Fatalf("receipt number clash not listed: %v", rep.Items)
	}
}

func TestReconcileEditsThreeWay(t *testing.T) {
	r := newRecon(t)
	mustExec(t, r.bro.aro, "UPDATE Product SET Name='Rebar 10mm x 6m' WHERE Id=2") // office only
	mustExec(t, r.aro.aro, "UPDATE Product SET Price=12 WHERE Id=1")               // till only
	mustExec(t, r.aro.aro, "UPDATE Product SET Price=270 WHERE Id=3")              // both, different
	mustExec(t, r.bro.aro, "UPDATE Product SET Price=275 WHERE Id=3")
	mustExec(t, r.aro.aro, "DELETE FROM Payment WHERE Id=2") // till deleted the old payment

	rep, _ := r.run(false)
	if rep.Written {
		t.Fatal("written without a person reading the list")
	}
	all := strings.Join(rep.Items, "\n")
	if !strings.Contains(all, "Product 3 column Price") {
		t.Fatalf("both-sides edit not listed: %v", rep.Items)
	}
	if rep.GoneOnTill["Payment"] != 1 {
		t.Fatalf("till's delete: %v", rep.GoneOnTill)
	}
	rep, out := r.run(true)
	m := rawOpen(t, out)
	defer m.Close()
	var name string
	var p1, p3 float64
	m.QueryRow("SELECT Name FROM Product WHERE Id=2").Scan(&name)
	m.QueryRow("SELECT Price FROM Product WHERE Id=1").Scan(&p1)
	m.QueryRow("SELECT Price FROM Product WHERE Id=3").Scan(&p3)
	if name != "Rebar 10mm x 6m" || p1 != 12 || p3 != 270 {
		t.Fatalf("got name %q p1 %g p3 %g (%+v)", name, p1, p3, rep)
	}
	if n := count(t, m, "SELECT count(*) FROM Payment WHERE Id=2"); n != 0 {
		t.Fatal("payment the till deleted came back")
	}
}

func TestReconcileOfficeDeleteIsListedNotApplied(t *testing.T) {
	r := newRecon(t)
	mustExec(t, r.bro.aro, "DELETE FROM Barcode") // nothing
	mustExec(t, r.bro.aro, "UPDATE Product SET IsEnabled=1 WHERE Id=1")
	mustExec(t, r.bro.aro, "INSERT INTO Customer(Name) VALUES('New')")
	mustExec(t, r.bro.aro, "DELETE FROM Customer WHERE Id=2")
	mustExec(t, r.bro.aro, "INSERT INTO Customer(Name) VALUES('Newer')")
	mustExec(t, r.bro.aro, "DELETE FROM Payment WHERE Id=2")
	rep, _ := r.run(false)
	if !strings.Contains(strings.Join(rep.Items, "\n"), "Payment: 1 row(s) deleted on the office laptop") {
		t.Fatalf("office delete not listed: %v", rep.Items)
	}
	if rep.Inserts["Customer"] != 1 {
		t.Fatalf("customer inserts %v", rep.Inserts)
	}
}

func TestReconcileDirectStockEditGoesToHand(t *testing.T) {
	r := newRecon(t)
	mustExec(t, r.bro.aro, "UPDATE Stock SET Quantity=Quantity+7 WHERE ProductId=3")
	rep, _ := r.run(false)
	if len(rep.StockByHand) != 1 || rep.Written {
		t.Fatalf("direct stock edit: %+v", rep)
	}
}

func TestReconcileOlderBaseStillSafe(t *testing.T) {
	r := newRecon(t)
	// The till sold before the restore; the office got it by restore. Base is
	// older than the restore, so its lines come from the stamp.
	old := filepath.Join(t.TempDir(), "old.db")
	copyFile(t, r.base, old)
	r.aro.sell(t, "26-200-000002", 1, 1, line{"Cement", 1, 260})
	r.bro.aro.Close() // the office is restored from the till's copy
	copyFile(t, r.a, r.b)
	r.bro.aro = rawOpen(t, r.b)
	r.lines["Document"]++
	r.lines["DocumentItem"]++
	r.lines["Payment"]++
	r.restored = time.Now()
	time.Sleep(1100 * time.Millisecond)
	r.bro.sell(t, "26-200-000003", 1, 1, line{"Cement", 2, 260})
	r.base = old
	rep, out := r.run(false)
	if rep.BaseExact || !rep.Written || len(rep.StockByHand) != 0 {
		t.Fatalf("%+v", rep)
	}
	m := rawOpen(t, out)
	defer m.Close()
	var q float64
	m.QueryRow("SELECT Quantity FROM Stock WHERE ProductId=3").Scan(&q)
	if q != 17 {
		t.Fatalf("cement %g, want 17 (20-1-2)", q)
	}
}
