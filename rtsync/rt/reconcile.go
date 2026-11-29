package rt

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// One-time reconcile before going live.
//
// The office laptop (B) received the till's (A) database by restore, then made
// its own sales and edits before any trigger existed. Reconcile works out B's
// own changes by comparing three files, turns them into one Batch, and applies
// it onto a copy of A with the normal engine (Id remap, foreign keys by global
// id, stock as deltas). Anything it cannot decide goes on a list for a person.
//
//   base   B's state at its last restore, or an older copy of the till's data.
//          Older is allowed: it can only add list items, never wrong writes.
//   mine   B's pos.db now (read-only).
//   theirs A's pos.db now (read-only); the result is written to Out.
//
// Lines[t] is the highest Id of table t in the restored file (from the restore
// stamp's fingerprint). Rows above it on B are B's own inserts; rows at or
// below it existed on both laptops at the restore.

// ReconcileInput says what to compare and where to write.
type ReconcileInput struct {
	Base, Mine, Theirs, Out string
	// Lines from the restore stamp; tables missing here use the base's max Id.
	Lines map[string]int64
	// RestoredAt: when B was restored (for the date tally). Zero skips the tally.
	RestoredAt time.Time
	// Node is the name B's rows travel under in the batch ("office").
	Node string
	// DryRun computes the report without writing Out.
	DryRun bool
	// RenumberFrom: office receipts whose number the till also used get the
	// next numbers of the office's own block from here (e.g. 500001); the
	// original number goes into the receipt's internal note. 0 keeps them.
	RenumberFrom int64
	// Accept writes even with list items (each keeps the till's value) once a
	// person has read the list. Failed checks still stop it.
	Accept bool
}

// ReconcileReport is safe to print: only table names, Ids and counts.
type ReconcileReport struct {
	Lines       map[string]int64 `json:"lines"`
	Inserts     map[string]int   `json:"inserts"`
	Updates     map[string]int   `json:"updates"`
	Stock       int              `json:"stockDeltas"`
	GoneOnTill  map[string]int   `json:"goneOnTill"` // on B below the line, not on A: deleted on the till, left deleted
	Items       []string         `json:"forTheUser"` // not applied: a person decides
	Checks      []string         `json:"checks"`
	Conflicts   []string         `json:"engineNotes"`
	BaseExact   bool             `json:"baseExact"`
	Applied     int              `json:"applied"`
	Written     bool             `json:"written"`
	OK          bool             `json:"ok"` // every check passed and nothing is waiting on a person
	StockByHand []string         `json:"stockByHand"`
	Renumbered  []string         `json:"renumbered,omitempty"`
	SchemaAdded []string         `json:"schemaAdded,omitempty"` // the office's Aronium module tables/columns added to the till // office receipts given a number in the office block
	// TookStockByHand etc. are decided by Accept: the till's value is kept.
}

// ParseFingerprintLines reads max Ids out of an ar-sync fingerprint string
// ("Document=33616/33616/2026-...;Product=...").
func ParseFingerprintLines(fp string) map[string]int64 {
	out := map[string]int64{}
	for _, part := range strings.Split(fp, ";") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		f := strings.Split(kv[1], "/")
		if len(f) < 2 || f[1] == "" {
			continue
		}
		if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			out[kv[0]] = n
		}
	}
	return out
}

func openRO(p string) (*sql.DB, error) {
	q := url.Values{}
	q.Add("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	s, err := sql.Open("sqlite", "file:"+p+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	s.SetMaxOpenConns(1)
	return s, s.Ping()
}

type rows3 map[string][]any // key -> values in cols order

func canon(v any) string {
	switch x := v.(type) {
	case nil:
		return "n"
	case []byte:
		return "b" + hex.EncodeToString(x)
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return "i" + strconv.FormatInt(int64(x), 10)
		}
		return "f" + strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return "s" + x
	case bool:
		if x {
			return "i1"
		}
		return "i0"
	}
	return fmt.Sprintf("?%v", v)
}

func keyCols(ti *tableInfo) []string {
	switch ti.Spec.Kind {
	case KindStock:
		return []string{"ProductId", "WarehouseId"}
	case KindFKKey:
		return ti.Spec.KeyCols
	}
	return []string{"Id"}
}

func loadAll(db *sql.DB, ti *tableInfo, cols []string) (rows3, error) {
	kc := keyCols(ti)
	sel := make([]string, 0, len(kc)+len(cols))
	for _, c := range append(append([]string{}, kc...), cols...) {
		sel = append(sel, ti.colSel(c))
	}
	r, err := db.Query("SELECT " + strings.Join(sel, ",") + " FROM " + qi(ti.Spec.Name))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := rows3{}
	for r.Next() {
		vals := make([]any, len(sel))
		ptr := make([]any, len(sel))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := r.Scan(ptr...); err != nil {
			return nil, err
		}
		ks := make([]string, len(kc))
		for i := range kc {
			n, _ := toInt(vals[i])
			ks[i] = strconv.FormatInt(n, 10)
		}
		k := strings.Join(ks, "|")
		if ti.Spec.Kind == KindStock && out[k] != nil {
			a, _ := toFloat(out[k][0])
			b, _ := toFloat(vals[len(kc)])
			out[k][0] = a + b
			continue
		}
		out[k] = vals[len(kc):]
	}
	return out, r.Err()
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case nil:
		return 0, true
	}
	return 0, false
}

func tableCols(db *sql.DB, t string) ([]string, error) {
	r, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, t)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []string
	for r.Next() {
		var n string
		r.Scan(&n)
		out = append(out, n)
	}
	return out, r.Err()
}

func maxID(db *sql.DB, t string) int64 {
	var n sql.NullInt64
	db.QueryRow("SELECT max(Id) FROM " + qi(t)).Scan(&n)
	return n.Int64
}

func copyPlain(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

type reconciler struct {
	in             ReconcileInput
	base, mine, th *sql.DB
	sch            map[string]*tableInfo
	lines          map[string]int64
	rep            *ReconcileReport
	changes        []Change
	skipped        map[string]bool // gids of B rows not sent (and so their children)
	theirs         map[string]rows3
	mineRows       map[string]rows3
	touched        map[string]map[int64]bool // B inserts and B-side edits, for the tally
	numbers        map[string]bool
	clashes        int
	schemaTag      string
}

// Reconcile compares base, mine and theirs, and (unless DryRun) writes theirs
// plus B's own changes to Out with no _rt_ tables left in it.
func Reconcile(in ReconcileInput) (*ReconcileReport, error) {
	// Work on a copy of the till's file with the office's schema additions.
	work := in.Out
	if in.DryRun || work == "" {
		f, err := os.CreateTemp("", "reconcile-*.db")
		if err != nil {
			return nil, err
		}
		work = f.Name()
		f.Close()
		defer os.Remove(work)
	}
	if err := copyPlain(in.Theirs, work); err != nil {
		return nil, err
	}
	added, err := AlignSchema(work, in.Mine)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	in.Theirs = work
	r, rep, err := planReconcile(in)
	if rep != nil {
		rep.SchemaAdded = added
	}
	if err != nil || r == nil {
		return rep, err
	}
	if in.DryRun {
		return rep, nil
	}
	if !rep.OK && (!in.Accept || hasFail(rep.Checks)) {
		return rep, nil // a person decides first; nothing written
	}
	return rep, r.write(r.schemaTag)
}

func planReconcile(in ReconcileInput) (*reconciler, *ReconcileReport, error) {
	if in.Node == "" {
		in.Node = "office"
	}
	if in.Out == "" && !in.DryRun {
		return nil, nil, fmt.Errorf("no output path")
	}
	r := &reconciler{in: in, skipped: map[string]bool{}, theirs: map[string]rows3{}, mineRows: map[string]rows3{},
		touched: map[string]map[int64]bool{},
		rep:     &ReconcileReport{Inserts: map[string]int{}, Updates: map[string]int{}, GoneOnTill: map[string]int{}}}
	var err error
	if r.base, err = openRO(in.Base); err != nil {
		return nil, nil, fmt.Errorf("base: %w", err)
	}
	defer r.base.Close()
	if r.mine, err = openRO(in.Mine); err != nil {
		return nil, nil, fmt.Errorf("office copy: %w", err)
	}
	defer r.mine.Close()
	if r.th, err = openRO(in.Theirs); err != nil {
		return nil, nil, fmt.Errorf("till copy: %w", err)
	}
	defer r.th.Close()
	// Schema from the till's file; the office file must have the same columns.
	td, err := Open(in.Theirs)
	if err != nil {
		return nil, nil, err
	}
	r.sch = td.sch
	schemaTag := td.SchemaTag()
	td.Close()
	for _, sp := range Replicated {
		ti := r.sch[sp.Name]
		if ti == nil {
			continue
		}
		for _, db := range []*sql.DB{r.mine} {
			c, err := tableCols(db, sp.Name)
			if err != nil {
				return nil, nil, err
			}
			if strings.Join(c, ",") != strings.Join(ti.Cols, ",") {
				return nil, nil, fmt.Errorf("%s has different columns on the two laptops: update Aronium so both match first", sp.Name)
			}
		}
	}
	r.lines = map[string]int64{}
	exact := true
	for _, sp := range Replicated {
		if sp.Kind != KindID || r.sch[sp.Name] == nil {
			continue
		}
		bm := maxID(r.base, sp.Name)
		if l, ok := in.Lines[sp.Name]; ok {
			r.lines[sp.Name] = l
			if bm != l {
				exact = false
			}
		} else {
			r.lines[sp.Name] = bm
		}
	}
	if len(in.Lines) == 0 {
		exact = false
	}
	r.rep.Lines = r.lines
	r.rep.BaseExact = exact
	if !exact {
		r.rep.Checks = append(r.rep.Checks, "base is not the exact restored file: edits made on both laptops in between go on the list")
	}

	for _, sp := range Replicated {
		ti := r.sch[sp.Name]
		if ti == nil {
			continue
		}
		var err error
		switch sp.Kind {
		case KindStock:
			err = r.stock(ti)
		default:
			err = r.table(ti)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", sp.Name, err)
		}
	}
	if err := r.tally(); err != nil {
		return nil, nil, err
	}
	sort.Strings(r.rep.Items)
	r.rep.OK = len(r.rep.Items) == 0 && len(r.rep.StockByHand) == 0 && !hasFail(r.rep.Checks)
	r.schemaTag = schemaTag
	return r, r.rep, nil
}

func hasFail(c []string) bool {
	for _, s := range c {
		if strings.HasPrefix(s, "FAIL") {
			return true
		}
	}
	return false
}

func (r *reconciler) item(format string, a ...any) {
	r.rep.Items = append(r.rep.Items, fmt.Sprintf(format, a...))
}

func (r *reconciler) touch(t string, id int64) {
	if r.touched[t] == nil {
		r.touched[t] = map[int64]bool{}
	}
	r.touched[t][id] = true
}

// gid of a value in an FK column (or Id) of table parent, as B knows it.
func (r *reconciler) gidFor(parent string, v any) (string, error) {
	n, ok := toInt(v)
	if sv, isStr := v.(string); isStr {
		var err error
		n, err = strconv.ParseInt(sv, 10, 64)
		ok = err == nil
	}
	if !ok {
		return "", fmt.Errorf("non-integer key %v into %s", v, parent)
	}
	if n <= r.lines[parent] {
		return "seed:" + strconv.FormatInt(n, 10), nil
	}
	return r.in.Node + ":" + strconv.FormatInt(n, 10), nil
}

// parentOK: the row a B value points at will exist on the till after the batch.
func (r *reconciler) parentOK(parent, gid string) bool {
	if r.skipped[parent+" "+gid] {
		return false
	}
	if !strings.HasPrefix(gid, "seed:") {
		return true // one of B's own rows, sent earlier in the batch
	}
	id := strings.TrimPrefix(gid, "seed:")
	th := r.theirs[parent]
	if th == nil {
		return true // parent table read later? (Replicated is parents first)
	}
	_, ok := th[id]
	return ok
}

func (r *reconciler) vals(ti *tableInfo, cols []string, row []any, only map[string]bool) (map[string]Value, string, error) {
	out := map[string]Value{}
	for i, c := range cols {
		if only != nil && !only[c] {
			continue
		}
		if parent, fk := ti.FKMap[c]; fk && row[i] != nil {
			g, err := r.gidFor(parent, row[i])
			if err != nil {
				return nil, "", err
			}
			if !r.parentOK(parent, g) {
				return nil, c + " -> " + parent + " " + strings.TrimPrefix(g, "seed:"), nil
			}
			out[c] = Value{G: &g}
			continue
		}
		out[c] = valueOf(row[i])
	}
	return out, "", nil
}

func (r *reconciler) rowGID(ti *tableInfo, key string, cols []string, row []any) (string, error) {
	if ti.Spec.Kind == KindID {
		return r.gidFor(ti.Spec.Name, key)
	}
	parts := strings.Split(key, "|")
	out := make([]string, len(parts))
	for i, kc := range ti.Spec.KeyCols {
		g, err := r.gidFor(ti.FKMap[kc], parts[i])
		if err != nil {
			return "", err
		}
		out[i] = g
	}
	return strings.Join(out, "|"), nil
}

// old: the row existed at the restore (every key at or below the line).
func (r *reconciler) old(ti *tableInfo, key string) bool {
	parts := strings.Split(key, "|")
	kc := keyCols(ti)
	for i, p := range parts {
		n, _ := strconv.ParseInt(p, 10, 64)
		parent := ti.Spec.Name
		if ti.Spec.Kind != KindID {
			parent = ti.FKMap[kc[i]]
		}
		if n > r.lines[parent] {
			return false
		}
	}
	return true
}

func (r *reconciler) add(c Change) {
	c.Seq = int64(len(r.changes) + 1)
	r.changes = append(r.changes, c)
}

func sortedKeys(m rows3) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		a, b := strings.Split(ks[i], "|"), strings.Split(ks[j], "|")
		for x := range a {
			ai, _ := strconv.ParseInt(a[x], 10, 64)
			bi, _ := strconv.ParseInt(b[x], 10, 64)
			if ai != bi {
				return ai < bi
			}
		}
		return false
	})
	return ks
}

func (r *reconciler) table(ti *tableInfo) error {
	t := ti.Spec.Name
	cols := ti.syncCols()
	mine, err := loadAll(r.mine, ti, cols)
	if err != nil {
		return err
	}
	th, err := loadAll(r.th, ti, cols)
	if err != nil {
		return err
	}
	base, err := loadLoose(r.base, ti, cols)
	if err != nil {
		return err
	}
	r.theirs[t], r.mineRows[t] = th, mine
	keyIdx := map[string]bool{}
	if ti.Spec.Kind == KindFKKey {
		for _, k := range ti.Spec.KeyCols {
			keyIdx[k] = true
		}
	}
	for _, k := range sortedKeys(mine) {
		row := mine[k]
		gid, err := r.rowGID(ti, k, cols, row)
		if err != nil {
			return err
		}
		id, _ := strconv.ParseInt(strings.SplitN(k, "|", 2)[0], 10, 64)
		if !r.old(ti, k) {
			v, bad, err := r.vals(ti, cols, row, nil)
			if err != nil {
				return err
			}
			if bad != "" {
				r.skipped[t+" "+gid] = true
				r.item("%s %s (new on the office laptop): not copied, %s is gone on the till", t, k, bad)
				continue
			}
			r.add(Change{Table: t, Op: "I", GID: gid, Vals: v})
			r.rep.Inserts[t]++
			if t == "Document" {
				r.receiptClash(cols, v, th)
			}
			if ti.Spec.Kind == KindID {
				r.touch(t, id)
			}
			continue
		}
		a, onTill := th[k]
		b0, inBase := base[k]
		if !onTill {
			r.rep.GoneOnTill[t]++
			if inBase && !sameRow(row, b0) {
				r.item("%s %s: edited on the office laptop but deleted on the till (left deleted)", t, k)
				if ti.Spec.Kind == KindID {
					r.touch(t, id)
				}
			}
			continue
		}
		apply := map[string]bool{}
		for i, c := range cols {
			if keyIdx[c] || canon(row[i]) == canon(a[i]) {
				continue
			}
			switch {
			case inBase && canon(a[i]) == canon(b0[i]):
				apply[c] = true // changed on the office laptop only
			case inBase && canon(row[i]) == canon(b0[i]):
				// changed on the till only: keep the till's
			default:
				r.item("%s %s column %s: changed on both laptops (or no base copy of the row); till's value kept", t, k, c)
				if ti.Spec.Kind == KindID {
					r.touch(t, id)
				}
			}
		}
		if len(apply) == 0 {
			continue
		}
		v, bad, err := r.vals(ti, cols, row, apply)
		if err != nil {
			return err
		}
		if bad != "" {
			r.item("%s %s: office edit not copied, %s is gone on the till", t, k, bad)
			continue
		}
		r.add(Change{Table: t, Op: "U", GID: gid, Vals: v})
		r.rep.Updates[t]++
		if ti.Spec.Kind == KindID {
			r.touch(t, id)
		}
	}
	var gone []string
	for _, k := range sortedKeys(th) {
		if _, ok := mine[k]; !ok && r.old(ti, k) {
			gone = append(gone, k)
		}
	}
	if len(gone) > 0 {
		r.item("%s: %d row(s) deleted on the office laptop, still on the till (kept): %s", t, len(gone), short(gone))
	}
	return nil
}

func short(ks []string) string {
	if len(ks) > 12 {
		return strings.Join(ks[:12], ", ") + fmt.Sprintf(" and %d more", len(ks)-12)
	}
	return strings.Join(ks, ", ")
}

// stock: B's own stock changes come from B's own documents (StockDirection
// 1 in, 2 out), plus the whole quantity of products B created. The snapshot
// difference is only a check: it also holds the till's sales between the base
// copy and the restore.
func (r *reconciler) stock(ti *tableInfo) error {
	docLine := r.lines["Document"]
	baseDocMax := maxID(r.base, "Document")
	type agg struct {
		own, sinceBase float64
		inventory      bool
	}
	docs := map[string]*agg{}
	q := `SELECT I.ProductId, D.WarehouseId, D.Id, T.Code, T.StockDirection, I.Quantity
		FROM DocumentItem I JOIN Document D ON D.Id=I.DocumentId JOIN DocumentType T ON T.Id=D.DocumentTypeId
		WHERE D.Id > ?`
	rs, err := r.mine.Query(q, baseDocMax)
	if err != nil {
		return err
	}
	for rs.Next() {
		var pid, wid, did, dir int64
		var code string
		var qty float64
		if err := rs.Scan(&pid, &wid, &did, &code, &dir, &qty); err != nil {
			rs.Close()
			return err
		}
		k := fmt.Sprintf("%d|%d", pid, wid)
		a := docs[k]
		if a == nil {
			a = &agg{}
			docs[k] = a
		}
		s := 0.0
		switch dir {
		case 1:
			s = qty
		case 2:
			s = -qty
		}
		if code == "300" {
			a.inventory = true // a stock count sets the quantity; its effect can't be summed
		}
		a.sinceBase += s
		if did > docLine {
			a.own += s
		}
	}
	rs.Close()
	cols := []string{"Quantity"}
	mine, err := loadAll(r.mine, ti, cols)
	if err != nil {
		return err
	}
	base, err := loadLoose(r.base, ti, cols)
	if err != nil {
		return err
	}
	keys := map[string]bool{}
	for k := range mine {
		keys[k] = true
	}
	for k := range docs {
		keys[k] = true
	}
	ks := make([]string, 0, len(keys))
	for k := range keys {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	q0 := func(m rows3, k string) float64 {
		if row, ok := m[k]; ok {
			f, _ := toFloat(row[0])
			return f
		}
		return 0
	}
	for _, k := range ks {
		pw := strings.SplitN(k, "|", 2)
		pid, _ := strconv.ParseInt(pw[0], 10, 64)
		newProduct := pid > r.lines["Product"]
		a := docs[k]
		if a == nil {
			a = &agg{}
		}
		var delta float64
		if newProduct {
			delta = q0(mine, k) // all of it was made on the office laptop
		} else {
			delta = a.own
			observed := q0(mine, k) - q0(base, k)
			if a.inventory || math.Abs(observed-a.sinceBase) > 1e-6 {
				r.rep.StockByHand = append(r.rep.StockByHand, fmt.Sprintf("product %s warehouse %s: office stock moved %g since the base copy, its receipts explain %g; check by hand (till's count kept, plus %g from office receipts)", pw[0], pw[1], observed, a.sinceBase, a.own))
			}
		}
		if math.Abs(delta) < 1e-9 {
			continue
		}
		pg, err := r.gidFor("Product", pw[0])
		if err != nil {
			return err
		}
		wg, err := r.gidFor("Warehouse", pw[1])
		if err != nil {
			return err
		}
		if !r.parentOK("Product", pg) {
			r.rep.StockByHand = append(r.rep.StockByHand, fmt.Sprintf("product %s: office stock change %g not copied, product is gone on the till", pw[0], delta))
			continue
		}
		r.add(Change{Table: "Stock", Op: "S", GID: pg + "|" + wg, Delta: delta})
		r.rep.Stock++
	}
	return nil
}

// tally: an independent count of rows the office laptop dated after its
// restore. Each one must be among the rows found above.
func (r *reconciler) tally() error {
	if r.in.RestoredAt.IsZero() {
		r.rep.Checks = append(r.rep.Checks, "date tally skipped (no restore time)")
		return nil
	}
	at := r.in.RestoredAt.Format("2006-01-02 15:04:05")
	for _, sp := range Replicated {
		ti := r.sch[sp.Name]
		if ti == nil || sp.Kind != KindID {
			continue
		}
		var dc []string
		for _, c := range []string{"DateCreated", "DateUpdated"} {
			if ti.HasCol[c] {
				dc = append(dc, "IFNULL("+c+",'')")
			}
		}
		if len(dc) == 0 {
			continue
		}
		expr := dc[0]
		if len(dc) == 2 {
			expr = "max(" + dc[0] + "," + dc[1] + ")"
		}
		rs, err := r.mine.Query("SELECT Id FROM "+qi(sp.Name)+" WHERE "+expr+" > ? ORDER BY Id", at)
		if err != nil {
			return err
		}
		var missed []string
		n := 0
		for rs.Next() {
			var id int64
			rs.Scan(&id)
			n++
			if r.touched[sp.Name][id] {
				continue
			}
			// Same value on both laptops already (or the till changed it too).
			if th := r.theirs[sp.Name][strconv.FormatInt(id, 10)]; th != nil && sameRow(th, r.mineRows[sp.Name][strconv.FormatInt(id, 10)]) {
				continue
			}
			missed = append(missed, strconv.FormatInt(id, 10))
		}
		rs.Close()
		if n == 0 {
			continue
		}
		if len(missed) > 0 {
			r.rep.Checks = append(r.rep.Checks, fmt.Sprintf("FAIL %s: %d row(s) dated after the restore were not found as office changes: %s", sp.Name, len(missed), short(missed)))
		} else {
			r.rep.Checks = append(r.rep.Checks, fmt.Sprintf("ok %s: %d row(s) dated after the restore, all accounted for", sp.Name, n))
		}
	}
	return nil
}

func sameRow(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if canon(a[i]) != canon(b[i]) {
			return false
		}
	}
	return true
}

// write copies the till's file to Out, applies the batch there, and takes the
// sync tables out again so the result is a plain Aronium database.
func (r *reconciler) write(schemaTag string) error {
	if r.in.Theirs != r.in.Out {
		if err := copyPlain(r.in.Theirs, r.in.Out); err != nil {
			return err
		}
	}
	d, err := Open(r.in.Out)
	if err != nil {
		return err
	}
	defer d.Close()
	tag, err := d.Seed("till")
	if err != nil {
		return err
	}
	h := time.Now().UnixMilli() << hlcShift
	for i := range r.changes {
		r.changes[i].HLC = h + int64(i)
	}
	b := &Batch{Origin: r.in.Node, SeedTag: tag, Schema: schemaTag, From: 1, To: int64(len(r.changes)),
		MaxHLC: h + int64(len(r.changes)), Changes: r.changes}
	if len(r.changes) > 0 {
		n, err := d.Apply(b)
		if err != nil {
			return fmt.Errorf("apply: %w", err)
		}
		r.rep.Applied = n
	}
	notes, _ := d.Conflicts(1000)
	r.rep.Conflicts = notes
	if err := d.Uninstall(); err != nil {
		return err
	}
	if _, err := d.exec("DELETE FROM sqlite_sequence WHERE name LIKE '\\_rt\\_%' ESCAPE '\\'"); err != nil {
		return err
	}
	var ok string
	if err := d.one("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		return fmt.Errorf("integrity check on the result: %s %v", ok, err)
	}
	rows, err := d.query("PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	bad := rows.Next()
	rows.Close()
	if bad {
		return fmt.Errorf("result has broken foreign keys")
	}
	r.rep.Written = true
	if len(notes) > 0 {
		r.rep.OK = false
	}
	return nil
}

// receiptClash handles an office receipt whose number the till also used:
// renumbered into the office's block (RenumberFrom), else listed.
func (r *reconciler) receiptClash(cols []string, v map[string]Value, th rows3) {
	ni := -1
	for i, c := range cols {
		if c == "Number" {
			ni = i
		}
	}
	nv, ok := v["Number"]
	if ni < 0 || !ok || nv.S == nil {
		return
	}
	if r.numbers == nil {
		r.numbers = map[string]bool{}
		for _, tr := range th {
			r.numbers[canon(tr[ni])] = true
		}
	}
	old := *nv.S
	if !r.numbers["s"+old] {
		return
	}
	r.clashes++
	if r.in.RenumberFrom <= 0 {
		if r.clashes == 1 {
			r.item("Document: office receipt numbers also used by different till sales (both kept as printed; Id remapped)")
		}
		return
	}
	prefix := old
	if i := strings.LastIndexByte(old, '-'); i >= 0 {
		prefix = old[:i+1]
	} else {
		prefix = ""
	}
	nn := fmt.Sprintf("%s%06d", prefix, r.in.RenumberFrom+int64(r.clashes-1))
	v["Number"] = Value{S: &nn}
	note := "Original receipt no. " + old + " (office laptop; renumbered when the laptops were joined)"
	if iv, ok := v["InternalNote"]; ok && iv.S != nil && *iv.S != "" {
		note = *iv.S + "; " + note
	}
	v["InternalNote"] = Value{S: &note}
	r.rep.Renumbered = append(r.rep.Renumbered, old+" -> "+nn)
	r.numbers["s"+nn] = true
}

// loadLoose is loadAll for an older copy that may lack a table (empty) or
// columns (read as NULL): the base can predate an Aronium module's migration.
func loadLoose(db *sql.DB, ti *tableInfo, cols []string) (rows3, error) {
	have, err := tableCols(db, ti.Spec.Name)
	if err != nil {
		return nil, err
	}
	if len(have) == 0 {
		return rows3{}, nil
	}
	hs := map[string]bool{}
	for _, c := range have {
		hs[c] = true
	}
	var present []string
	var idx []int
	for i, c := range cols {
		if hs[c] {
			present = append(present, c)
			idx = append(idx, i)
		}
	}
	part, err := loadAll(db, ti, present)
	if err != nil {
		return nil, err
	}
	out := rows3{}
	for k, row := range part {
		full := make([]any, len(cols))
		for j, i := range idx {
			full[i] = row[j]
		}
		out[k] = full
	}
	return out, nil
}
