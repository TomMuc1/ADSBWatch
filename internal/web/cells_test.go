package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Table cells are made and shortened in cells.js only (SPEC 9).
func TestCellsOnlyFromCellsJS(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cells := read("static/cells.js")
	block := regexp.MustCompile(`(?s)var MAX = \{(.*?)\};`).FindStringSubmatch(cells)
	if block == nil {
		t.Fatal("no table of lengths in cells.js")
	}
	fields := map[string]bool{}
	for _, m := range regexp.MustCompile(`(\w+): \d+`).FindAllStringSubmatch(block[1], -1) {
		fields[m[1]] = true
	}
	files, _ := filepath.Glob("static/*.html")
	scripts, _ := filepath.Glob("static/*.js")
	// A td made by script: createElement, a helper taking the tag, or markup in a string.
	makes := regexp.MustCompile(`["']td["']|["'` + "`" + `][^"'` + "`" + `\n]*<td\b`)
	// Every use of a field: Cells.td("x", cell(tr, "x", and the lists of the detail page and the days.
	uses := regexp.MustCompile(`(?:Cells\.td\(|\bcell\(tr, )"(\w+)"`)
	used := 0
	for _, f := range append(files, scripts...) {
		name := filepath.Base(f)
		if name == "cells.js" || name == "manual.html" {
			continue
		}
		src := read(f)
		if name == "index.html" { // the three fixed cells of the status tile
			if n := strings.Count(src, "<tr><td>"); n != 3 {
				t.Errorf("index.html: %d fixed cells, want the 3 of the status tile", n)
			}
			src = strings.ReplaceAll(src, "<tr><td>", "<tr>")
		}
		if m := makes.FindString(src); m != "" {
			t.Errorf("%s makes a table cell itself (%s): use Cells.td or Cells.free", name, m)
		}
		if strings.Contains(src, "Cells.") && !strings.HasSuffix(name, ".js") && !strings.Contains(src, `<script src="cells.js">`) {
			t.Errorf("%s does not load cells.js", name)
		}
		if strings.Contains(src, "opc\"") || strings.Contains(src, ".opc") {
			t.Errorf("%s still has the class opc", name)
		}
		for _, m := range uses.FindAllStringSubmatch(src, -1) {
			used++
			if !fields[m[1]] {
				t.Errorf("%s: unknown field %q", name, m[1])
			}
		}
	}
	if used < 30 {
		t.Errorf("only %d uses of a field found", used)
	}
	cols := regexp.MustCompile(`\{ k:"(\w+)"`).FindAllStringSubmatch(read("static/index.html"), -1)
	if len(cols) < 20 {
		t.Fatalf("%d columns of the live list found", len(cols))
	}
	for _, m := range cols {
		if !fields[m[1]] {
			t.Errorf("live list: column %q has no length in cells.js", m[1])
		}
	}
}
