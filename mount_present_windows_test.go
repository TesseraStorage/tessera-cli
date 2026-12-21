//go:build windows

package main

import "testing"

func TestWindowsDriveRoot(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{`Z:`, `Z:`, true},
		{`Z:\`, `Z:`, true},
		{`z:/`, `Z:`, true},
		{`Z`, `Z:`, true},
		{`C:\Users\runner\Temp\mnt`, ``, false},
		{`C:\Users\RUNNER~1\AppData\Local\Temp\001`, ``, false},
	}
	for _, tc := range cases {
		got, ok := windowsDriveRoot(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("windowsDriveRoot(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
