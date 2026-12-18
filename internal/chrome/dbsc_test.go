package chrome

import (
	"strings"
	"testing"
	"time"
)

// chromeMicros converts a wall-clock time to Chrome's expires_utc form
// (microseconds since 1601-01-01 UTC) so tests can build cookies with a
// known remaining TTL relative to a fixed "now".
func chromeMicros(t time.Time) int64 {
	return t.UnixMicro() + chromeEpochOffsetMicros
}

// longLived builds a persistent cookie that expires in a year, so only the
// host and name decide how the classifier treats it.
func longLived(host, name string, secure int, now time.Time) Cookie {
	return Cookie{
		HostKey: host, Name: name, IsSecure: secure,
		HasExpires: 1, IsPersistent: 1,
		ExpiresUTC: chromeMicros(now.Add(8760 * time.Hour)),
	}
}

func TestClassifyDBSC(t *testing.T) {
	now := time.Date(2026, 5, 29, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		cookie   Cookie
		skip     bool
		want     DBSCDecision
		reasonIs string // substring the reason must contain ("" = expect empty reason)
	}{
		{
			name: "normal long-lived secure non-DBSC cookie ships clean",
			cookie: Cookie{
				HostKey: ".instacart.com", Name: "session", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(720 * time.Hour)),
			},
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name: "secure non-session cookie on known Google host is suspect regardless of TTL",
			cookie: Cookie{
				HostKey: ".google.com", Name: "NID", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(720 * time.Hour)),
			},
			want:     DBSCShipWarn,
			reasonIs: "DBSC",
		},
		{
			name: "short-TTL secure cookie on non-allowlisted host warns but never skips by default",
			cookie: Cookie{
				HostKey: ".example.com", Name: "auth", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(7 * time.Minute)),
			},
			want:     DBSCShipWarn,
			reasonIs: "expires within",
		},
		{
			name: "short-TTL non-secure cookie is not flagged",
			cookie: Cookie{
				HostKey: ".example.com", Name: "prefs", IsSecure: 0,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(7 * time.Minute)),
			},
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name: "already-expired secure cookie is not flagged (pipeline handles expiry)",
			cookie: Cookie{
				HostKey: ".example.com", Name: "auth", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(-5 * time.Minute)),
			},
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name: "session cookie (no expiry) is not flagged as short-TTL",
			cookie: Cookie{
				HostKey: ".example.com", Name: "auth", IsSecure: 1,
				HasExpires: 0, IsPersistent: 0, ExpiresUTC: 0,
			},
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name: "skip mode turns a suspect into Skip with a reason",
			cookie: Cookie{
				HostKey: ".example.com", Name: "auth", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(7 * time.Minute)),
			},
			skip:     true,
			want:     DBSCSkip,
			reasonIs: "expires within",
		},
		{
			name: "skip mode leaves a clean cookie untouched",
			cookie: Cookie{
				HostKey: ".instacart.com", Name: "session", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(720 * time.Hour)),
			},
			skip:     true,
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name: "known-host match is suffix-based and case-insensitive",
			cookie: Cookie{
				HostKey: "ACCOUNTS.GOOGLE.COM", Name: "NID", IsSecure: 1,
				HasExpires: 1, IsPersistent: 1,
				ExpiresUTC: chromeMicros(now.Add(720 * time.Hour)),
			},
			want:     DBSCShipWarn,
			reasonIs: "DBSC",
		},
		{
			name:     "google.com account session cookie is never shipped, even in warn mode",
			cookie:   longLived(".google.com", "SID", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "youtube.com copy of the Google session is never shipped",
			cookie:   longLived(".youtube.com", "__Secure-3PSID", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "youtube.com rotating session timestamp cookie is never shipped",
			cookie:   longLived(".youtube.com", "__Secure-1PSIDTS", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "new variant of the __Secure-1PSID family on youtube.com is never shipped",
			cookie:   longLived(".youtube.com", "__Secure-1PSIDRTS", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "Google country domain session cookie is never shipped",
			cookie:   longLived(".google.co.uk", "SAPISID", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "Google subdomain session cookie is never shipped",
			cookie:   longLived("accounts.google.de", "__Host-GAPS", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "non-secure Google session cookie is still never shipped",
			cookie:   longLived(".youtube.com", "SID", 0, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "youtube.com preference cookie ships clean",
			cookie:   longLived(".youtube.com", "PREF", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "youtube.com visitor cookie ships clean",
			cookie:   longLived(".youtube.com", "VISITOR_INFO1_LIVE", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "SID on an unrelated host ships clean",
			cookie:   longLived(".example.com", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "SID on a look-alike host ships clean",
			cookie:   longLived(".notgoogle.com", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "SID on google as a non-registrable label ships clean",
			cookie:   longLived("google.example.evil.com", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "SID on a non-Google google.<label>.com host ships clean",
			cookie:   longLived("google.example.com", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "Google com.<cc> country domain session cookie is never shipped",
			cookie:   longLived(".google.com.au", "SAPISID", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "Google country domain with trailing dot is still never shipped",
			cookie:   longLived(".google.de.", "SID", 1, now),
			want:     DBSCSkip,
			reasonIs: "Google account session",
		},
		{
			name:     "SID on non-ccTLD google.com.<label> host ships clean",
			cookie:   longLived("google.com.example", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
		{
			name:     "SID on non-ccTLD google.co.<label> host ships clean",
			cookie:   longLived("google.co.evil", "SID", 1, now),
			want:     DBSCShip,
			reasonIs: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ClassifyDBSC(tc.cookie, now, tc.skip)
			if got != tc.want {
				t.Fatalf("ClassifyDBSC = %v, want %v (reason=%q)", got, tc.want, reason)
			}
			if tc.reasonIs == "" {
				if reason != "" {
					t.Fatalf("expected empty reason, got %q", reason)
				}
			} else if !strings.Contains(reason, tc.reasonIs) {
				t.Fatalf("reason %q does not contain %q", reason, tc.reasonIs)
			}
		})
	}
}

func TestClassifyCookies(t *testing.T) {
	now := time.Date(2026, 5, 29, 12, 0, 0, 0, time.UTC)
	cookies := []Cookie{
		{HostKey: ".instacart.com", Name: "session", IsSecure: 1, HasExpires: 1, IsPersistent: 1, ExpiresUTC: chromeMicros(now.Add(720 * time.Hour))},
		{HostKey: ".google.com", Name: "SID", IsSecure: 1, HasExpires: 1, IsPersistent: 1, ExpiresUTC: chromeMicros(now.Add(720 * time.Hour))},
		{HostKey: ".example.com", Name: "auth", IsSecure: 1, HasExpires: 1, IsPersistent: 1, ExpiresUTC: chromeMicros(now.Add(7 * time.Minute))},
	}

	t.Run("warn mode ships suspects with a warning but never a Google session cookie", func(t *testing.T) {
		res := ClassifyCookies(cookies, now, false)
		if len(res.Shipped) != 2 {
			t.Fatalf("warn mode should ship the 2 non-session cookies, shipped %d", len(res.Shipped))
		}
		if len(res.Warned) != 1 {
			t.Fatalf("expected 1 warning, got %d: %v", len(res.Warned), res.Warned)
		}
		if len(res.Skipped) != 1 {
			t.Fatalf("the Google session cookie must be skipped in warn mode, skipped %d", len(res.Skipped))
		}
	})

	t.Run("skip mode drops the two suspects", func(t *testing.T) {
		res := ClassifyCookies(cookies, now, true)
		if len(res.Shipped) != 1 {
			t.Fatalf("skip mode should ship only the clean cookie, shipped %d", len(res.Shipped))
		}
		if res.Shipped[0].HostKey != ".instacart.com" {
			t.Fatalf("wrong cookie survived: %s", res.Shipped[0].HostKey)
		}
		if len(res.Skipped) != 2 {
			t.Fatalf("expected 2 skips, got %d", len(res.Skipped))
		}
	})
}
