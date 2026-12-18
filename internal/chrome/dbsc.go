package chrome

import (
	"fmt"
	"strings"
	"time"
)

// This file implements a conservative, read-only heuristic for spotting
// cookies that Chrome's Device Bound Session Credentials (DBSC) protocol is
// likely to make useless on a different machine.
//
// DBSC binds a per-session private key to the source machine's secure
// hardware (Secure Enclave on macOS) and issues short-lived cookies that the
// browser silently refreshes by signing a server challenge. A cookie copied
// to the sink works only until that short-lived cookie expires, because the
// sink cannot sign the refresh. agentcookie cannot read a site's DBSC
// `credentials` list from the Cookies SQLite, so this is a proxy signal, not
// a guarantee: it keys on the observable fingerprint (a secure cookie that is
// either on a known DBSC host or carries an unusually short remaining TTL).
//
// The default posture is non-destructive: suspect cookies still ship, paired
// with a warning, so a false positive never breaks a working non-DBSC site.
// Hard-skip is opt-in (see source --skip-dbsc-suspect). The one exception is a
// Google account session cookie, which is never shipped (see
// isGoogleAccountSessionCookie).

// chromeEpochOffsetMicros is the microsecond gap between Chrome's 1601-01-01
// epoch (used by the cookies expires_utc column) and the Unix 1970-01-01
// epoch.
const chromeEpochOffsetMicros = 11644473600 * 1_000_000

// dbscShortTTL is the remaining-lifetime ceiling below which a secure,
// persistent cookie is treated as DBSC-suspect. DBSC short-lived cookies are
// typically refreshed every 5-10 minutes; 15 minutes is a deliberately
// conservative ceiling that catches them without flagging ordinary cookies.
const dbscShortTTL = 15 * time.Minute

// dbscKnownHosts are registrable-domain suffixes known to use DBSC today
// (Google account / Workspace auth). A secure cookie on one of these is
// suspect regardless of TTL, and its warning points the user at the
// multi-device guidance (sign the sink's Chrome into the same account).
var dbscKnownHosts = []string{
	"google.com",
}

// googleAccountSessionCookies are the cookies that carry a Google login
// session (the SID family and its rotating timestamp/context companions). Google
// sets the same session on several login domains, so the copies on youtube.com
// and google.<ccTLD> are as sensitive as the ones on google.com. Names match
// exactly, as Chrome stores them, except that any name starting with
// __Secure-1PSID or __Secure-3PSID (1PSID, 1PSIDTS, 1PSIDCC and any new
// variant Google adds) matches by prefix. See https://policies.google.com/technologies/cookies.
var googleAccountSessionCookies = map[string]bool{
	"SID": true, "HSID": true, "SSID": true, "APISID": true, "SAPISID": true,
	"SIDCC": true, "LSID": true, "OSID": true, "LOGIN_INFO": true,
	"__Secure-1PAPISID": true, "__Secure-3PAPISID": true,
	"__Secure-OSID": true, "__Host-1PLSID": true, "__Host-3PLSID": true,
	"__Host-GAPS": true,
}

var googleAccountSessionCookiePrefixes = []string{"__Secure-1PSID", "__Secure-3PSID"}

// isGoogleAccountSessionCookie reports whether c is a Google login session
// cookie on a Google login domain. Such a cookie is never shipped: using the
// copy on another machine makes Google see one session used from two devices
// and revoke it, which signs the source Mac out. The copy cannot work on the
// sink either (see README: DBSC).
func isGoogleAccountSessionCookie(c Cookie) bool {
	if !isGoogleLoginHost(c.HostKey) {
		return false
	}
	if googleAccountSessionCookies[c.Name] {
		return true
	}
	for _, p := range googleAccountSessionCookiePrefixes {
		if strings.HasPrefix(c.Name, p) {
			return true
		}
	}
	return false
}

// isGoogleLoginHost reports whether host is youtube.com, google.<tld> or
// google.<sld>.<cc> (google.co.uk, google.com.au), or a subdomain of any of them.
func isGoogleLoginHost(host string) bool {
	host = strings.Trim(strings.ToLower(host), ".")
	if hostMatchesSuffix(host, []string{"youtube.com"}) {
		return true
	}
	labels := strings.Split(host, ".")
	for i, l := range labels {
		if l != "google" {
			continue
		}
		rest := len(labels) - i - 1
		if (rest == 1 && labels[i+1] != "") || (rest == 2 && (labels[i+1] == "co" || labels[i+1] == "com") && isCountryCode(labels[i+2])) {
			return true
		}
	}
	return false
}

// isCountryCode reports whether s is a two-letter ASCII country code (e.g. uk, au, jp).
func isCountryCode(s string) bool {
	return len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z'
}

// DBSCDecision is the routing verdict for one cookie under the heuristic.
type DBSCDecision int

const (
	// DBSCShip means the cookie is not DBSC-suspect; ship it normally.
	DBSCShip DBSCDecision = iota
	// DBSCShipWarn means the cookie looks DBSC-bound; ship it but warn that
	// it may stop working on the sink within minutes.
	DBSCShipWarn
	// DBSCSkip means the cookie looks DBSC-bound and skip-mode is on, so it
	// is dropped from the push.
	DBSCSkip
)

func (d DBSCDecision) String() string {
	switch d {
	case DBSCShip:
		return "ship"
	case DBSCShipWarn:
		return "ship+warn"
	case DBSCSkip:
		return "skip"
	default:
		return "unknown"
	}
}

// DBSCResult is the outcome of classifying a batch of cookies.
type DBSCResult struct {
	// Shipped is the cookies that should be pushed to the sink.
	Shipped []Cookie
	// Warned holds one reason string per suspect cookie that was still
	// shipped (warn mode).
	Warned []string
	// Skipped holds one reason string per suspect cookie that was dropped
	// (skip mode).
	Skipped []string
}

// ClassifyDBSC returns the routing verdict for one cookie and a human reason
// when the cookie is suspect. now is the reference wall-clock time; skip
// selects hard-skip mode over the default ship+warn. The function is pure and
// never mutates the cookie.
func ClassifyDBSC(c Cookie, now time.Time, skip bool) (DBSCDecision, string) {
	// Checked before the Secure early return and regardless of skip mode.
	if isGoogleAccountSessionCookie(c) {
		return DBSCSkip, fmt.Sprintf("Google account session cookie %q on %q is never copied: using it on another machine makes Google revoke the session and signs this Mac out; sign the sink's Chrome into the account instead (see README: DBSC)", c.Name, c.HostKey)
	}

	// DBSC binds session/auth cookies, which are always Secure. A non-secure
	// cookie is never a DBSC credential, so it is never suspect. This is also
	// what keeps ordinary short-lived preference/analytics cookies clean.
	if c.IsSecure == 0 {
		return DBSCShip, ""
	}

	host := strings.ToLower(strings.TrimPrefix(c.HostKey, "."))
	var reason string
	switch {
	case matchesKnownDBSCHost(host):
		reason = fmt.Sprintf("cookie %q on known DBSC host %q is device-bound to the source Mac and will not survive on the sink; sign the sink's Chrome into the same account instead (see README: DBSC)", c.Name, c.HostKey)
	case isShortLived(c, now):
		reason = fmt.Sprintf("secure cookie %q on %q expires within %s; if this site uses DBSC it will not refresh on the sink", c.Name, c.HostKey, dbscShortTTL)
	default:
		return DBSCShip, ""
	}

	if skip {
		return DBSCSkip, reason
	}
	return DBSCShipWarn, reason
}

// ClassifyCookies runs ClassifyDBSC over a batch, returning the cookies to
// ship plus the warn/skip reasons. In warn mode (skip=false) every cookie is
// shipped and suspects are recorded in Warned; in skip mode suspects are
// dropped and recorded in Skipped.
func ClassifyCookies(cookies []Cookie, now time.Time, skip bool) DBSCResult {
	var res DBSCResult
	res.Shipped = make([]Cookie, 0, len(cookies))
	for _, c := range cookies {
		decision, reason := ClassifyDBSC(c, now, skip)
		switch decision {
		case DBSCSkip:
			res.Skipped = append(res.Skipped, reason)
		case DBSCShipWarn:
			res.Warned = append(res.Warned, reason)
			res.Shipped = append(res.Shipped, c)
		default:
			res.Shipped = append(res.Shipped, c)
		}
	}
	return res
}

// isShortLived reports whether a persistent cookie expires within dbscShortTTL
// of now. Session cookies (no expiry) and already-expired cookies return
// false: the former are not DBSC short-lived cookies, the latter are handled
// by the normal pipeline.
func isShortLived(c Cookie, now time.Time) bool {
	if c.HasExpires == 0 || c.ExpiresUTC == 0 {
		return false
	}
	exp := chromeTimeToUnix(c.ExpiresUTC)
	if !exp.After(now) {
		return false
	}
	return exp.Sub(now) <= dbscShortTTL
}

// chromeTimeToUnix converts a Chrome expires_utc value (microseconds since
// 1601-01-01 UTC) to a time.Time.
func chromeTimeToUnix(micros int64) time.Time {
	return time.UnixMicro(micros - chromeEpochOffsetMicros).UTC()
}

// matchesKnownDBSCHost reports whether host equals or is a subdomain of a known
// DBSC host. Shares hostMatchesSuffix (boundsession.go) with the bound-session
// classifier so the two host matchers cannot drift apart.
func matchesKnownDBSCHost(host string) bool {
	return hostMatchesSuffix(host, dbscKnownHosts)
}
