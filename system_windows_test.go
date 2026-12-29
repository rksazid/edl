package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNamesOnWindows(t *testing.T) {
	for name, want := range map[string]bool{
		"a.zip": true, "report 1.pdf": true, "naïve.txt": true, "console.txt": true,
		"NUL": false, "nul": false, "COM1": false, "a.zip:hidden": false, "C:a.zip": false,
		"what?.zip": false, "a|b": false, "a.": false, "a ": false,
	} {
		if allowedName(name) != want {
			t.Errorf("%q: allowed %v, want %v", name, !want, want)
		}
	}
	l, err := parseLink("https://example.com/files/12:30.zip")
	if err != nil {
		t.Fatal(err)
	}
	if got := l.localName("", mustURL(t, "https://example.com/files/12:30.zip")); got != "download" {
		t.Errorf("saved as %q", got)
	}
}

func TestWritingAtTheEndFirst(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "large"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, ok := freeSpace(filepath.Dir(f.Name()))
	if !ok {
		t.Fatal("the free space is not known")
	}
	allowGaps(f)
	const size = 2 << 30
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("end"), size-3); err != nil {
		t.Fatal(err)
	}
	if after, _ := freeSpace(filepath.Dir(f.Name())); before-after > size/2 {
		t.Errorf("the gap takes %s", bytesText(before-after))
	}
}
