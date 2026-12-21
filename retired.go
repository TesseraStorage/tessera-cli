package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// Tessera launches as storage only: put bytes, get bytes, pay. Folder sync,
// the drop-in folder, its background watcher and share links are not part of
// it. The commands stay recognised so scripts and older habits get a clear
// answer instead of "Unknown command", and they exit non-zero. Their code is
// kept in the tree but is not reachable from the command line.
var notAvailableYetCommands = map[string]bool{
	"share": true,
	"fetch": true,
}

// serviceNotAvailableYet lists service subcommands that are still disabled.
// Folder sync is available again, so install, start and restart work.
var serviceNotAvailableYet = map[string]bool{}

func notAvailableYetMessage(cmd string) string {
	exe := filepath.Base(os.Args[0])
	return fmt.Sprintf("'%s %s' is not available yet.\n"+
		"Use '%s upload <path>' and '%s download <path>' to store and get back files.",
		exe, cmd, exe, exe)
}

// notAvailableYet prints the message for a retired-for-now command and exits 1.
func notAvailableYet(cmd string) {
	fmt.Fprintln(os.Stderr, "ERROR: "+notAvailableYetMessage(cmd))
	exitWithNotices(1)
}
