package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckedEdit(t *testing.T) {
	root := t.TempDir()
	w := Files(WithWorkspace(context.Background(), root, ""))
	file := filepath.Join(root, "note.txt")
	check := func(ok bool) func(string, error) {
		return func(s string, e error) {
			if e != nil || strings.Contains(s, "\"success\":true") != ok {
				t.Fatalf("%v %s", e, s)
			}
		}
	}
	check(false)(w.EditFile("note.txt", "x"))
	check(true)(w.CreateFile("note.txt"))
	check(true)(w.EditFile("work/note.txt", "draft"))
	check(true)(w.ReadFile("note.txt"))
	if err := os.WriteFile(file, []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)(w.EditFile("note.txt", "overwrite"))
	check(false)(w.verify(file, "note.txt", []byte("wrong")))
	check(false)(w.EditFile("../note.txt", "unsafe"))
	check(false)(w.CreateFile("note.txt"))
	got, _ := os.ReadFile(file)
	if string(got) != "external" {
		t.Fatal(string(got))
	}
}
