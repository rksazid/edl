package main

import (
	"net/url"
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
	for _, bad := range []string{"", "hello", "ftp://x/y", "https://example.com", "https://example.com/..",
		"https://example.com/a/..%2f..", "https://example.com/a/.zshrc", "https://example.com/a/x%1b%5b2J.dump",
		"https://example.com/a/x%0ay.dump", "https://example.com/a/x%5cy"} {
		if l, err := parseLink(bad); err == nil {
			t.Errorf("accepted %q as %+v", bad, l)
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestAppComesOnlyFromRealS3Links(t *testing.T) {
	for host, want := range map[string]string{
		"https://b.s3.amazonaws.com":                        "my-app",
		"https://b.s3.us-east-1.amazonaws.com":              "my-app",
		"https://my.bucket.s3-ap-southeast-1.amazonaws.com": "my-app",
		"https://b.s3.dualstack.eu-west-2.amazonaws.com":    "my-app",
		"https://b.s3-accelerate.amazonaws.com":             "my-app",
		"http://b.s3.amazonaws.com":                         "",
		"https://example.com":                               "",
		"https://s3.amazonaws.com.example.com":              "",
		"https://ec2-1-2-3-4.compute-1.amazonaws.com":       "",
		"https://s3-123.us-east-1.elb.amazonaws.com":        "",
	} {
		l, err := parseLink(host + "/my-app/x.dump")
		if err != nil || l.herokuApp() != want {
			t.Errorf("%s: app %q, err %v, want %q", host, l.herokuApp(), err, want)
		}
	}
}
