package rt

import "testing"

func TestDigestIgnoresIdsButSeesData(t *testing.T) {
	a, b := newPair(t, newSeedFile(t))
	a.sell(t, "26-200-000001", 1, 1, line{"Nail 2in", 2, 10})
	b.sell(t, "26-200-500001", 1, 2, line{"Cement", 1, 260}) // same Id on both: remapped
	syncBoth(t, a, b)
	da, err := Digest(a.path)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := Digest(b.path)
	if da["all"] != db["all"] {
		t.Fatalf("converged laptops differ:\n%v\n%v", da, db)
	}
	if count(t, a.aro, "SELECT count(*) FROM Document WHERE Number='26-200-500001' AND Id=1") == 1 {
		t.Fatal("test needs a remapped row")
	}
	b.eng.RemoveTriggers() // an edit that does not travel
	mustExec(t, b.aro, "UPDATE Product SET Price=11 WHERE Id=1")
	db2, _ := Digest(b.path)
	if db2["Product"] == da["Product"] || db2["DocumentItem"] == da["DocumentItem"] {
		t.Fatalf("price change not seen in Product and in the lines that point at it: %v", db2)
	}
}
