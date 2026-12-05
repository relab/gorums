package main

import "golang.org/x/exp/collection/set"

// setOfFunc returns the set of key(e) for each element e of s.
func setOfFunc[S ~[]E, E any, K comparable](s S, key func(E) K) set.Set[K] {
	out := set.Set[K]{}
	for _, e := range s {
		out.Insert(key(e))
	}
	return out
}
