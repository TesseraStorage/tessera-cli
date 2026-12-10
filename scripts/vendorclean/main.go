//go:build ignore

// Command vendorclean post-processes vendor/ after `go mod vendor`.
//
// The two Tessera forks vendored here (go.sia.tech/indexd and
// go.sia.tech/siastorage) are private trees. Their comments carry internal
// working notes that do not belong in this public repository, so this tool
// rewrites only the vendored copies of those two modules:
//
//   - every comment is removed except compiler directives (//go:..., // +build,
//     //nolint, //lint:);
//   - a few internal identifiers and log keys are renamed (see renames below);
//     the rename is applied to every vendored file of both modules, so callers
//     across packages stay consistent;
//   - Markdown and *.mmdb files in those module directories are deleted, as
//     are Go files left with nothing but a package clause.
//
// Code is otherwise unchanged and the result is gofmt'd. Run it through
// scripts/vendor.sh, never by hand-editing vendor/. `-check` only verifies
// that nothing listed in denied remains (CI runs it).
//
//	go run scripts/vendorclean/main.go          # rewrite vendor/
//	go run scripts/vendorclean/main.go -check   # verify, exit 1 on a finding
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var roots = []string{
	"vendor/go.sia.tech/indexd",
	"vendor/go.sia.tech/siastorage",
}

// renames maps internal identifiers to neutral ones.
var renames = map[string]string{
	"filterCheapestCandidates": "filterRepairCandidates",
	"egressPrices":             "hostCosts",
	"egressPriceMap":           "hostCostMap",
	"priceOf":                  "costOf",
	"priceReasons":             "termsReasons",
	"IsPriceReason":            "IsTermsReason",
	"HasOnlyPriceFailures":     "HasOnlyTermsFailures",
}

// logKeys maps internal structured-log keys to neutral ones.
var logKeys = map[string]string{
	`"selectedMinEgressPrice"`:     `"selectedMin"`,
	`"selectedMedianEgressPrice"`:  `"selectedMedian"`,
	`"selectedMaxEgressPrice"`:     `"selectedMax"`,
	`"availableMedianEgressPrice"`: `"availableMedian"`,
	`"availableMaxEgressPrice"`:    `"availableMax"`,
}

// denied must not appear anywhere under roots after cleaning.
var denied = regexp.MustCompile(`(?i)sonnet|FINDINGS-[a-z0-9]|filterCheapestCandidates|priceReasons|egressPrices|TESSERA FORK`)

func keepComment(c *ast.Comment) bool {
	t := c.Text
	return strings.HasPrefix(t, "//go:") || strings.HasPrefix(t, "// +build") ||
		strings.HasPrefix(t, "//nolint") || strings.HasPrefix(t, "//lint:")
}

// emptyGo reports whether a Go file declares nothing.
func emptyGo(path string, src []byte) bool {
	if !strings.HasSuffix(path, ".go") {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments)
	return err == nil && len(f.Decls) == 0 && len(f.Comments) == 0
}

func cleanGo(path string) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return err
	}
	var kept []*ast.CommentGroup
	for _, g := range f.Comments {
		var list []*ast.Comment
		for _, c := range g.List {
			if keepComment(c) {
				list = append(list, c)
			}
		}
		if len(list) > 0 {
			kept = append(kept, &ast.CommentGroup{List: list})
		}
	}
	f.Comments = kept
	f.Doc = nil
	if len(f.Decls) == 0 && len(kept) == 0 {
		return os.Remove(path)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if to, ok := renames[x.Name]; ok {
				x.Name = to
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if to, ok := logKeys[x.Value]; ok {
					x.Value = to
				}
			}
		case *ast.FuncDecl:
			x.Doc = nil
		case *ast.GenDecl:
			x.Doc = nil
		case *ast.TypeSpec:
			x.Doc, x.Comment = nil, nil
		case *ast.ValueSpec:
			x.Doc, x.Comment = nil, nil
		case *ast.Field:
			x.Doc, x.Comment = nil, nil
		case *ast.ImportSpec:
			x.Doc, x.Comment = nil, nil
		}
		return true
	})
	var buf bytes.Buffer
	cfg := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	if err := cfg.Fprint(&buf, fset, f); err != nil {
		return err
	}
	out, err := format.Source(buf.Bytes())
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if bytes.Equal(out, src) {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, info.Mode().Perm())
}

func main() {
	check := flag.Bool("check", false, "only verify; exit 1 if internal text remains")
	flag.Parse()

	var findings []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if *check {
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for i, line := range strings.Split(string(b), "\n") {
					if denied.MatchString(line) {
						findings = append(findings, fmt.Sprintf("%s:%d: %s", path, i+1, strings.TrimSpace(line)))
					}
				}
				if strings.HasSuffix(path, ".md") || strings.HasSuffix(path, ".mmdb") || emptyGo(path, b) {
					findings = append(findings, path+": file should have been removed")
				}
				return nil
			}
			switch {
			case strings.HasSuffix(path, ".md"), strings.HasSuffix(path, ".mmdb"):
				return os.Remove(path)
			case strings.HasSuffix(path, ".go"):
				return cleanGo(path)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "vendorclean:", err)
			os.Exit(1)
		}
	}
	if *check && len(findings) > 0 {
		fmt.Fprintln(os.Stderr, "vendorclean: internal text left in vendor/ (run scripts/vendor.sh):")
		for _, f := range findings {
			fmt.Fprintln(os.Stderr, "  "+f)
		}
		os.Exit(1)
	}
}
