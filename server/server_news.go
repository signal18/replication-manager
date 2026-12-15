// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/news"
	"github.com/signal18/replication-manager/utils/state"
)

// newsPullFile is the News panel the back office delivers in the -pull repository, and the key
// its change detection is kept under (readPullJSONMax).
const (
	newsPullFile = "news.json"
	newsPullKey  = "news"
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
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	f, source := repman.currentNews()
	if f == nil {
		w.Write([]byte("{}"))
		return
	}
	out, err := json.Marshal(f.Visible(time.Now(), source))
	if err != nil {
		http.Error(w, "Error encoding the news panel", http.StatusInternalServerError)
		return
	}
	w.Write(out)
}
