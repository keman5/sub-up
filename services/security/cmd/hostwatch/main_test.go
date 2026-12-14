package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrity(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "*")}
	write := func(name, value string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("original", "one")
	base, err := scan(paths)
	if err != nil {
		t.Fatal(err)
	}
	write("original", "two")
	write("added", "different")
	next, err := scan(paths)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	emit := func(code, subject string) { seen[code]++ }
	changes(base, base, next, emit)
	changes(base, next, next, emit)
	changes(base, next, snapshot{}, emit)
	if seen["file_added"] != 1 || seen["file_changed"] != 1 || seen["file_removed"] != 1 || seen["file_restored"] != 1 {
		t.Fatal(seen)
	}
}
func TestFalcoPrivacy(t *testing.T) {
	data := `{"priority":"Notice","rule":"ignore"}
{"priority":"Warning","rule":"alert","output":"sensitive"}
`
	n := 0
	err := readFalco(strings.NewReader(data), func(code, subject string) {
		if code != "falco_alert" || subject != "alert" {
			t.Errorf("unexpected event %s %s", code, subject)
		}
		n++
	})
	if err != nil || n != 1 {
		t.Fatal(err, n)
	}
}
