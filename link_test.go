package main

import (
	"testing"
	"time"
)

func TestParseLink(t *testing.T) {
	const sig = "?X-Amz-Date=20260102T030405Z&X-Amz-Expires=60&X-Amz-Signature=abc"
	tests := []struct{ name, in, key, app string }{
		{"app folder", "https://bucket.s3.us-east-1.amazonaws.com/my-app/my-app-01-02-2026-17.dump" + sig, "my-app/my-app-01-02-2026-17.dump", "my-app"},
		{"shared folder", "https://bucket.s3.amazonaws.com/database_backups/my-app-01-02-2026-17.dump" + sig, "database_backups/my-app-01-02-2026-17.dump", "my-app"},
		{"path style", "https://s3.us-east-1.amazonaws.com/my.bucket/my-app/x.dump" + sig, "my-app/x.dump", "my-app"},
		{"quotes and spaces", "  'https://b.s3.amazonaws.com/my-app/x.dump" + sig + "' ", "my-app/x.dump", "my-app"},
		{"undated shared backup", "https://b.s3.amazonaws.com/database_backups/x.dump", "database_backups/x.dump", ""},
		{"not a backup", "https://example.com/files/movie.mp4", "files/movie.mp4", ""},
		{"shell characters", "https://b.s3.amazonaws.com/my-app/x;rm%20-rf%20.dump", "my-app/x;rm -rf .dump", ""},
		{"option as app", "https://b.s3.amazonaws.com/--app/x.dump", "--app/x.dump", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := parseLink(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if l.key != tt.key || l.herokuApp() != tt.app {
				t.Errorf("key %q app %q, want %q %q", l.key, l.herokuApp(), tt.key, tt.app)
			}
		})
	}
	l, _ := parseLink(tests[0].in)
	if want := time.Date(2026, 1, 2, 3, 5, 5, 0, time.UTC); !l.expiresAt.Equal(want) {
		t.Errorf("expires %v, want %v", l.expiresAt, want)
	}
	for _, bad := range []string{"", "hello", "ftp://x/y", "https://example.com", "https://example.com/..", "https://example.com/a/..%2f.."} {
		if l, err := parseLink(bad); err == nil && (l.fileName == ".." || l.key == "") {
			t.Errorf("accepted %q as %+v", bad, l)
		}
	}
}
