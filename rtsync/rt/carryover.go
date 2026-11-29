package rt

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CarryOver brings the office's edits made after it was packed into its
// joined database, as the office's own logged changes, so they also reach the
// till through normal sync. Nothing waits on a person.
//
//	into   the office's joined database (after Adopt; Aronium closed)
//	packed the office's pos.db as packed (the exact base of these edits)
//	now    the office's pos.db now
//	lines  the till merge's lines (ReconcileReport.Lines): rows of the office
//	       at or below them are "seed:<Id>", above them "<origin>:<Id>"
//	origin the name the office's rows went to the till under ("office")
func CarryOver(into, packed, now string, lines map[string]int64, origin string) (*CarryReport, error) {
	base, err := openRO(packed)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	mine, err := openRO(now)
	if err != nil {
		return nil, err
	}
	defer mine.Close()
	d, err := Open(into)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	r := &reconciler{in: ReconcileInput{Node: origin}, sch: d.sch, lines: lines, skipped: map[string]bool{},
		theirs: map[string]rows3{}, rep: &ReconcileReport{}}
	rep := &CarryReport{Inserts: map[string]int{}, Updates: map[string]int{}, Deletes: map[string]int{}}
	var ins, upd, del, stock []Change
	for _, sp := range Replicated {
		ti := d.sch[sp.Name]
		if ti == nil {
			continue
		}
		t := sp.Name
		if sp.Kind == KindStock {
			m, err := loadAll(mine, ti, []string{"Quantity"})
			if err != nil {
				return nil, err
			}
			b, err := loadLoose(base, ti, []string{"Quantity"})
			if err != nil {
				return nil, err
			}
			keys := map[string]bool{}
			for k := range m {
				keys[k] = true
			}
			for k := range b {
				keys[k] = true
			}
			q := func(x rows3, k string) float64 {
				if row, ok := x[k]; ok {
					f, _ := toFloat(row[0])
					return f
				}
				return 0
			}
			ks := make([]string, 0, len(keys))
			for k := range keys {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			for _, k := range ks {
				delta := q(m, k) - q(b, k)
				if math.Abs(delta) < 1e-9 {
					continue
				}
				pw := strings.SplitN(k, "|", 2)
				pg, err := r.gidFor("Product", pw[0])
				if err != nil {
					return nil, err
				}
				wg, err := r.gidFor("Warehouse", pw[1])
				if err != nil {
					return nil, err
				}
				stock = append(stock, Change{Table: t, Op: "S", GID: pg + "|" + wg, Delta: delta})
			}
			continue
		}
		cols := ti.syncCols()
		m, err := loadAll(mine, ti, cols)
		if err != nil {
			return nil, err
		}
		b, err := loadLoose(base, ti, cols)
		if err != nil {
			return nil, err
		}
		keyIdx := map[string]bool{}
		if sp.Kind == KindFKKey {
			for _, k := range sp.KeyCols {
				keyIdx[k] = true
			}
		}
		for _, k := range sortedKeys(m) {
			row := m[k]
			gid, err := r.rowGID(ti, k, cols, row)
			if err != nil {
				return nil, err
			}
			b0, had := b[k]
			if !had {
				v, _, err := r.vals(ti, cols, row, nil)
				if err != nil {
					return nil, err
				}
				ins = append(ins, Change{Table: t, Op: "I", GID: gid, Vals: v})
				rep.Inserts[t]++
				continue
			}
			only := map[string]bool{}
			for i, c := range cols {
				if !keyIdx[c] && canon(row[i]) != canon(b0[i]) {
					only[c] = true
				}
			}
			if len(only) == 0 {
				continue
			}
			v, _, err := r.vals(ti, cols, row, only)
			if err != nil {
				return nil, err
			}
			upd = append(upd, Change{Table: t, Op: "U", GID: gid, Vals: v})
			rep.Updates[t]++
		}
		var gone []Change
		for _, k := range sortedKeys(b) {
			if _, ok := m[k]; ok {
				continue
			}
			gid, err := r.rowGID(ti, k, cols, b[k])
			if err != nil {
				return nil, err
			}
			gone = append(gone, Change{Table: t, Op: "D", GID: gid})
			rep.Deletes[t]++
		}
		del = append(gone, del...) // children before parents
	}
	renumberCarried(d, ins, rep)
	all := append(append(append(ins, upd...), del...), stock...)
	rep.Stock = len(stock)
	if len(all) == 0 {
		return rep, nil
	}
	// Triggers on: the writes below are logged as this laptop's own changes.
	if _, err := d.InstallTriggers(); err != nil {
		return rep, err
	}
	if err := d.begin(false); err != nil {
		return rep, err
	}
	h := time.Now().UnixMilli() << hlcShift
	if cur, _ := d.metaInt("hlc"); cur >= h {
		h = cur + 1
	}
	for i := range all {
		c := &all[i]
		c.Seq, c.HLC = int64(i+1), h+int64(i)
		if _, err := d.exec("SAVEPOINT rtc"); err != nil {
			d.rollback()
			return rep, err
		}
		if aerr := d.applyOne(origin, c); aerr != nil {
			d.exec("ROLLBACK TO rtc")
			d.exec("RELEASE rtc")
			if !d.recoverChange(origin, c, aerr) {
				rep.Notes = append(rep.Notes, fmt.Sprintf("%s %s %s not carried over: %v", c.Op, c.Table, c.GID, aerr))
			}
			continue
		}
		d.exec("RELEASE rtc")
		rep.Applied++
	}
	if err := d.setMeta("hlc", strconv.FormatInt(h+int64(len(all)), 10)); err != nil {
		d.rollback()
		return rep, err
	}
	if err := d.commit(); err != nil {
		return rep, err
	}
	return rep, d.RemoveTriggers()
}

// CarryReport: what the office changed after it was packed.
type CarryReport struct {
	Inserts map[string]int `json:"inserts"`
	Updates map[string]int `json:"updates"`
	Deletes map[string]int `json:"deletes"`
	Stock   int            `json:"stockDeltas"`
	Applied int            `json:"applied"`
	Notes   []string       `json:"notes,omitempty"`
	// Renumbered: receipts made before the join that reused a till number.
	Renumbered []string `json:"renumbered,omitempty"`
}

// renumberCarried gives an office receipt made before the join, whose number
// the till also used, the next number of the office block.
func renumberCarried(d *DB, ins []Change, rep *CarryReport) {
	next := int64(0)
	for i := range ins {
		c := &ins[i]
		if c.Table != "Document" {
			continue
		}
		nv, ok := c.Vals["Number"]
		if !ok || nv.S == nil {
			continue
		}
		old := *nv.S
		var n int
		d.one("SELECT count(*) FROM Document WHERE Number=?", old).Scan(&n)
		if n == 0 {
			continue
		}
		prefix := ""
		if j := strings.LastIndexByte(old, '-'); j >= 0 {
			prefix = old[:j+1]
		}
		if next == 0 {
			next = OfficeBlockStart
			rows, err := d.query("SELECT Number FROM Document WHERE Number LIKE ?", prefix+"%")
			if err == nil {
				for rows.Next() {
					var s string
					rows.Scan(&s)
					if v, err := strconv.ParseInt(strings.TrimPrefix(s, prefix), 10, 64); err == nil && v >= next && v < OfficeBlockStart+400000 {
						next = v + 1
					}
				}
				rows.Close()
			}
		}
		nn := fmt.Sprintf("%s%06d", prefix, next)
		next++
		c.Vals["Number"] = Value{S: &nn}
		note := "Original receipt no. " + old + " (office laptop; renumbered when the laptops were joined)"
		if iv, ok := c.Vals["InternalNote"]; ok && iv.S != nil && *iv.S != "" {
			note = *iv.S + "; " + note
		}
		c.Vals["InternalNote"] = Value{S: &note}
		rep.Renumbered = append(rep.Renumbered, old+" -> "+nn)
	}
}

// OfficeBlockStart is the first receipt number of the office laptop's block.
const OfficeBlockStart = 500001
