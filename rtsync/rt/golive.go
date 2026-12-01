package rt

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Going live without closing the till.
//
//  1. TillGoLive, on the till while Aronium may be selling: plan the office's
//     own changes against the live pos.db (read only), then in one short
//     transaction seed, apply them and snapshot. Then the triggers go on (the
//     catch-up logs any sale rung meanwhile) and CopyForPeer takes a
//     consistent copy: its data and its _rt_log agree.
//  2. Adopt, on the office laptop with Aronium closed there: the copy becomes
//     the office's pos.db. Its log tells how far the office already has the
//     till's changes; rows the till made after seeding keep the till's gids.

// TillGoLive reconciles the office's changes into the live till database and
// seeds it as node. Nothing is written unless every check passes (or Accept,
// and still no failed check). Safe while Aronium writes: every write
// transaction is short and waits on Aronium's locks (busy timeout).
func TillGoLive(in ReconcileInput, node string) (*ReconcileReport, error) {
	if in.Node == "" {
		in.Node = "office"
	}
	in.DryRun = true
	added, err := AlignSchema(in.Theirs, in.Mine)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	plan, rep, err := planReconcile(in)
	if rep != nil {
		rep.SchemaAdded = added
	}
	if err != nil {
		return rep, err
	}
	if !rep.OK && (!in.Accept || hasFail(rep.Checks)) {
		return rep, nil
	}
	d, err := Open(in.Theirs)
	if err != nil {
		return rep, err
	}
	defer d.Close()
	if err := d.ensureMeta(); err != nil {
		return rep, err
	}
	if old, ok, _ := d.getMeta("node"); ok {
		return rep, fmt.Errorf("already seeded as %q", old)
	}
	if err := d.begin(true); err != nil {
		return rep, err
	}
	n, err := d.seedApplyTx(node, in.Node, plan.changes)
	if err != nil {
		d.rollback()
		return rep, err
	}
	if err := d.commit(); err != nil {
		return rep, err
	}
	rep.Applied = n
	rep.Written = true
	rep.Conflicts, _ = d.Conflicts(1000)
	return rep, nil
}

// seedApplyTx: seed, apply the office's changes as peer `origin`, snapshot.
func (d *DB) seedApplyTx(node, origin string, changes []Change) (int, error) {
	if _, err := d.seedTx(node); err != nil {
		return 0, err
	}
	h := time.Now().UnixMilli() << hlcShift
	applied := 0
	for i := range changes {
		c := &changes[i]
		c.Seq, c.HLC = int64(i+1), h+int64(i)
		if _, err := d.exec("SAVEPOINT rtc"); err != nil {
			return applied, err
		}
		if aerr := d.applyOne(origin, c); aerr != nil {
			d.exec("ROLLBACK TO rtc")
			d.exec("RELEASE rtc")
			if d.recoverChange(origin, c, aerr) {
				applied++
				continue
			}
			return applied, fmt.Errorf("%s %s %s: %w", c.Op, c.Table, c.GID, aerr)
		}
		if _, err := d.exec("RELEASE rtc"); err != nil {
			return applied, err
		}
		applied++
	}
	if err := d.setMeta("hlc", strconv.FormatInt(h+int64(len(changes)), 10)); err != nil {
		return applied, err
	}
	// The office's rows are now part of the start: the snapshot must include
	// them, or the catch-up would log them again as the till's own.
	return applied, d.takeSnapshot()
}

// CopyForPeer writes a consistent copy of this database to dst (VACUUM INTO:
// one short read). Call with the triggers on, so the copy's log matches its data.
func (d *DB) CopyForPeer(dst string) error {
	os.Remove(dst)
	_, err := d.exec("VACUUM INTO ?", dst)
	return err
}

// Adopt turns a till's copy (from CopyForPeer) into this laptop's database as
// node; the till is peer. Run on the file before it replaces pos.db.
func Adopt(path, node, peer string) error {
	d, err := Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	if n, _ := d.Node(); n != peer {
		return fmt.Errorf("copy belongs to %q, expected %q", n, peer)
	}
	if err := d.begin(false); err != nil {
		return err
	}
	if err := d.adoptTx(node, peer); err != nil {
		d.rollback()
		return err
	}
	return d.commit()
}

func (d *DB) adoptTx(node, peer string) error {
	var s sql.NullInt64
	if err := d.one("SELECT max(seq) FROM _rt_log").Scan(&s); err != nil {
		return err
	}
	var seqv sql.NullInt64
	d.one("SELECT seq FROM sqlite_sequence WHERE name='_rt_log'").Scan(&seqv)
	last := s.Int64
	if seqv.Int64 > last {
		last = seqv.Int64
	}
	// Rows the till made after seeding are the till's, under its gid.
	for _, sp := range Replicated {
		if sp.Kind != KindID || d.sch[sp.Name] == nil {
			continue
		}
		sm, err := d.seedMax(sp.Name)
		if err != nil {
			return err
		}
		if _, err := d.exec(`INSERT INTO _rt_map(tbl,gid,lid) SELECT ?, ? || Id, Id FROM `+qi(sp.Name)+
			` WHERE Id > ? AND Id NOT IN (SELECT lid FROM _rt_map WHERE tbl=?)`, sp.Name, peer+":", sm, sp.Name); err != nil {
			return err
		}
	}
	stmts := []string{
		"DELETE FROM _rt_log",
		"DELETE FROM sqlite_sequence WHERE name='_rt_log'",
		"DELETE FROM _rt_peer",
		"DELETE FROM _rt_conflict",
		"DELETE FROM _rt_ctx",
		"DELETE FROM _rt_meta WHERE k LIKE 'ack.%' OR k LIKE 'route%'",
	}
	for _, q := range stmts {
		if _, err := d.exec(q); err != nil {
			return err
		}
	}
	if _, err := d.exec("INSERT INTO _rt_peer(origin,last_seq) VALUES(?,?)", peer, last); err != nil {
		return err
	}
	if err := d.setMeta("node", node); err != nil {
		return err
	}
	if err := d.dropTriggers(); err != nil {
		return err
	}
	if err := d.setMeta("triggers", "off"); err != nil {
		return err
	}
	return d.takeSnapshot()
}

// CopyLocalTables replaces each table in `into` with the rows from `from`
// (tables missing in either file are skipped). For this laptop's own printer,
// license and settings tables.
func CopyLocalTables(from, into string, tables []string) error {
	d, err := Open(into)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.exec("ATTACH DATABASE ? AS old", from); err != nil {
		return err
	}
	defer d.exec("DETACH DATABASE old")
	if _, err := d.exec("PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer d.exec("PRAGMA foreign_keys=ON")
	if err := d.begin(false); err != nil {
		return err
	}
	for _, t := range tables {
		var a, b int
		d.one("SELECT count(*) FROM main.sqlite_master WHERE type='table' AND name=?", t).Scan(&a)
		d.one("SELECT count(*) FROM old.sqlite_master WHERE type='table' AND name=?", t).Scan(&b)
		if a == 0 || b == 0 {
			continue
		}
		cols, err := d.commonCols(t)
		if err != nil {
			d.rollback()
			return err
		}
		if _, err := d.exec("DELETE FROM main." + qi(t)); err != nil {
			d.rollback()
			return err
		}
		if _, err := d.exec("INSERT INTO main." + qi(t) + "(" + cols + ") SELECT " + cols + " FROM old." + qi(t)); err != nil {
			d.rollback()
			return err
		}
	}
	return d.commit()
}

func (d *DB) commonCols(t string) (string, error) {
	get := func(schema string) (map[string]bool, []string, error) {
		rows, err := d.query("SELECT name FROM "+schema+".pragma_table_info(?)", t)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		m := map[string]bool{}
		var order []string
		for rows.Next() {
			var n string
			rows.Scan(&n)
			m[n] = true
			order = append(order, n)
		}
		return m, order, rows.Err()
	}
	_, mine, err := get("main")
	if err != nil {
		return "", err
	}
	theirs, _, err := get("old")
	if err != nil {
		return "", err
	}
	var out []string
	for _, c := range mine {
		if theirs[c] {
			out = append(out, qi(c))
		}
	}
	return strings.Join(out, ","), nil
}

// SetReceiptBlock makes this laptop's sale receipts continue at `start`
// (e.g. 500000, so the next is ...-500001) for the given year, unless they are
// already past it. Counter is local to each laptop.
func SetReceiptBlock(path string, year int, start int64) error {
	_, err := EnsureReceiptBlock(path, year, start)
	return err
}

// EnsureReceiptBlock is SetReceiptBlock that also says whether it moved the
// counter. A year with no counter row yet gets one, so the first receipt of a
// new year already lands in the block.
func EnsureReceiptBlock(path string, year int, start int64) (bool, error) {
	d, err := Open(path)
	if err != nil {
		return false, err
	}
	defer d.Close()
	name := fmt.Sprintf("Document.200.%d", year)
	var cur sql.NullInt64
	d.one("SELECT Value FROM Counter WHERE Name=?", name).Scan(&cur)
	if cur.Valid && cur.Int64 >= start {
		return false, nil
	}
	if _, err := d.exec("INSERT OR REPLACE INTO Counter(Name,Value) VALUES(?,?)", name, start); err != nil {
		return false, err
	}
	return true, nil
}

// Integrity runs PRAGMA integrity_check and foreign_key_check.
func Integrity(path string) error {
	db, err := openRO(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var ok string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		return fmt.Errorf("integrity check: %s %v", ok, err)
	}
	rows, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("broken foreign keys")
	}
	return nil
}

// BackupTo writes a consistent copy of a database (VACUUM INTO on a read-only
// connection: one short read, Aronium may stay open).
func BackupTo(src, dst string) error {
	db, err := openRO(src)
	if err != nil {
		return err
	}
	defer db.Close()
	os.Remove(dst)
	_, err = db.Exec("VACUUM INTO ?", dst)
	return err
}

// AlignSchema gives `till` the tables, indexes and columns that `office` has
// and it lacks, plus the office's extra Migration rows, so both laptops run
// the same schema (an Aronium module installed on one laptop migrates its
// pos.db only). Additive only, one short transaction; returns what it added.
func AlignSchema(till, office string) ([]string, error) {
	src, err := openRO(office)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	d, err := Open(till)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	have := func(q string, args ...any) bool {
		var n int
		d.one(q, args...).Scan(&n)
		return n > 0
	}
	type obj struct{ typ, name, tbl, sql string }
	var objs []obj
	rows, err := src.Query(`SELECT type, name, tbl_name, sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite%' AND name NOT LIKE '\_rt\_%' ESCAPE '\' ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var o obj
		rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql)
		objs = append(objs, o)
	}
	rows.Close()
	var stmts, added []string
	newTable := map[string]bool{}
	for _, o := range objs {
		if o.typ != "table" {
			continue
		}
		if !have("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", o.name) {
			stmts = append(stmts, o.sql)
			newTable[o.name] = true
			added = append(added, "table "+o.name)
			continue
		}
		cols, err := src.Query(`SELECT name, type, "notnull", dflt_value FROM pragma_table_info(?) ORDER BY cid`, o.name)
		if err != nil {
			return nil, err
		}
		type col struct {
			name, typ string
			nn        int
			dflt      sql.NullString
		}
		var cs []col
		for cols.Next() {
			var c col
			cols.Scan(&c.name, &c.typ, &c.nn, &c.dflt)
			cs = append(cs, c)
		}
		cols.Close()
		fks := map[string]string{}
		fr, _ := src.Query(`SELECT "from", "table" FROM pragma_foreign_key_list(?)`, o.name)
		for fr != nil && fr.Next() {
			var f, p string
			fr.Scan(&f, &p)
			fks[f] = p
		}
		if fr != nil {
			fr.Close()
		}
		for _, c := range cs {
			if have("SELECT count(*) FROM pragma_table_info(?) WHERE name=?", o.name, c.name) {
				continue
			}
			if exact := colDef(o.sql, c.name); exact != "" {
				stmts = append(stmts, "ALTER TABLE "+qi(o.name)+" ADD COLUMN "+exact)
				added = append(added, "column "+o.name+"."+c.name)
				continue
			}
			def := qi(c.name) + " " + c.typ
			if c.dflt.Valid {
				def += " DEFAULT " + c.dflt.String
			}
			if c.nn == 1 {
				if !c.dflt.Valid {
					return nil, fmt.Errorf("%s.%s is NOT NULL without a default: cannot add it", o.name, c.name)
				}
				def += " NOT NULL"
			}
			if p, ok := fks[c.name]; ok {
				def += " REFERENCES " + qi(p) + " (Id)"
			}
			stmts = append(stmts, "ALTER TABLE "+qi(o.name)+" ADD COLUMN "+def)
			added = append(added, "column "+o.name+"."+c.name)
		}
	}
	for _, o := range objs {
		if o.typ != "index" || have("SELECT count(*) FROM sqlite_master WHERE name=?", o.name) {
			continue
		}
		if newTable[o.tbl] || have("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", o.tbl) {
			stmts = append(stmts, o.sql)
			added = append(added, "index "+o.name)
		}
	}
	var migs [][]any
	var migCols []string
	if len(stmts) > 0 {
		mr, err := src.Query("SELECT * FROM Migration")
		if err == nil {
			migCols, _ = mr.Columns()
			for mr.Next() {
				v := make([]any, len(migCols))
				p := make([]any, len(migCols))
				for i := range v {
					p[i] = &v[i]
				}
				mr.Scan(p...)
				migs = append(migs, v)
			}
			mr.Close()
		}
	}
	if len(stmts) == 0 {
		return nil, nil
	}
	if _, err := d.exec("BEGIN IMMEDIATE"); err != nil {
		return nil, err
	}
	for _, s := range stmts {
		if _, err := d.exec(s); err != nil {
			d.rollback()
			return nil, fmt.Errorf("%s: %w", s, err)
		}
	}
	for _, v := range migs {
		key := 0
		for i, c := range migCols {
			if c == "FileName" {
				key = i
			}
		}
		var n int
		d.one("SELECT count(*) FROM Migration WHERE "+qi(migCols[key])+" IS ?", v[key]).Scan(&n)
		if n > 0 {
			continue
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(v)), ",")
		cols := make([]string, len(migCols))
		for i, c := range migCols {
			cols[i] = qi(c)
		}
		if _, err := d.exec("INSERT INTO Migration("+strings.Join(cols, ",")+") VALUES("+marks+")", v...); err != nil {
			d.rollback()
			return nil, err
		}
		added = append(added, fmt.Sprintf("migration %v", v[key]))
	}
	_, err = d.exec("COMMIT")
	return added, err
}

// colDef finds a column's definition, verbatim, in a CREATE TABLE statement.
func colDef(create, col string) string {
	i := strings.IndexByte(create, '(')
	if i < 0 {
		return ""
	}
	body := create[i+1:]
	var parts []string
	depth, start := 0, 0
	var quote byte
	for j := 0; j < len(body); j++ {
		ch := body[j]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == 0x27 || ch == '"' || ch == '`':
			quote = ch
		case ch == '[':
			quote = ']'
		case ch == '(':
			depth++
		case ch == ')':
			if depth == 0 {
				parts = append(parts, body[start:j])
				j = len(body)
				continue
			}
			depth--
		case ch == ',' && depth == 0:
			parts = append(parts, body[start:j])
			start = j + 1
		}
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		f := strings.Fields(p)
		if len(f) == 0 {
			continue
		}
		name := strings.Trim(f[0], "[]\"`")
		if strings.EqualFold(name, col) {
			return p
		}
	}
	return ""
}

// CountAbove counts rows of a table with Id above n.
func CountAbove(path, table string, n int64) (int64, error) {
	db, err := openRO(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var c int64
	err = db.QueryRow("SELECT count(*) FROM "+qi(table)+" WHERE Id > ?", n).Scan(&c)
	return c, err
}
