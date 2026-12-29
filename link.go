package main

import (
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// fileLink is a download link, split into the parts edl needs.
type fileLink struct {
	raw       string
	key       string    // path on the server; on S3, the object key inside the bucket
	fileName  string    // last part of the key, safe to use as a local file name; may be empty
	site      string    // who serves it: the scheme and host, or "s3:" and the bucket
	onS3      bool      // served by S3 itself, over https
	expiresAt time.Time // zero when the link does not say
}

func parseLink(raw string) (fileLink, error) {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fileLink{}, errors.New("that is not a download link (it should start with https://)")
	}
	l := fileLink{raw: raw, key: strings.TrimPrefix(u.Path, "/"), site: u.Scheme + "://" + strings.ToLower(u.Host), expiresAt: linkExpiry(u.Query())}
	// Path-style S3 links carry the bucket as the first path segment.
	if m := s3Host.FindStringSubmatch(u.Hostname()); m != nil {
		bucket := strings.TrimSuffix(m[1], ".")
		if bucket == "" {
			bucket, l.key, _ = strings.Cut(l.key, "/")
		}
		if u.Scheme == "https" {
			l.onS3, l.site = true, "s3:"+bucket
		}
	}
	if l.key == "" {
		if u.RawQuery == "" {
			return fileLink{}, errors.New("that link does not name a file")
		}
		return l, nil // the server may still give the file a name
	}
	l.fileName = path.Base(l.key)
	if len(l.fileName) > maxName {
		l.fileName = "" // a token, not a name
	} else if !safeName(l.fileName) {
		return fileLink{}, fmt.Errorf("that link has an unsafe file name (%q)", l.fileName)
	}
	return l, nil
}

const maxName = 200 // file systems allow 255, and edl adds ".part.json.tmp"

// safeName reports whether a name that came from outside can be used for a
// local file. It must not leave the folder, create a hidden file, or send
// control codes to the terminal.
func safeName(name string) bool {
	unprintable := func(r rune) bool { return !unicode.IsPrint(r) }
	return name != "" && len(name) <= maxName && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, `/\`) && !strings.ContainsFunc(name, unprintable)
}

// linkExpiry reads the expiry time from the signed links of the large storage
// services. It is zero when the link does not say.
func linkExpiry(q url.Values) time.Time {
	for _, vendor := range []string{"X-Amz-", "X-Goog-"} {
		signed, err := time.Parse("20060102T150405Z", q.Get(vendor+"Date"))
		secs, err2 := strconv.Atoi(q.Get(vendor + "Expires"))
		if err == nil && err2 == nil {
			return signed.Add(time.Duration(secs) * time.Second)
		}
	}
	if q.Has("sig") { // Azure
		if t, err := time.Parse(time.RFC3339, q.Get("se")); err == nil {
			return t
		}
	}
	if q.Has("Signature") { // CloudFront, and older S3 and Google links
		if secs, err := strconv.ParseInt(q.Get("Expires"), 10, 64); err == nil {
			return time.Unix(secs, 0)
		}
	}
	return time.Time{}
}

// progressName matches the files that hold unfinished downloads, in any case
// because most Macs ignore it in file names.
var progressName = regexp.MustCompile(`(?i)\.part($|\.json)`)

// localName picks a name for the file: what the server calls it, or else the
// name in the link, or in the address the link leads to.
func (l fileLink) localName(disposition string, final *url.URL) string {
	// A name from the server must not pass for the saved progress of another file.
	usable := func(name string) bool {
		return safeName(name) && allowedName(name) && !progressName.MatchString(name)
	}
	if _, params, err := mime.ParseMediaType(disposition); err == nil && usable(params["filename"]) {
		return params["filename"]
	}
	end := path.Base(final.Path)
	if !usable(end) {
		end = ""
	}
	own := l.fileName
	if !allowedName(own) {
		own = ""
	}
	for _, name := range []string{own, end} {
		if path.Ext(name) != "" {
			return name
		}
	}
	for _, name := range []string{own, end} {
		if name != "" {
			return name
		}
	}
	return "download"
}

// mayReplace returns an error when a new link cannot be for the same file.
// Outside S3 the path may hold a token, so there the name is enough. The size
// and version are always compared too, but another site could copy those.
func (l fileLink) mayReplace(old fileLink) error {
	if l.key != old.key && (old.onS3 || l.fileName != old.fileName) {
		return fmt.Errorf("that link is for a different file (%s)", l.fileName)
	}
	if l.site != old.site {
		return errors.New("that link is for a different site, so it cannot continue this download")
	}
	return nil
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

// herokuApp works out which app a database backup belongs to, and is empty for
// any other file. Backups live in a folder named after the app, or in a shared
// folder with the app in the file name.
func (l fileLink) herokuApp() string {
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
