// Package mapx holds generic map types.
package mapx

// Map is a map with helper methods. It has map[K]V as its underlying type,
// so it supports indexing, range, len, and the functions of package maps.
type Map[K comparable, V any] map[K]V

// GetOrSetFunc returns m[k]. When m has no entry for k, it first stores
// newV() under k, and it makes the map when m is nil. It calls newV at most
// once.
func (m *Map[K, V]) GetOrSetFunc(k K, newV func() V) V {
	if *m == nil {
		*m = make(Map[K, V])
	}
	v, ok := (*m)[k]
	if !ok {
		v = newV()
		(*m)[k] = v
	}
	return v
}
