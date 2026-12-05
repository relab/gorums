package main

import (
	"strings"
	"testing"

	"golang.org/x/exp/collection/set"
)

func TestSetsSetOfFunc(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want set.Set[int]
	}{
		{name: "Nil", in: nil, want: set.Set[int]{}},
		{name: "Distinct", in: []string{"a", "bb", "ccc"}, want: set.Of(1, 2, 3)},
		{name: "Repeated", in: []string{"a", "b", "cc", "dd", "e"}, want: set.Of(1, 2)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := setOfFunc(tt.in, func(s string) int { return len(s) })
			if !got.Equal(tt.want) {
				t.Errorf("setOfFunc(%q, len) = %v; want %v", strings.Join(tt.in, ","), got, tt.want)
			}
		})
	}
}
