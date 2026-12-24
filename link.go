package main

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// backupLink is a presigned download link, split into the parts bdl needs.
type backupLink struct {
	raw       string
	key       string    // object key inside the bucket, such as "my-app/my-app-01-02-2026-1767312000.dump"
	fileName  string    // last part of the key, safe to use as a local file name
	onS3      bool      // served by S3 itself, over https
	expiresAt time.Time // zero when the link does not say
}

func parseLink(raw string) (backupLink, error) {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return backupLink{}, errors.New("that is not a download link (it should start with https://)")
	}
	l := backupLink{raw: raw, key: strings.TrimPrefix(u.Path, "/")}
	// Path-style S3 links carry the bucket as the first path segment.
	if m := s3Host.FindStringSubmatch(u.Hostname()); m != nil {
		l.onS3 = u.Scheme == "https"
		if m[1] == "" {
			_, l.key, _ = strings.Cut(l.key, "/")
		}
	}
	l.fileName = path.Base(l.key)
	if l.key == "" || strings.ContainsAny(l.fileName, `/\`) {
		return backupLink{}, errors.New("that link does not name a file")
	}
	// The name comes from the link, so it must not create a hidden file or send
	// control codes to the terminal.
	unprintable := func(r rune) bool { return !unicode.IsPrint(r) }
	if strings.HasPrefix(l.fileName, ".") || strings.ContainsFunc(l.fileName, unprintable) {
		return backupLink{}, fmt.Errorf("that link has an unsafe file name (%q)", l.fileName)
	}
	q := u.Query()
	if signed, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date")); err == nil {
		if secs, err := strconv.Atoi(q.Get("X-Amz-Expires")); err == nil {
			l.expiresAt = signed.Add(time.Duration(secs) * time.Second)
		}
	}
	return l, nil
}

// These patterns are strict on purpose: both values end up in a command that
// runs on a Heroku dyno, and they come from a link somebody pasted.
var (
	appName      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,28}[a-z0-9]$`)
	safeKey      = regexp.MustCompile(`^[A-Za-z0-9_][\w.-]*/[A-Za-z0-9_][\w.-]*\.dump$`)
	datedBackup  = regexp.MustCompile(`^(.+)-\d{2}-\d{2}-\d{4}-\d+\.dump$`)
	sharedFolder = "database_backups"

	// Real S3 endpoints only: anybody can get other names under amazonaws.com.
	s3Host = regexp.MustCompile(`^(.+\.)?s3(?:-accelerate)?(?:[.-](?:dualstack\.)?[a-z]{2}(?:-[a-z]+)+-\d)?\.amazonaws\.com$`)
)

// herokuApp works out which app a backup belongs to. Backups live in a folder
// named after the app, or in a shared folder with the app in the file name.
func (l backupLink) herokuApp() string {
	if !l.onS3 || !safeKey.MatchString(l.key) {
		return ""
	}
	folder, file, _ := strings.Cut(l.key, "/")
	if folder == sharedFolder {
		m := datedBackup.FindStringSubmatch(file)
		if m == nil {
			return ""
		}
		folder = m[1]
	}
	if !appName.MatchString(folder) {
		return ""
	}
	return folder
}
