package rt

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Duplicate deliveries: the same purchase document entered on both laptops.
//
// Strong match (reversed automatically), all of:
//   - both are purchase documents (DocumentCategory 1), one made here and one
//     received from the other laptop, neither already paired;
//   - same supplier (Document.CustomerId, both empty counts as the same);
//   - exactly the same lines: the same products with the same quantities
//     (as a multiset; order and prices do not matter);
//   - the same supplier reference number (ReferenceDocumentNumber) when both
//     have one, otherwise the same document date (Document.Date, the day);
//   - entered (DateCreated) within 24 hours of each other.
//
// Only the laptop holding the later-entered one acts (both laptops see the
// same two DateCreated values, ties broken by node name), so it is reversed
// once. The reversal is a "Loss and damage" document with the same lines,
// pointing at the duplicate by number: visible in Aronium's documents, and
// undone by deleting it there (Aronium 1.52.2 reverses a deleted document's
// stock; checked 2026-11-29). Nothing is deleted. Anything weaker stays the
// double-entry warning.

const dupDeliveryDDL = `CREATE TABLE IF NOT EXISTS _rt_dupdoc(own INTEGER NOT NULL, peer INTEGER NOT NULL, fix INTEGER, at INTEGER NOT NULL, PRIMARY KEY(own, peer));`

type deliveryDoc struct {
	id                  int64
	number, ref, date   string
	created             string
	supplier            sql.NullInt64
	userID, warehouseID int64
	total               float64
	lines               string // canonical multiset of product:qty
}

// ReverseDuplicateDeliveries finds strong matches and reverses the ones this
// laptop must. block > 0 numbers its correction documents from block+1 (the
// office laptop's receipt block). Returns notices for the shop.
func (d *DB) ReverseDuplicateDeliveries(block int64) ([]string, error) {
	node, err := d.Node()
	if err != nil {
		return nil, err
	}
	if _, err := d.exec(dupDeliveryDDL); err != nil {
		return nil, err
	}
	peer, _ := d.GetMeta("peer_node")
	docs, err := d.recentDeliveries()
	if err != nil || len(docs) == 0 {
		return nil, err
	}
	var own, theirs []deliveryDoc
	for _, doc := range docs {
		g, err := d.gidOf("Document", doc.id)
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(g, node+":"):
			own = append(own, doc)
		case !strings.HasPrefix(g, "seed:"):
			theirs = append(theirs, doc)
			if peer == "" {
				peer = g[:strings.LastIndexByte(g, ':')]
			}
		}
	}
	var notices []string
	for _, o := range own {
		for _, p := range theirs {
			level := matchLevel(o, p)
			if level == 0 || d.paired(o.id) || d.paired(p.id) {
				continue
			}
			if level == 1 {
				notices = append(notices, fmt.Sprintf("Possible duplicate delivery: %s and %s (same supplier, items and date, entered on both laptops). Check and remove one if it was entered twice.", o.number, p.number))
				d.exec("INSERT OR IGNORE INTO _rt_dupdoc(own,peer,fix,at) VALUES(?,?,NULL,?)", o.id, p.id, time.Now().Unix())
				break
			}
			ownLater := o.created > p.created || (o.created == p.created && node > peer)
			var fix sql.NullInt64
			if ownLater {
				id, num, err := d.reverseDelivery(o, p, block)
				if err != nil {
					return notices, err
				}
				fix = sql.NullInt64{Int64: id, Valid: true}
				notices = append(notices, fmt.Sprintf("Delivery %s was entered on both laptops (also %s). This copy was reversed with Loss and damage document %s. To undo, delete it in Management > Documents: Aronium puts the stock back.", o.number, p.number, num))
			}
			d.exec("INSERT OR IGNORE INTO _rt_dupdoc(own,peer,fix,at) VALUES(?,?,?,?)", o.id, p.id, fix, time.Now().Unix())
			break
		}
	}
	return notices, nil
}

func (d *DB) paired(id int64) bool {
	var n int
	d.one("SELECT count(*) FROM _rt_dupdoc WHERE own=? OR peer=?", id, id).Scan(&n)
	return n > 0
}

// matchLevel: 2 strong (reverse), 1 likely (warn only), 0 no match.
// Strong: same supplier and lines, and either the same reference number and
// entered within 24 h, or (no reference on one side) the same date and
// entered within 2 h. Same date within 24 h without a reference: warn.
func matchLevel(a, b deliveryDoc) int {
	if a.supplier != b.supplier || a.lines == "" || a.lines != b.lines {
		return 0
	}
	ta, ea := parseAroniumTime(a.created)
	tb, eb := parseAroniumTime(b.created)
	if ea != nil || eb != nil {
		return 0
	}
	gap := math.Abs(ta.Sub(tb).Hours())
	if a.ref != "" && b.ref != "" {
		if a.ref == b.ref && gap <= 24 {
			return 2
		}
		return 0
	}
	if dayOf(a.date) != dayOf(b.date) || gap > 24 {
		return 0
	}
	if gap <= 2 {
		return 2
	}
	return 1
}

func dayOf(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

func parseAroniumTime(s string) (time.Time, error) {
	for _, f := range []string{"2006-01-02 15:04:05.9999999", "2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00", "2006-01-02"} {
		if t, err := time.ParseInLocation(f, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

func (d *DB) recentDeliveries() ([]deliveryDoc, error) {
	since := time.Now().Add(-48 * time.Hour).Format("2006-01-02 15:04:05")
	rows, err := d.query(`SELECT D.Id, D.Number, IFNULL(D.ReferenceDocumentNumber,''), CAST(D.Date AS TEXT), CAST(D.DateCreated AS TEXT),
		D.CustomerId, D.UserId, D.WarehouseId, D.Total
		FROM Document D JOIN DocumentType T ON T.Id=D.DocumentTypeId
		WHERE T.DocumentCategoryId=1 AND D.DateCreated >= ?`, since)
	if err != nil {
		return nil, err
	}
	var out []deliveryDoc
	for rows.Next() {
		var x deliveryDoc
		var total sql.NullFloat64
		if err := rows.Scan(&x.id, &x.number, &x.ref, &x.date, &x.created, &x.supplier, &x.userID, &x.warehouseID, &total); err != nil {
			rows.Close()
			return nil, err
		}
		x.ref = strings.TrimSpace(x.ref)
		x.total = total.Float64
		out = append(out, x)
	}
	rows.Close()
	for i := range out {
		lr, err := d.query("SELECT ProductId, Quantity FROM DocumentItem WHERE DocumentId=?", out[i].id)
		if err != nil {
			return nil, err
		}
		var ls []string
		for lr.Next() {
			var pid int64
			var q float64
			lr.Scan(&pid, &q)
			ls = append(ls, fmt.Sprintf("%d:%s", pid, strconv.FormatFloat(math.Round(q*1e6)/1e6, 'f', -1, 64)))
		}
		lr.Close()
		sort.Strings(ls)
		out[i].lines = strings.Join(ls, ",")
	}
	return out, nil
}

// reverseDelivery writes the Loss and damage document for o, logged as this
// laptop's own change (triggers, no echo flag) so it reaches the other laptop.
func (d *DB) reverseDelivery(o, p deliveryDoc, block int64) (int64, string, error) {
	var lossType sql.NullInt64
	d.one("SELECT Id FROM DocumentType WHERE Code='400'").Scan(&lossType)
	if !lossType.Valid {
		d.one("SELECT Id FROM DocumentType WHERE DocumentCategoryId=4 AND StockDirection=2 ORDER BY Id LIMIT 1").Scan(&lossType)
	}
	if !lossType.Valid {
		return 0, "", fmt.Errorf("no Loss and damage document type")
	}
	var code string
	d.one("SELECT Code FROM DocumentType WHERE Id=?", lossType.Int64).Scan(&code)
	now := time.Now()
	counter := fmt.Sprintf("Document.%s.%d", code, now.Year())
	if err := d.begin(false); err != nil {
		return 0, "", err
	}
	fail := func(err error) (int64, string, error) { d.rollback(); return 0, "", err }
	var cur sql.NullInt64
	d.one("SELECT Value FROM Counter WHERE Name=?", counter).Scan(&cur)
	next := cur.Int64 + 1
	if block > 0 && next <= block {
		next = block + 1
	}
	num := fmt.Sprintf("%02d-%s-%06d", now.Year()%100, code, next)
	stamp := now.Format("2006-01-02 15:04:05.0000000")
	note := fmt.Sprintf("Aronium Sync: delivery %s was also entered on the other laptop (%s). This reverses the second copy. To undo, delete this document in Management > Documents: Aronium puts the stock back.", o.number, p.number)
	// Aronium sets every date column (it crashes reading a NULL DueDate) and
	// writes them as text in this shape.
	day := now.Format("2006-01-02") + " 00:00:00"
	r, err := d.exec(`INSERT INTO Document (Number, UserId, CustomerId, Date, DueDate, StockDate, Total, DocumentTypeId, WarehouseId,
		ReferenceDocumentNumber, DateCreated, DateUpdated, InternalNote, Note)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, num, o.userID, o.supplier, day, day, stamp, o.total,
		lossType.Int64, o.warehouseID, o.number, stamp, stamp, note, note)
	if err != nil {
		return fail(err)
	}
	fix, _ := r.LastInsertId()
	if _, err := d.exec(`INSERT INTO DocumentItem (DocumentId, ProductId, Quantity, ExpectedQuantity, PriceBeforeTax, Price, Discount, DiscountType,
		ProductCost, PriceBeforeTaxAfterDiscount, PriceAfterDiscount, Total, TotalAfterDocumentDiscount, DiscountApplyRule)
		SELECT ?, ProductId, Quantity, 0, PriceBeforeTax, Price, Discount, DiscountType, ProductCost, PriceBeforeTaxAfterDiscount,
		PriceAfterDiscount, Total, TotalAfterDocumentDiscount, DiscountApplyRule FROM DocumentItem WHERE DocumentId=?`, fix, o.id); err != nil {
		return fail(err)
	}
	rows, err := d.query("SELECT ProductId, Quantity FROM DocumentItem WHERE DocumentId=?", o.id)
	if err != nil {
		return fail(err)
	}
	type line struct {
		pid int64
		q   float64
	}
	var ls []line
	for rows.Next() {
		var l line
		rows.Scan(&l.pid, &l.q)
		ls = append(ls, l)
	}
	rows.Close()
	for _, l := range ls {
		res, err := d.exec("UPDATE Stock SET Quantity = Quantity - ? WHERE ProductId=? AND WarehouseId=?", l.q, l.pid, o.warehouseID)
		if err != nil {
			return fail(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := d.exec("INSERT INTO Stock(ProductId,WarehouseId,Quantity) VALUES(?,?,?)", l.pid, o.warehouseID, -l.q); err != nil {
				return fail(err)
			}
		}
	}
	if _, err := d.exec("INSERT OR REPLACE INTO Counter(Name,Value) VALUES(?,?)", counter, next); err != nil {
		return fail(err)
	}
	if err := d.commit(); err != nil {
		return 0, "", err
	}
	return fix, num, nil
}
