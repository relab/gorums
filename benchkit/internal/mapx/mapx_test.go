package mapx

import "testing"

func TestMapxGetOrSetFunc(t *testing.T) {
	var m Map[string, *int] // nil: GetOrSetFunc makes the map
	calls := 0
	newV := func() *int { calls++; return new(int) }

	first := m.GetOrSetFunc("a", newV)
	if m == nil {
		t.Fatal("m is nil after GetOrSetFunc; want a new map")
	}
	*first = 7
	if got := m.GetOrSetFunc("a", newV); got != first || *got != 7 {
		t.Errorf("GetOrSetFunc(a) = %v (%d); want the stored value %v (7)", got, *got, first)
	}
	if calls != 1 {
		t.Errorf("newV calls = %d; want 1", calls)
	}

	// An entry with the zero value is present, so GetOrSetFunc keeps it.
	m["nil"] = nil
	if got := m.GetOrSetFunc("nil", newV); got != nil {
		t.Errorf("GetOrSetFunc(nil) = %v; want the stored nil", got)
	}
	if calls != 1 || len(m) != 2 {
		t.Errorf("newV calls = %d, len(m) = %d; want 1 and 2", calls, len(m))
	}
}
