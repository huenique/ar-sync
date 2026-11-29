package rt

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestGoLiveTiming measures how long each go-live step holds the till's
// database, on a real-size copy (RTSYNC_TIMING=path to a pos.db copy).
// Prints durations only.
func TestGoLiveTiming(t *testing.T) {
	src := os.Getenv("RTSYNC_TIMING")
	if src == "" {
		t.Skip("set RTSYNC_TIMING to a pos.db copy")
	}
	dir := t.TempDir()
	base, office, till := filepath.Join(dir, "base.db"), filepath.Join(dir, "office.db"), filepath.Join(dir, "till.db")
	for _, p := range []string{base, office, till} {
		copyFile(t, src, p)
	}
	lines := map[string]int64{}
	b := rawOpen(t, base)
	for _, tb := range []string{"Document", "DocumentItem", "Payment", "Product", "Customer"} {
		lines[tb] = count(t, b, "SELECT IFNULL(max(Id),0) FROM "+tb)
	}
	b.Close()
	o := rawOpen(t, office)
	mustExec(t, o, `INSERT INTO Document (Number,UserId,CustomerId,Date,DueDate,StockDate,Total,DocumentTypeId,WarehouseId,DateCreated,DateUpdated)
		SELECT Number||'x',UserId,CustomerId,Date,DueDate,StockDate,Total,DocumentTypeId,WarehouseId,DateCreated,DateUpdated FROM Document ORDER BY Id DESC LIMIT 3`)
	o.Close()
	tm := func(name string, f func() error) {
		t0 := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%-28s %v", name, time.Since(t0).Round(time.Millisecond))
	}
	tm("backup (read)", func() error { return BackupTo(till, filepath.Join(dir, "bk.db")) })
	tm("align schema (write)", func() error { _, err := AlignSchema(till, office); return err })
	in := ReconcileInput{Base: base, Mine: office, Theirs: till, Lines: lines, Node: "office", Accept: true, DryRun: true}
	tm("plan (reads)", func() error { _, _, err := planReconcile(in); return err })
	plan, _, err := planReconcile(in)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(till)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.ensureMeta()
	tm("seed+apply+snapshot (write)", func() error {
		if err := d.begin(true); err != nil {
			return err
		}
		if _, err := d.seedApplyTx("A", "office", plan.changes); err != nil {
			d.rollback()
			return err
		}
		return d.commit()
	})
	tm("triggers on (write)", func() error { _, err := d.InstallTriggers(); return err })
	tm("copy for office (read)", func() error { return d.CopyForPeer(filepath.Join(dir, "copy.db")) })
	tm("digest (reads)", func() error { _, err := Digest(till); return err })
	var docs, items int64
	d.one("SELECT count(*) FROM Document").Scan(&docs)
	d.one("SELECT count(*) FROM DocumentItem").Scan(&items)
	t.Logf("size: %d documents, %d lines", docs, items)
}
