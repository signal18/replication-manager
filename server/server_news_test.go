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
	write(newsJSON("2099-01-01T00:00:00Z", "new-card"))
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

	// the valid file delivered again after a refusal: read again, the refusal gone
	write(newsJSON("2099-01-01T00:00:00Z", "new-card"))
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
	write(newsJSON("2099-01-01T00:00:00Z", "new-card"))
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
