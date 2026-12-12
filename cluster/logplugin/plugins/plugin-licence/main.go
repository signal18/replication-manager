// plugin-licence carries the Cloud18 licence of an instance: its URI,
// <company>.<expiry YYYYMM>.<seat>, is set when the plugin is built, so the plugin's
// signature (the Signal18 plugin key) covers it. Built once per seat by the licence-builder:
//
//	make plugin-licence LICENCE_URI=company.202612.1
//
// WARN0315 — the licence expires within warn-days (default 30) of the end of its expiry month.
// WARN0316 — the licence has expired but is within the renewal grace (graceMonths after the expiry
//
//	month): the instance keeps full function, renew before enforcement.
//
// ERR00122 — the grace has elapsed (or the plugin was built without a URI): enforcement applies.
//
// The grace is a fixed policy baked into the signed binary (not a client-editable config), so an
// expired client is never cut on the date itself and the window cannot be stretched to dodge it.
// The evaluation and the texts are utils/licence's, shared with the signed licence file (#2525).
//
// Config (TOML plugin-config or scoped env vars as fallback):
//
//	warn-days  int  default: 30  — days before the expiry to warn  (env: REPMAN_LICENCE_WARN_DAYS)
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin/plugins/wire"
	"github.com/signal18/replication-manager/utils/licence"
)

// licenceURI is set at build time (LICENCE_URI); empty in a plain `make plugins` build. For a
// registered (online) instance it is the full identity URI (domain.subdomain.zone) and the expiry
// is carried separately in licenceExpiry; for an air-gapped seat it is <company>.<YYYYMM>.<seat>
// and the expiry is the YYYYMM inside it.
var licenceURI = ""

// licenceExpiry is set at build time (LICENCE_EXPIRY) for a full-URI licence: the end date the
// signature covers, as YYYY-MM-DD (valid through that day) or YYYYMM (valid through that month).
// Empty for the legacy <company>.<YYYYMM>.<seat> form, whose expiry comes from the URI itself.
var licenceExpiry = ""

func main() {
	var req wire.Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		fmt.Fprintf(os.Stderr, "decode error: %v\n", err)
		os.Exit(1)
	}
	warnDays := wire.CfgInt(req.Config, "warn-days", wire.EnvInt("REPMAN_LICENCE_WARN_DAYS", licence.DefaultWarnDays))
	json.NewEncoder(os.Stdout).Encode(wire.Response{Findings: evaluate(licenceURI, licenceExpiry, time.Now(), warnDays)})
}

// evaluate returns the findings of the licence uri at now: none while it is valid, WARN0315 as
// its end nears, WARN0316 through the renewal grace (full function), ERR00122 once the grace has
// elapsed. The evaluation is utils/licence's, the one replication-manager applies to the signed
// licence file too (#2525): one rule, both licence forms.
func evaluate(uri, expiry string, now time.Time, warnDays int) []wire.Finding {
	var v licence.Verdict
	if end, err := licenceEnd(uri, expiry); err != nil {
		v = licence.Unusable(uri, err)
	} else {
		v = licence.Evaluate(uri, "", end, now, warnDays)
	}
	if v.Status == licence.Valid {
		return nil
	}
	sev := "WARNING"
	if v.Status == licence.Expired {
		sev = "ERROR"
	}
	return []wire.Finding{{ErrKey: v.Key, Severity: sev, Description: v.Desc}}
}

// licenceEnd returns the first instant after the licence's last valid day. A full-URI licence
// carries its expiry separately (licenceExpiry, required); the legacy <company>.<YYYYMM>.<seat>
// form carries it as the URI's middle label.
func licenceEnd(uri, expiry string) (time.Time, error) {
	if expiry != "" {
		return licence.ParseEnd(expiry)
	}
	return licence.SeatEnd(uri)
}
