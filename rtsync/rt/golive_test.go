package rt

import (
	"path/filepath"
	"strings"
	"testing"
)

// The whole go-live: the till keeps selling throughout, the office's own
// changes land once, and afterwards the two sync both ways.
func TestGoLiveWhileTillSells(t *testing.T) {
	r := newRecon(t)
	r.aro.sell(t, "26-200-000002", 1, 1, line{"Nail 2in", 1, 10})
	r.bro.sell(t, "26-200-000002", 1, 2, line{"Rebar 10mm", 3, 154}) // clashes with the till's number
	mustExec(t, r.bro.aro, "INSERT INTO Product(Name,Code,Price) VALUES('Hinge','H1',45)")
	mustExec(t, r.bro.aro, "INSERT INTO Stock(ProductId,WarehouseId,Quantity) VALUES(4,1,1)")
	r.bro.endOfDay(t)
	// An Aronium module installed only on the office laptop migrated its pos.db.
	mustExec(t, r.bro.aro, `CREATE TABLE ModX (Id INTEGER PRIMARY KEY AUTOINCREMENT, CustomerId INTEGER REFERENCES Customer (Id) ON DELETE SET NULL);
		ALTER TABLE Product ADD COLUMN ModFlag INTEGER REFERENCES Customer (Id) ON DELETE SET NULL;
		INSERT INTO Migration(Version,Description,FileName,Module,Date) VALUES('1.0','Add ModX','1_0__ModX.sql','Aronium.Pos.ModX','2026-11-27 08:31:38');`)

	rep, err := TillGoLive(ReconcileInput{Base: r.base, Mine: r.b, Theirs: r.a, Lines: r.lines,
		RestoredAt: r.restored, RenumberFrom: 500001, Accept: true}, "A")
	if err != nil || !rep.Written {
		t.Fatalf("till go-live: %v %+v", err, rep)
	}
	if len(rep.Renumbered) != 1 || !strings.HasSuffix(rep.Renumbered[0], "26-200-500001") {
		t.Fatalf("renumbered %v", rep.Renumbered)
	}
	if len(rep.SchemaAdded) != 3 {
		t.Fatalf("schema added %v", rep.SchemaAdded)
	}
	if n := count(t, r.aro.aro, "SELECT count(*) FROM sqlite_master WHERE name='Product' AND sql LIKE '%ModFlag INTEGER REFERENCES Customer (Id) ON DELETE SET NULL%'"); n != 1 {
		t.Fatal("column not added verbatim")
	}
	// A sale rung before the sidecar puts the triggers on.
	r.aro.sell(t, "26-200-000003", 1, 1, line{"Cement", 1, 260})
	a, err := Open(r.a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.InstallTriggers(); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "for-office.db")
	if err := a.CopyForPeer(copyPath); err != nil {
		t.Fatal(err)
	}
	// And one right after the copy: it must reach the office through sync.
	r.aro.sell(t, "26-200-000004", 1, 1, line{"Cement", 2, 260})

	if err := Adopt(copyPath, "B", "A"); err != nil {
		t.Fatal(err)
	}
	if err := CopyLocalTables(r.b, copyPath, []string{"ApplicationProperty", "SecurityKey"}); err != nil {
		t.Fatal(err)
	}
	if err := SetReceiptBlock(copyPath, 2026, 500001); err != nil {
		t.Fatal(err)
	}
	if err := Integrity(copyPath); err != nil {
		t.Fatal(err)
	}
	r.bro.aro.Close()
	copyFile(t, copyPath, r.b)
	b, err := Open(r.b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.InstallTriggers(); err != nil {
		t.Fatal(err)
	}
	A := &laptop{name: "A", path: r.a, eng: a, aro: r.aro.aro}
	B := &laptop{name: "B", path: r.b, eng: b, aro: rawOpen(t, r.b)}
	t.Cleanup(func() { a.Close(); b.Close(); B.aro.Close() })

	B.sell(t, "26-200-500002", 1, 1, line{"Hinge", 1, 45})
	syncBoth(t, A, B)
	syncBoth(t, A, B)
	checkSame(t, A, B)
	da, _ := Digest(r.a)
	db, _ := Digest(r.b)
	if da["all"] != db["all"] {
		t.Fatalf("digests differ\n%v\n%v", da, db)
	}
	// Each sale exactly once: base 1, till 3, office 2.
	if n := count(t, A.aro, "SELECT count(*) FROM Document"); n != 6 {
		t.Fatalf("documents %d, want 6", n)
	}
	if n := count(t, A.aro, "SELECT count(*) FROM Document WHERE Number='26-200-500001' AND InternalNote LIKE 'Original receipt no. 26-200-000002%'"); n != 1 {
		t.Fatal("renumbered receipt or its note missing")
	}
	// Stock: cement 20-1-2 = 17; rebar 50-3 = 47; hinge 1-1 = 0; nails 100-5-1 = 94.
	for name, q := range map[string]float64{"Cement": 17, "Rebar 10mm": 47, "Hinge": 0, "Nail 2in": 94} {
		var got float64
		A.aro.QueryRow("SELECT SUM(S.Quantity) FROM Stock S JOIN Product P ON P.Id=S.ProductId WHERE P.Name=?", name).Scan(&got)
		if got != q {
			t.Errorf("stock %s = %g, want %g", name, got, q)
		}
	}
	var next int64
	B.aro.QueryRow("SELECT Value FROM Counter WHERE Name='Document.200.2026'").Scan(&next)
	if next < 500001 {
		t.Fatalf("office counter %d", next)
	}
}
