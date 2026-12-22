package main

import "testing"

func TestValidateRemoval(t *testing.T) {
	for _, tc := range []struct {
		target  string
		matches int
		allowed bool
	}{
		{"abcd", 0, false},
		{"abcd", 1, true},
		{"abcd", 2, false},
		{"*", 2, false},
		{"all", 2, true},
	} {
		if err := validateRemoval(tc.target, tc.matches); (err == nil) != tc.allowed {
			t.Errorf("target %q, %d matches: allowed=%v, got %v", tc.target, tc.matches, tc.allowed, err)
		}
	}
}
