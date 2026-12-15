// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"fmt"
	"hash"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/news"
)

func newsTestRepman(t *testing.T) (*ReplicationManager, func(content string)) {
	t.Helper()
	dir := t.TempDir()
	pull := filepath.Join(dir, ".pull")
	if err := os.MkdirAll(pull, 0755); err != nil {
		t.Fatal(err)
	}
	repman := &ReplicationManager{
		Conf:           &config.Config{WorkingDir: dir, News: true, Secrets: config.NewSecrets(nil)},
		ModTimes:       map[string]time.Time{},
		CheckSumConfig: map[string]hash.Hash{},
		Logrus:         log.New(),
		ConfigManager:  newConfigManagerForTest(),
	}
	step := 0
	write := func(content string) {
		t.Helper()
		p := filepath.Join(pull, newsPullFile)
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		// a distinct modification time at each write, as a new pull gives
		step++
		at := time.Now().Add(time.Duration(step-100) * time.Minute)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return repman, write
}

// soon is a generated date newer than the embedded panel and within the day ahead allowed.
func soon() string { return time.Now().Add(time.Hour).UTC().Format(time.RFC3339) }

func newsJSON(generated, cardID string) string {
	return fmt.Sprintf(`{"version":1,"generated":%q,"panel":{"title":"Signal18 news","cards":[{"id":%q,"kind":"blog","title":"A post","link":"https://www.signal18.io/blog/a"}]}}`, generated, cardID)
}

func getNews(t *testing.T, repman *ReplicationManager) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	repman.handlerMuxNews(rec, httptest.NewRequest("GET", "/api/news", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return out
}

func firstCardID(out map[string]any) string {
	cards, _ := out["panel"].(map[string]any)["cards"].([]any)
	if len(cards) == 0 {
		return ""
	}
	return cards[0].(map[string]any)["id"].(string)
}

// The newer valid panel wins between the embedded one and the delivered one; a refused delivered
// file keeps the panel read before (GINF006 says why); a delivered file gone leaves the embedded one.
func TestNewsDeliveredSelection(t *testing.T) {
	embedded, err := news.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	repman, write := newsTestRepman(t)

	// nothing delivered: the embedded panel
	repman.loadNewsFromPull()
	if out := getNews(t, repman); out["source"] != news.SourceEmbedded || out["generated"] != embedded.Generated {
		t.Fatalf("no delivery: %v %v", out["source"], out["generated"])
	}

	// a delivered panel older than the embedded one: the embedded one stays
	write(newsJSON("2020-01-01T00:00:00Z", "old-card"))
	repman.loadNewsFromPull()
	if out := getNews(t, repman); out["source"] != news.SourceEmbedded {
		t.Fatalf("older delivered panel shown: %v", out["source"])
	}

	// a newer one: shown
	write(newsJSON(soon(), "new-card"))
	repman.loadNewsFromPull()
	if out := getNews(t, repman); out["source"] != news.SourceDelivered || firstCardID(out) != "new-card" {
		t.Fatalf("newer delivered panel not shown: %v %s", out["source"], firstCardID(out))
	}
	if repman.newsRefused.Load() != nil {
		t.Fatal("a valid file left a refusal")
	}

	// an invalid one (http link, SVG image, broken JSON, too large): refused, the previous one kept
	for name, bad := range map[string]string{
		"http link": strings.Replace(newsJSON("2099-02-01T00:00:00Z", "bad"), "https://", "http://", 1),
		"svg":       strings.Replace(newsJSON("2099-02-01T00:00:00Z", "bad"), `"kind":"blog"`, `"kind":"blog","image":"data:image/svg+xml;base64,PHN2Zy8+"`, 1),
		"broken":    `{"version":1,`,
		"too large": `{"pad":"` + strings.Repeat("x", news.MaxFileBytes) + `"}`,
	} {
		write(bad)
		repman.loadNewsFromPull()
		if out := getNews(t, repman); out["source"] != news.SourceDelivered || firstCardID(out) != "new-card" {
			t.Fatalf("%s: previous panel not kept: %v %s", name, out["source"], firstCardID(out))
		}
		if repman.newsRefused.Load() == nil {
			t.Fatalf("%s: no refusal recorded", name)
		}
	}

	// a panel dated far ahead of the clock: refused, it would win over every later release
	write(newsJSON(time.Now().Add(72*time.Hour).UTC().Format(time.RFC3339), "future"))
	repman.loadNewsFromPull()
	if out := getNews(t, repman); firstCardID(out) != "new-card" || repman.newsRefused.Load() == nil {
		t.Fatalf("future generated date accepted: %s", firstCardID(out))
	}

	// the valid file delivered again after a refusal: read again, the refusal gone
	write(newsJSON(soon(), "new-card"))
	repman.loadNewsFromPull()
	if repman.newsRefused.Load() != nil {
		t.Fatal("the same valid file after a refusal is not read again")
	}

	// the file gone: the embedded panel again
	os.Remove(filepath.Join(repman.Conf.WorkingDir, ".pull", newsPullFile))
	repman.loadNewsFromPull()
	if out := getNews(t, repman); out["source"] != news.SourceEmbedded {
		t.Fatalf("delivered file gone: %v", out["source"])
	}
}

// news off: no panel, the API answers an empty object, no state; the global setting switches it.
func TestNewsOffSwitch(t *testing.T) {
	repman, write := newsTestRepman(t)
	write(newsJSON(soon(), "new-card"))
	repman.loadNewsFromPull()

	if err := repman.switchRepmanSetting("news"); err != nil {
		t.Fatal(err)
	}
	if repman.Conf.News {
		t.Fatal("switch did not turn news off")
	}
	if out := getNews(t, repman); len(out) != 0 {
		t.Fatalf("news off answered %v", out)
	}
	if f, _ := repman.currentNews(); f != nil {
		t.Fatal("news off still has a panel")
	}

	if err := repman.setRepmanSetting("news", "on"); err != nil {
		t.Fatal(err)
	}
	if out := getNews(t, repman); firstCardID(out) != "new-card" {
		t.Fatalf("news on again: %v", out)
	}
	if !config.IsScope("news", "server") {
		t.Fatal("news is not an instance (scope server) setting")
	}
}

// Views: only the cards of the panel shown, none when news is off; news-views.json written by the
// save callback at most once a day, again on a new day or at a clean stop; read back at a restart.
func TestNewsViewsCountAndWrite(t *testing.T) {
	repman, write := newsTestRepman(t)
	write(newsJSON(soon(), "new-card"))
	repman.loadNewsFromPull()
	// days in the past: a restart reads the file back relative to the real clock
	day := time.Now().UTC().Truncate(24 * time.Hour).AddDate(0, 0, -3).Add(10 * time.Hour)
	file := filepath.Join(repman.Conf.WorkingDir, newsViewsFile)

	if n := repman.recordNewsViews("alice", []string{"new-card", "not-in-panel"}, day); n != 1 {
		t.Fatalf("counted %d", n)
	}
	if n := repman.recordNewsViews("", []string{"new-card"}, day); n != 0 {
		t.Fatal("an unknown user counted")
	}
	repman.Conf.News = false
	if n := repman.recordNewsViews("bob", []string{"new-card"}, day); n != 0 {
		t.Fatal("counted with news off")
	}
	repman.Conf.News = true

	readViews := func() news.ViewsReport {
		t.Helper()
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var r news.ViewsReport
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	repman.writeNewsViewsFile(day)
	if r := readViews(); len(r.Days) != 1 || r.Days[0].Cards["new-card"].Views != 1 {
		t.Fatalf("written %+v", r)
	}
	// more views the same day: not written again (T17)
	repman.recordNewsViews("bob", []string{"new-card"}, day.Add(time.Hour))
	repman.writeNewsViewsFile(day.Add(time.Hour))
	if r := readViews(); r.Days[0].Cards["new-card"].Views != 1 {
		t.Fatal("written twice the same day")
	}
	// the next day: written, with the day before complete
	repman.writeNewsViewsFile(day.Add(24 * time.Hour))
	if r := readViews(); r.Days[0].Cards["new-card"].Views != 2 {
		t.Fatalf("next day: %+v", r.Days)
	}
	// a clean stop writes what was counted since, the same day
	repman.recordNewsViews("carol", []string{"new-card"}, day.Add(25*time.Hour))
	repman.newsViewsState.flushOnSave.Store(true)
	repman.writeNewsViewsFile(day.Add(25 * time.Hour))
	if r := readViews(); len(r.Days) != 2 || r.Days[1].Cards["new-card"].Views != 1 {
		t.Fatalf("stop flush: %+v", r.Days)
	}
	b, _ := os.ReadFile(file)
	for _, who := range []string{"alice", "bob", "carol"} {
		if strings.Contains(string(b), who) {
			t.Fatalf("%s in news-views.json", who)
		}
	}

	// a restart reads the counts back
	again, _ := newsTestRepman(t)
	again.Conf.WorkingDir = repman.Conf.WorkingDir
	r := again.newsViews().Snapshot(time.Now())
	total := 0
	for _, d := range r.Days {
		total += d.Cards["new-card"].Views
	}
	if total != 3 {
		t.Fatalf("read back %d views", total)
	}

	// the handler refuses a body that does not decode
	rec := httptest.NewRecorder()
	repman.handlerMuxNewsViews(rec, httptest.NewRequest("POST", "/api/news/views", strings.NewReader("{")))
	if rec.Code != 400 {
		t.Fatalf("bad body: %d", rec.Code)
	}
}
