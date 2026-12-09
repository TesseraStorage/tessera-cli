package main

import "testing"

func TestHs(t *testing.T) {
	if len(hs()) != 1 {
		t.Fatal("want one option")
	}
}
