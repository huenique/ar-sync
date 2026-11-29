package rt

import (
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Duplicate stock entry warning.
//
// Stock travels as deltas, so a delivery or stock count entered on both
// laptops is counted twice (8 + 2 + 2 = 12). The sync never blocks or undoes
// that; it only warns. A pair is: one stock change made here and one received
// from the peer, same product and warehouse, same signed quantity, entered
// within DupWindow of each other (by hybrid clock, i.e. entry time, not arrival
// time), and neither tied to a sales document.
//
// Each laptop finds the pair on its own, whichever entry came first:
//   - when a peer change is applied, it is compared with this laptop's own
//     recent stock changes (_rt_log);
//   - when this laptop's own new stock change is stamped, it is compared with
//     peer changes received earlier (_rt_srecv).
// So both laptops raise the warning without any extra message between them.
// Each entry is used in at most one pair. Warnings wait in _rt_notice (written
// in the same transaction, so a rolled-back batch leaves none) until the
// sidecar shows them.

// Src values on a Stock change: what caused it on the laptop that made it.
const (
	SrcOther   = ""        // delivery, stock count, loss, manual edit: checked
	SrcSale    = "sale"    // a sales document (sale or refund): never checked
	SrcCatchUp = "catchup" // net change found after triggers were off: no context, never checked
	SrcCount   = "count"   // an inventory count: travels as "set to", never checked
)

// inventoryCategory is Aronium's DocumentCategory Id for inventory counts.
const inventoryCategory = 3

// salesCategory is Aronium's DocumentCategory Id for sales documents (Sales
// 200 and Refund 220 belong to it). Aronium ships the categories with fixed
// Ids: 1 Purchase, 2 Sales, 3 Inventory, 4 Loss. Names are translated, Ids are not.
const salesCategory = 2

// DefaultDupWindow is how far apart two entries may be and still be flagged.
const DefaultDupWindow = 10 * time.Minute

const dupDDL = `
CREATE TABLE IF NOT EXISTS _rt_srecv(id INTEGER PRIMARY KEY AUTOINCREMENT, keyv TEXT NOT NULL, delta REAL NOT NULL,
  hlc INTEGER NOT NULL, matched INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS _rt_dupown(seq INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS _rt_shist(id INTEGER PRIMARY KEY AUTOINCREMENT, keyv TEXT NOT NULL, delta REAL NOT NULL,
  hlc INTEGER NOT NULL, cnt INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS _rt_shist_k ON _rt_shist(keyv, hlc);
CREATE TABLE IF NOT EXISTS _rt_notice(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL);
`

// SetDupWindow sets the duplicate-entry window (0 or less: the default).
func (d *DB) SetDupWindow(w time.Duration) { d.dupWindow = w }

func (d *DB) dupWindowMs() int64 {
	if d.dupWindow <= 0 {
		return int64(DefaultDupWindow / time.Millisecond)
	}
	return int64(d.dupWindow / time.Millisecond)
}

// hlcRange is the hlc interval whose wall time is within the window of h.
func (d *DB) hlcRange(h int64) (int64, int64) {
	ms := h >> hlcShift
	w := d.dupWindowMs()
	return (ms - w) << hlcShift, ((ms + w) << hlcShift) | (1<<hlcShift - 1)
}

// stockSrc classifies one of this laptop's own Stock log rows. A sale writes
// its DocumentItem row just before the Stock update in the same transaction,
// so the nearest earlier DocumentItem row for the same product, logged within
// a few seconds, names the document that moved the stock.
func (d *DB) stockSrc(seq, rid int64, keyv string, wall int64) string {
	if rid == 0 {
		return SrcCatchUp
	}
	pid, err := strconv.ParseInt(strings.SplitN(keyv, "|", 2)[0], 10, 64)
	if err != nil {
		return SrcOther
	}
	var cat sql.NullInt64
	err = d.one(`SELECT DT.DocumentCategoryId FROM _rt_log L
		JOIN DocumentItem DI ON DI.rowid = L.rid
		JOIN Document D ON D.Id = DI.DocumentId
		JOIN DocumentType DT ON DT.Id = D.DocumentTypeId
		WHERE L.tbl = 'DocumentItem' AND L.op IN ('I','U') AND L.seq < ? AND L.seq >= ? AND L.wall >= ? AND DI.ProductId = ?
		ORDER BY L.seq DESC LIMIT 1`, seq, seq-5000, wall-5000, pid).Scan(&cat)
	if err == nil && cat.Valid && cat.Int64 == salesCategory {
		return SrcSale
	}
	if err == nil && cat.Valid && cat.Int64 == inventoryCategory {
		return SrcCount
	}
	return SrcOther
}

func sameQty(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// checkIncomingStock runs after a peer stock change was applied here (inside
// Apply's savepoint). keys are the local ProductId, WarehouseId.
func (d *DB) checkIncomingStock(c *Change, keys []int64) error {
	if c.Src != SrcOther {
		return nil
	}
	keyv := fmt.Sprintf("%d|%d", keys[0], keys[1])
	lo, hi := d.hlcRange(c.HLC)
	rows, err := d.query(`SELECT seq, rid, wall, delta FROM _rt_log
		WHERE tbl='Stock' AND op='S' AND keyv=? AND hlc BETWEEN ? AND ?
		AND seq NOT IN (SELECT seq FROM _rt_dupown) ORDER BY seq`, keyv, lo, hi)
	if err != nil {
		return err
	}
	type cand struct {
		seq, rid, wall int64
		delta          float64
	}
	var cs []cand
	for rows.Next() {
		var x cand
		var dl sql.NullFloat64
		if err := rows.Scan(&x.seq, &x.rid, &x.wall, &dl); err != nil {
			rows.Close()
			return err
		}
		x.delta = dl.Float64
		if sameQty(x.delta, c.Delta) {
			cs = append(cs, x)
		}
	}
	rows.Close()
	for _, x := range cs {
		if d.stockSrc(x.seq, x.rid, keyv, x.wall) != SrcOther {
			continue
		}
		if _, err := d.exec("INSERT INTO _rt_dupown(seq) VALUES(?)", x.seq); err != nil {
			return err
		}
		if _, err := d.exec("INSERT INTO _rt_srecv(keyv,delta,hlc,matched) VALUES(?,?,?,1)", keyv, c.Delta, c.HLC); err != nil {
			return err
		}
		return d.addDupNotice(keys[0], c.Delta)
	}
	_, err = d.exec("INSERT INTO _rt_srecv(keyv,delta,hlc) VALUES(?,?,?)", keyv, c.Delta, c.HLC)
	return err
}

// checkOwnStock runs when one of this laptop's own stock changes is stamped:
// it may pair with a peer change that arrived before it was entered here.
func (d *DB) checkOwnStock(seq, rid int64, keyv string, delta float64, wall, h int64) error {
	if d.stockSrc(seq, rid, keyv, wall) != SrcOther {
		return nil
	}
	lo, hi := d.hlcRange(h)
	rows, err := d.query("SELECT id, delta FROM _rt_srecv WHERE matched=0 AND keyv=? AND hlc BETWEEN ? AND ? ORDER BY id", keyv, lo, hi)
	if err != nil {
		return err
	}
	var hit int64
	for rows.Next() {
		var id int64
		var dl float64
		if err := rows.Scan(&id, &dl); err != nil {
			rows.Close()
			return err
		}
		if hit == 0 && sameQty(dl, delta) {
			hit = id
		}
	}
	rows.Close()
	if hit == 0 {
		return nil
	}
	if _, err := d.exec("UPDATE _rt_srecv SET matched=1 WHERE id=?", hit); err != nil {
		return err
	}
	if _, err := d.exec("INSERT INTO _rt_dupown(seq) VALUES(?)", seq); err != nil {
		return err
	}
	pid, _ := strconv.ParseInt(strings.SplitN(keyv, "|", 2)[0], 10, 64)
	return d.addDupNotice(pid, delta)
}

// addDupNotice queues the warning. It names the product and the quantity only.
func (d *DB) addDupNotice(pid int64, delta float64) error {
	var name sql.NullString
	d.one("SELECT Name FROM Product WHERE Id=?", pid).Scan(&name)
	_, err := d.exec("INSERT INTO _rt_notice(at,kind,text) VALUES(?,?,?)", time.Now().Unix(), "double-entry", DupText(name.String, delta))
	return err
}

// DupText is the warning shown on both laptops.
func DupText(product string, delta float64) string {
	return fmt.Sprintf("Possible double entry: %s %s was entered on both laptops. Check stock.", cleanName(product), fmtQty(delta))
}

func fmtQty(q float64) string {
	q = math.Round(q*1000) / 1000
	s := strconv.FormatFloat(math.Abs(q), 'f', -1, 64)
	if q < 0 {
		return "-" + s
	}
	return "+" + s
}

// cleanName keeps a product name safe to pass on a command line to
// PowerShell: double quotes become two single quotes (PVC 1/2 inch), no control
// characters, at most 60 characters.
func cleanName(s string) string {
	s = strings.ReplaceAll(s, `"`, "''")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:57]) + "..."
	}
	if s == "" {
		s = "a product"
	}
	return s
}

// Notice is a message the sync engine wants shown on this laptop.
type Notice struct {
	Kind string
	Text string
}

// TakeNotices returns the queued notices, oldest first, and removes them.
func (d *DB) TakeNotices() ([]Notice, error) {
	rows, err := d.query("SELECT id, kind, text FROM _rt_notice ORDER BY id")
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	var out []Notice
	var last int64
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&last, &n.Kind, &n.Text); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, n)
	}
	rows.Close()
	if len(out) == 0 {
		return nil, nil
	}
	_, err = d.exec("DELETE FROM _rt_notice WHERE id <= ?", last)
	return out, err
}
