// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/utils/news"
	"github.com/signal18/replication-manager/utils/state"
)

// newsPullFile is the News panel the back office delivers in the -pull repository, and the key
// its change detection is kept under (readPullJSONMax).
const (
	newsPullFile = "news.json"
	newsPullKey  = "news"
	// newsMaxFutureGenerated: a delivered panel dated further ahead is refused
	newsMaxFutureGenerated = 24 * time.Hour
)

// newsFileRef holds the last valid delivered panel: the pull replaces it, the API reads it.
type newsFileRef = atomic.Pointer[news.File]

// newsRefusal is the delivered news.json last refused, and why; nil once a valid one is read or
// the file is gone.
type newsRefusal struct {
	Reason string
}

type newsRefusalRef = atomic.Pointer[newsRefusal]

// loadNewsFromPull reads .pull/news.json when it changed (applyPullDir, at each pull). A valid file
// becomes the delivered panel; a file that is too large or breaks a rule of the format is refused
// whole, the panel read before is kept and GINF006 says why; a file that is gone leaves the
// embedded panel. Bounded: the file is never read beyond news.MaxFileBytes, and one delivered panel
// is kept at most (F2, F4).
func (repman *ReplicationManager) loadNewsFromPull() {
	content, newHash, err := repman.readPullJSONMax(newsPullFile, newsPullKey, news.MaxFileBytes)
	if os.IsNotExist(err) {
		delete(repman.ModTimes, newsPullKey)
		delete(repman.CheckSumConfig, newsPullKey)
		repman.newsDelivered.Store(nil)
		repman.newsRefused.Store(nil)
		return
	}
	if err != nil {
		repman.refuseNews(err)
		return
	}
	if content == nil {
		return // unchanged
	}
	f, err := news.Parse(content)
	if err == nil && f.GeneratedAt().After(time.Now().Add(newsMaxFutureGenerated)) {
		// a date far ahead would win over the panel of every later release for good
		err = fmt.Errorf("generated %s is more than %s ahead of this server's clock", f.Generated, newsMaxFutureGenerated)
	}
	if err != nil {
		repman.refuseNews(err)
		return
	}
	repman.CheckSumConfig[newsPullKey] = newHash
	repman.newsDelivered.Store(f)
	repman.newsRefused.Store(nil)
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "News panel delivered: %d card(s), generated %s", len(f.Panel.Cards), f.Generated)
}

// refuseNews keeps the panel read before. The checksum of the last valid file is dropped, so the
// next version delivered is parsed whatever its content, even that valid one again.
func (repman *ReplicationManager) refuseNews(err error) {
	delete(repman.CheckSumConfig, newsPullKey)
	repman.newsRefused.Store(&newsRefusal{Reason: err.Error()})
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "News panel: %s refused, the panel read before is kept: %s", newsPullFile, err)
}

// currentNews is the panel to show and where it comes from: the newer of the embedded panel and
// the last valid delivered one (generated date); nil when the news setting is off or no panel is
// valid.
func (repman *ReplicationManager) currentNews() (*news.File, string) {
	if repman.Conf == nil || !repman.Conf.News {
		return nil, ""
	}
	embedded, _ := news.Embedded()
	delivered := repman.newsDelivered.Load()
	f := news.Newer(embedded, delivered)
	switch {
	case f == nil:
		return nil, ""
	case f == delivered:
		return f, news.SourceDelivered
	default:
		return f, news.SourceEmbedded
	}
}

// ProduceNewsState opens GINF006 on every tick while the delivered news.json is refused and the
// setting is on: an information, never an alert (the panel shown stays a valid one).
func (repman *ReplicationManager) ProduceNewsState() {
	r := repman.newsRefused.Load()
	if r == nil {
		return
	}
	f, source := repman.currentNews()
	if f == nil {
		return
	}
	repman.SetState("GINF006", state.State{ErrType: "INFO", ErrKey: "GINF006",
		ErrDesc: fmt.Sprintf(config.GlobalError["GINF006"], f.Generated, source, r.Reason), ErrFrom: "REPMAN"})
}

// handlerMuxNews serves the News panel.
// @Summary The News panel
// @Description The News panel of the cluster list: Signal18 blog posts and announcements, images
// @Description embedded as data URIs. The newer (by generated date) of the panel shipped in this
// @Description binary and the one the back office delivers in the -pull repository (news.json), its
// @Description cards outside their from/until window left out. An empty object when the news
// @Description setting is off. Read from local files only: nothing is fetched from the Internet.
// @Tags Monitor
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} news.File "The panel, or {} when news is off"
// @Failure 401 {string} string "Unauthenticated"
// @Router /api/news [get]
func (repman *ReplicationManager) handlerMuxNews(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	f, source := repman.currentNews()
	if f == nil {
		_, _ = w.Write([]byte("{}")) // nothing to do when the client is gone
		return
	}
	out, err := json.Marshal(f.Visible(time.Now(), source))
	if err != nil {
		http.Error(w, "Error encoding the news panel", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(out)
}

// newsViewsFile is the view counts of the News panel, at the root of the instance's config
// repository (next to default.toml), harvested by the back office. Written by the save callback
// only (T25, writeNewsViewsFile), at most once a day plus at a clean stop (T17).
const (
	newsViewsFile     = manager.InstanceNewsViewsFile
	newsViewsMaxBytes = 1 << 20 // read back at the first use, never beyond (35 days of 20 counts: a few KB)
	newsViewsMaxBody  = 4 << 10 // a POST of at most 20 card ids
)

// newsViewsState holds the counter of the News views and the day of its last write.
type newsViewsState struct {
	once        sync.Once
	views       *news.Views
	mu          sync.Mutex
	writtenDay  string      // the UTC day of the last news-views.json written (or read at start)
	flushOnSave atomic.Bool // set at a clean stop: the last save writes counts not written yet
}

// newsViews is the counter, created at its first use with the counts of news-views.json written
// before (a restart keeps the past days; the current day's dedupe starts again).
func (repman *ReplicationManager) newsViews() *news.Views {
	s := &repman.newsViewsState
	s.once.Do(func() {
		s.views = news.NewViews()
		if repman.Conf == nil {
			return
		}
		p := filepath.Join(repman.Conf.WorkingDir, newsViewsFile)
		fi, err := os.Stat(p)
		if err != nil || fi.Size() > newsViewsMaxBytes {
			return
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return
		}
		var r news.ViewsReport
		if err := json.Unmarshal(b, &r); err != nil {
			// started empty; the file is written again at the next write
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "News views: %s does not decode, the counts start empty: %s", newsViewsFile, err)
			return
		}
		s.views.Load(r, time.Now())
		if t, err := time.Parse(time.RFC3339, r.Generated); err == nil {
			s.mu.Lock()
			s.writtenDay = t.UTC().Format("2006-01-02")
			s.mu.Unlock()
		}
	})
	return s.views
}

// newsViewsRequest is the body of POST /api/news/views.
type newsViewsRequest struct {
	Cards []string `json:"cards"`
}

// handlerMuxNewsViews counts the cards of the News panel a user saw.
// @Summary Count the News cards a user saw
// @Description The dashboard posts the ids of the News cards on screen while the panel is open, once
// @Description per card per browser session. replication-manager counts the distinct users per card
// @Description per UTC day (a salted hash of the user, in memory, for the current day only), keeps 35
// @Description days, and reports counts only, never a user, login or address (news-views.json in the
// @Description instance's config repository, harvested by the back office). Ids that are not cards of
// @Description the panel shown are ignored, at most 20. Nothing is counted when the news setting is off.
// @Tags Monitor
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param body body newsViewsRequest true "The ids of the cards seen"
// @Success 200 {object} map[string]int "counted: the views counted"
// @Failure 400 {string} string "Body does not decode"
// @Failure 401 {string} string "Unauthenticated"
// @Router /api/news/views [post]
func (repman *ReplicationManager) handlerMuxNewsViews(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req newsViewsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, newsViewsMaxBody)).Decode(&req); err != nil {
		http.Error(w, "Body does not decode", http.StatusBadRequest)
		return
	}
	counted := repman.recordNewsViews(repman.GetUserFromRequest(r), req.Cards, time.Now())
	_, _ = fmt.Fprintf(w, `{"counted":%d}`, counted)
}

// recordNewsViews counts the cards of the panel shown that the user saw; none when news is off or
// the user is unknown.
func (repman *ReplicationManager) recordNewsViews(user string, ids []string, now time.Time) int {
	f, _ := repman.currentNews()
	if f == nil || user == "" {
		return 0
	}
	allowed := map[string]bool{}
	for _, c := range f.Visible(now, "").Panel.Cards {
		allowed[c.ID] = true
	}
	return repman.newsViews().Record(now, user, ids, allowed)
}

// writeNewsViewsFile writes news-views.json from the save callback (SaveGlobalConfigs, T25) when
// views were counted since the last write and the UTC day changed since it, or at a clean stop
// (flushOnSave): at most one write a day, never one per view (T17).
func (repman *ReplicationManager) writeNewsViewsFile(now time.Time) {
	s := &repman.newsViewsState
	if repman.Conf == nil {
		return
	}
	v := repman.newsViews()
	if !v.Dirty() {
		return
	}
	today := now.UTC().Format("2006-01-02")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writtenDay == today && !s.flushOnSave.Load() {
		return
	}
	b, err := json.MarshalIndent(v.Snapshot(now), "", " ")
	if err == nil {
		p := filepath.Join(repman.Conf.WorkingDir, newsViewsFile)
		if err = os.WriteFile(p+".tmp", append(b, '\n'), 0644); err == nil {
			err = os.Rename(p+".tmp", p)
		}
	}
	if err != nil {
		v.MarkDirty()
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "News views: %s not written: %s", newsViewsFile, err)
		return
	}
	s.writtenDay = today
}
