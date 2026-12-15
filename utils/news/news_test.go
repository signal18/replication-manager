// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package news

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var (
	pngBytes  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")
	webpBytes = []byte("RIFF\x10\x00\x00\x00WEBPVP8 ")
	jpegBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
)

func dataURI(mime string, b []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func validCard() Card {
	return Card{ID: "blog-1", Kind: "blog", Title: "A post", Text: "One line.",
		Image: dataURI("image/webp", webpBytes), Link: "https://www.signal18.io/blog/a-post",
		Date: "2026-12-14", CTA: "Read"}
}

func encode(t *testing.T, f File) []byte {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func validFile(cards ...Card) File {
	if cards == nil {
		cards = []Card{validCard()}
	}
	return File{Version: 1, Generated: "2026-12-15T10:00:00Z", Panel: Panel{Title: "Signal18 news", Cards: cards}}
}

func TestParseValid(t *testing.T) {
	png := validCard()
	png.ID, png.Image = "png", dataURI("image/png", pngBytes)
	jpg := validCard()
	jpg.ID, jpg.Image = "jpg", dataURI("image/jpeg", jpegBytes)
	odd := Card{ID: "odd-kind", Kind: "something-new", Title: "No image, no link"}
	f, err := Parse(encode(t, validFile(validCard(), png, jpg, odd)))
	if err != nil {
		t.Fatalf("valid file refused: %v", err)
	}
	if len(f.Panel.Cards) != 4 || !f.GeneratedAt().Equal(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("parsed %+v", f)
	}
	// a source in the file is never taken from it
	src := validFile()
	src.Source = SourceEmbedded
	if f, err := Parse(encode(t, src)); err != nil || f.Source != "" {
		t.Fatalf("source read from the file: %v %q", err, f.Source)
	}
}

func TestParseRefused(t *testing.T) {
	big := make([]byte, MaxImageBytes+1)
	copy(big, pngBytes)
	cases := map[string]func(f *File){
		"version":             func(f *File) { f.Version = 2 },
		"generated":           func(f *File) { f.Generated = "15/12/2026" },
		"no id":               func(f *File) { f.Panel.Cards[0].ID = "" },
		"no title":            func(f *File) { f.Panel.Cards[0].Title = "  " },
		"long title":          func(f *File) { f.Panel.Cards[0].Title = strings.Repeat("é", MaxTitleLen+1) },
		"long text":           func(f *File) { f.Panel.Cards[0].Text = strings.Repeat("a", MaxTextLen+1) },
		"long kind":           func(f *File) { f.Panel.Cards[0].Kind = strings.Repeat("k", MaxKindLen+1) },
		"long cta":            func(f *File) { f.Panel.Cards[0].CTA = strings.Repeat("c", MaxCTALen+1) },
		"long panel title":    func(f *File) { f.Panel.Title = strings.Repeat("p", MaxPanelTitleLen+1) },
		"control char":        func(f *File) { f.Panel.Cards[0].Text = "a\x1bb" },
		"http link":           func(f *File) { f.Panel.Cards[0].Link = "http://www.signal18.io/blog" },
		"javascript link":     func(f *File) { f.Panel.Cards[0].Link = "javascript:alert(1)" },
		"relative link":       func(f *File) { f.Panel.Cards[0].Link = "/blog" },
		"link with userinfo":  func(f *File) { f.Panel.Cards[0].Link = "https://u:p@www.signal18.io/" },
		"svg image":           func(f *File) { f.Panel.Cards[0].Image = dataURI("image/svg+xml", []byte("<svg/>")) },
		"gif image":           func(f *File) { f.Panel.Cards[0].Image = dataURI("image/gif", []byte("GIF89a")) },
		"remote image":        func(f *File) { f.Panel.Cards[0].Image = "https://www.signal18.io/a.png" },
		"not base64":          func(f *File) { f.Panel.Cards[0].Image = "data:image/png,rawdata" },
		"bad base64":          func(f *File) { f.Panel.Cards[0].Image = "data:image/png;base64,%%%" },
		"type mismatch":       func(f *File) { f.Panel.Cards[0].Image = dataURI("image/png", webpBytes) },
		"svg labelled as png": func(f *File) { f.Panel.Cards[0].Image = dataURI("image/png", []byte("<svg/>")) },
		"big image":           func(f *File) { f.Panel.Cards[0].Image = dataURI("image/png", big) },
		"date":                func(f *File) { f.Panel.Cards[0].Date = "14/12/2026" },
		"from":                func(f *File) { f.Panel.Cards[0].From = "2026-13-01" },
		"until":               func(f *File) { f.Panel.Cards[0].Until = "tomorrow" },
		"until before from": func(f *File) {
			f.Panel.Cards[0].From, f.Panel.Cards[0].Until = "2026-12-20", "2026-12-19"
		},
		"duplicate id": func(f *File) { f.Panel.Cards = append(f.Panel.Cards, f.Panel.Cards[0]) },
		"too many cards": func(f *File) {
			for i := 0; i < MaxCards; i++ {
				c := validCard()
				c.ID = c.ID + "-" + strings.Repeat("x", i+1)
				f.Panel.Cards = append(f.Panel.Cards, c)
			}
		},
	}
	for name, mutate := range cases {
		f := validFile()
		mutate(&f)
		if _, err := Parse(encode(t, f)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Parse([]byte("{not json")); err == nil {
		t.Error("broken JSON accepted")
	}
	oversized := append([]byte(`{"version":1,"generated":"2026-12-15T10:00:00Z","panel":{"title":"`), make([]byte, MaxFileBytes)...)
	if _, err := Parse(oversized); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("oversized file: %v", err)
	}
}

func TestNewer(t *testing.T) {
	older, _ := Parse(encode(t, validFile()))
	nf := validFile()
	nf.Generated = "2026-12-16T00:00:00Z"
	newer, _ := Parse(encode(t, nf))
	if Newer(older, newer) != newer || Newer(newer, older) != newer {
		t.Fatal("the later generated date does not win")
	}
	if Newer(nil, older) != older || Newer(older, nil) != older || Newer(nil, nil) != nil {
		t.Fatal("nil handling")
	}
	same, _ := Parse(encode(t, validFile()))
	if Newer(older, same) != older {
		t.Fatal("equal dates: the first must win")
	}
}

func TestVisibleWindow(t *testing.T) {
	always := validCard()
	always.ID = "always"
	future := validCard()
	future.ID, future.From = "future", "2026-12-20"
	past := validCard()
	past.ID, past.Until = "past", "2026-12-14"
	today := validCard()
	today.ID, today.From, today.Until = "today", "2026-12-15", "2026-12-15"
	f, err := Parse(encode(t, validFile(always, future, past, today)))
	if err != nil {
		t.Fatal(err)
	}
	v := f.Visible(time.Date(2026, 12, 15, 23, 59, 0, 0, time.UTC), SourceDelivered)
	var ids []string
	for _, c := range v.Panel.Cards {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "always,today" || v.Source != SourceDelivered {
		t.Fatalf("visible = %v (%s)", ids, v.Source)
	}
	if len(f.Panel.Cards) != 4 || f.Source != "" {
		t.Fatal("Visible changed the shared file")
	}
	if (*File)(nil).Visible(time.Now(), SourceEmbedded) != nil {
		t.Fatal("nil file")
	}
}

// The panel shipped in the binary must always parse: a release never ships without a panel.
func TestEmbeddedIsValid(t *testing.T) {
	f, err := Embedded()
	if err != nil || f == nil || len(f.Panel.Cards) == 0 {
		t.Fatalf("embedded panel: %v", err)
	}
	if len(defaultJSON) > MaxFileBytes {
		t.Fatalf("embedded panel is %d bytes", len(defaultJSON))
	}
}
