// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package news is the News panel of the dashboard: one JSON file of cards (blog posts,
// announcements), images embedded in it as data URIs. A default panel ships in the binary
// (default.json, refreshed at each release); the back office may deliver a newer one per
// instance in its -pull repository (news.json). The newer valid one is shown.
//
// Everything here is local and bounded: no network, a file of at most MaxFileBytes, at most
// MaxCards cards, images of at most MaxImageBytes each, bounded text. A file that breaks any rule
// is refused whole, and the caller keeps the panel it had.
// See doc/implementation/utils/news/NEWS_PANEL.md.
package news

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The format version this replication-manager reads, and the bounds of a file.
const (
	FormatVersion = 1

	MaxFileBytes  = 2 << 20   // the whole file, images included
	MaxImageBytes = 200 << 10 // one image, decoded
	MaxCards      = 20

	MaxPanelTitleLen = 80 // characters (runes), not bytes
	MaxIDLen         = 64
	MaxKindLen       = 32
	MaxTitleLen      = 120
	MaxTextLen       = 600
	MaxCTALen        = 40
	MaxSponsorLabel  = 40
	MaxLinkLen       = 2048

	dateLayout = "2006-01-02"
)

// Card is one card of the panel. Kind is a label and a style only (blog, ad, release, ...): an
// unknown kind is shown as a generic card. From and Until (YYYY-MM-DD, both inclusive, UTC) bound
// the days it is shown.
type Card struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Text  string `json:"text,omitempty"`
	Image string `json:"image,omitempty"`
	Link  string `json:"link,omitempty"`
	Date  string `json:"date,omitempty"`
	CTA   string `json:"cta,omitempty"`
	From  string `json:"from,omitempty"`
	Until string `json:"until,omitempty"`
	// SponsorLabel names the sponsor of a card of kind sponsor (e.g. a foundation): the GUI shows it
	// as the card's badge, the card always as sponsored. Required for that kind, refused on another.
	SponsorLabel string `json:"sponsor_label,omitempty"`
}

// KindSponsor is the kind of a sponsored card: chosen and placed by the back office, only shown here.
const KindSponsor = "sponsor"

// Panel is the titled list of cards.
type Panel struct {
	Title string `json:"title"`
	Cards []Card `json:"cards"`
}

// File is a news file. Source is set by replication-manager when it serves the panel (embedded or
// delivered), never read from the file.
type File struct {
	Version   int    `json:"version"`
	Generated string `json:"generated"`
	Panel     Panel  `json:"panel"`
	Source    string `json:"source,omitempty"`

	generatedAt time.Time
}

// Where the panel shown comes from.
const (
	SourceEmbedded  = "embedded"
	SourceDelivered = "delivered"
)

// GeneratedAt is the file's generated date, parsed (zero on a file that was not parsed).
func (f *File) GeneratedAt() time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.generatedAt
}

// Parse decodes and validates a news file. Any broken rule refuses the whole file.
func Parse(data []byte) (*File, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("file is %d bytes, more than %d", len(data), MaxFileBytes)
	}
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("does not decode: %w", err)
	}
	f.Source = ""
	if err := f.validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *File) validate() error {
	if f.Version != FormatVersion {
		return fmt.Errorf("version %d, this replication-manager reads version %d", f.Version, FormatVersion)
	}
	t, err := time.Parse(time.RFC3339, f.Generated)
	if err != nil {
		return fmt.Errorf("generated %q is not an RFC 3339 date", f.Generated)
	}
	f.generatedAt = t
	if err := checkText("panel title", f.Panel.Title, MaxPanelTitleLen, false); err != nil {
		return err
	}
	if len(f.Panel.Cards) > MaxCards {
		return fmt.Errorf("%d cards, more than %d", len(f.Panel.Cards), MaxCards)
	}
	ids := make(map[string]bool, len(f.Panel.Cards))
	for i := range f.Panel.Cards {
		c := &f.Panel.Cards[i]
		if err := c.validate(); err != nil {
			return fmt.Errorf("card %d (%q): %w", i+1, c.ID, err)
		}
		if ids[c.ID] {
			return fmt.Errorf("card %d: id %q used twice", i+1, c.ID)
		}
		ids[c.ID] = true
	}
	return nil
}

func (c *Card) validate() error {
	if err := checkText("id", c.ID, MaxIDLen, true); err != nil {
		return err
	}
	if err := checkText("kind", c.Kind, MaxKindLen, false); err != nil {
		return err
	}
	if err := checkText("title", c.Title, MaxTitleLen, true); err != nil {
		return err
	}
	if err := checkText("text", c.Text, MaxTextLen, false); err != nil {
		return err
	}
	if err := checkText("cta", c.CTA, MaxCTALen, false); err != nil {
		return err
	}
	if err := checkText("sponsor_label", c.SponsorLabel, MaxSponsorLabel, c.Kind == KindSponsor); err != nil {
		return err
	}
	if c.Kind != KindSponsor && c.SponsorLabel != "" {
		return errors.New("sponsor_label on a card that is not of kind sponsor")
	}
	if c.Link != "" {
		if err := checkLink(c.Link); err != nil {
			return err
		}
	}
	if c.Image != "" {
		if err := checkImage(c.Image); err != nil {
			return err
		}
	}
	var from, until time.Time
	var err error
	if c.Date != "" {
		if _, err = time.Parse(dateLayout, c.Date); err != nil {
			return fmt.Errorf("date %q is not YYYY-MM-DD", c.Date)
		}
	}
	if c.From != "" {
		if from, err = time.Parse(dateLayout, c.From); err != nil {
			return fmt.Errorf("from %q is not YYYY-MM-DD", c.From)
		}
	}
	if c.Until != "" {
		if until, err = time.Parse(dateLayout, c.Until); err != nil {
			return fmt.Errorf("until %q is not YYYY-MM-DD", c.Until)
		}
	}
	if c.From != "" && c.Until != "" && until.Before(from) {
		return fmt.Errorf("until %s is before from %s", c.Until, c.From)
	}
	return nil
}

// checkText: valid UTF-8, no control character but newline and tab, at most max characters,
// not empty when required.
func checkText(name, s string, max int, required bool) error {
	if required && strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s is empty", name)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	if n := utf8.RuneCountInString(s); n > max {
		return fmt.Errorf("%s is %d characters, more than %d", name, n, max)
	}
	for _, r := range s {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return fmt.Errorf("%s holds a control character", name)
		}
	}
	return nil
}

// checkLink: an absolute https URL with a host, no credentials in it.
func checkLink(link string) error {
	if len(link) > MaxLinkLen {
		return fmt.Errorf("link is %d bytes, more than %d", len(link), MaxLinkLen)
	}
	u, err := url.Parse(link)
	if err != nil {
		return fmt.Errorf("link does not parse: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("link %q is not an https URL", link)
	}
	if u.User != nil {
		return errors.New("link holds credentials")
	}
	return nil
}

// imageTypes are the image types accepted, with the magic bytes the decoded image starts with.
// SVG is never accepted: it is a document that can carry scripts and fetch external resources.
var imageTypes = map[string]func([]byte) bool{
	"image/png":  func(b []byte) bool { return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) },
	"image/jpeg": func(b []byte) bool { return bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}) },
	"image/webp": func(b []byte) bool {
		return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
	},
}

// checkImage: a data URI "data:image/<png|jpeg|webp>;base64,<data>" whose decoded content is
// that type and at most MaxImageBytes.
func checkImage(img string) error {
	rest, ok := strings.CutPrefix(img, "data:")
	if !ok {
		return errors.New("image is not a data: URI")
	}
	mediaType, data, ok := strings.Cut(rest, ",")
	if !ok {
		return errors.New("image data URI has no data")
	}
	mime, enc, _ := strings.Cut(mediaType, ";")
	match, known := imageTypes[strings.ToLower(mime)]
	if !known {
		return fmt.Errorf("image type %q refused: PNG, JPEG or WebP only", mime)
	}
	if enc != "base64" {
		return errors.New("image data URI is not base64")
	}
	if base64.StdEncoding.DecodedLen(len(data)) > MaxImageBytes+3 {
		return fmt.Errorf("image is more than %d bytes", MaxImageBytes)
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return fmt.Errorf("image base64 does not decode: %w", err)
	}
	if len(raw) > MaxImageBytes {
		return fmt.Errorf("image is %d bytes, more than %d", len(raw), MaxImageBytes)
	}
	if !match(raw) {
		return fmt.Errorf("image content is not %s", mime)
	}
	return nil
}

// Newer is the file with the later generated date, a nil one never wins; on equal dates, a.
func Newer(a, b *File) *File {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.generatedAt.After(a.generatedAt):
		return b
	default:
		return a
	}
}

// Visible is a copy of the file holding only the cards shown on the given day (their from/until
// window, UTC, both days inclusive), its source set. The file itself is never changed: it is
// shared by every request.
func (f *File) Visible(now time.Time, source string) *File {
	if f == nil {
		return nil
	}
	day := now.UTC().Format(dateLayout)
	out := *f
	out.Source = source
	out.Panel.Cards = make([]Card, 0, len(f.Panel.Cards))
	for _, c := range f.Panel.Cards {
		// YYYY-MM-DD compares as a string
		if c.From != "" && day < c.From || c.Until != "" && day > c.Until {
			continue
		}
		out.Panel.Cards = append(out.Panel.Cards, c)
	}
	return &out
}

//go:embed default.json
var defaultJSON []byte

var (
	embeddedOnce sync.Once
	embedded     *File
	embeddedErr  error
)

// Embedded is the panel shipped in this binary, parsed once. A broken embedded file (a test
// catches it before a release) is no panel, never a crash.
func Embedded() (*File, error) {
	embeddedOnce.Do(func() {
		embedded, embeddedErr = Parse(defaultJSON)
	})
	return embedded, embeddedErr
}
