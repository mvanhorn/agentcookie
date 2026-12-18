package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/mvanhorn/agentcookie/internal/chrome"
	"github.com/mvanhorn/agentcookie/internal/chromepaths"
	"github.com/mvanhorn/agentcookie/internal/config"
	"github.com/mvanhorn/agentcookie/internal/protocol"
	"github.com/mvanhorn/agentcookie/pkg/sidecar"
)

func TestHostMatchesDomain(t *testing.T) {
	cases := []struct {
		host, bare string
		want       bool
	}{
		{"amazon.com", "amazon.com", true},
		{".amazon.com", "amazon.com", true},
		{"www.amazon.com", "amazon.com", true},
		{"sellercentral.amazon.com", "amazon.com", true},
		{"evilamazon.com", "amazon.com", false},
		{"notamazon.com", "amazon.com", false},
		{"amazon-adsystem.com", "amazon.com", false},
		{"amazon.co.uk", "amazon.com", false},
	}
	for _, c := range cases {
		if got := hostMatchesDomain(c.host, c.bare); got != c.want {
			t.Errorf("hostMatchesDomain(%q, %q) = %v, want %v", c.host, c.bare, got, c.want)
		}
	}
}

// makeSidecar writes a Chrome-shaped plaintext sidecar DB and returns its path.
func makeSidecar(t *testing.T, rows [][3]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cookies-plain.db")
	makeSidecarAt(t, path, rows)
	return path
}

func makeSidecarAt(t *testing.T, path string, rows [][3]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir sidecar parent: %v", err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sidecar: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cookies (
		host_key TEXT, name TEXT, value TEXT, path TEXT,
		expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, r := range rows {
		if _, err := db.Exec(
			`INSERT INTO cookies (host_key, name, value, path, expires_utc, is_secure, is_httponly) VALUES (?,?,?,'/',0,0,0)`,
			r[0], r[1], r[2]); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
}

func names(cookies []sidecar.Cookie) map[string]bool {
	m := map[string]bool{}
	for _, c := range cookies {
		m[c.Name] = true
	}
	return m
}

func TestCollectDomainCookies_HappyPathAndFiltering(t *testing.T) {
	path := makeSidecar(t, [][3]string{
		{"amazon.com", "session-token", "tok"},
		{".amazon.com", "x-main", "xm"},
		{"www.amazon.com", "ubid", "ub"},
		{"amazon-adsystem.com", "__eoi", "ad"}, // sibling ad domain, must be excluded
		{"amazon.com", "empty", ""},            // empty value, must be skipped
	})
	got, err := collectDomainCookies(path, ".amazon.com", nil)
	if err != nil {
		t.Fatalf("collectDomainCookies: %v", err)
	}
	n := names(got)
	for _, want := range []string{"session-token", "x-main", "ubid"} {
		if !n[want] {
			t.Errorf("expected cookie %q in result, got %v", want, n)
		}
	}
	if n["__eoi"] {
		t.Error("amazon-adsystem.com cookie leaked into .amazon.com result")
	}
	if n["empty"] {
		t.Error("empty-value cookie should be skipped")
	}
	if len(got) != 3 {
		t.Errorf("expected 3 cookies, got %d (%v)", len(got), n)
	}
}

func TestCollectDomainCookies_Blocklist(t *testing.T) {
	path := makeSidecar(t, [][3]string{
		{"amazon.com", "session-token", "tok"},
		{".amazon.com", "x-main", "xm"},
	})
	matcher := protocol.NewBlocklistMatcher(&config.Blocklist{
		Domains: []config.BlocklistEntry{{Pattern: "amazon.com"}, {Pattern: "%.amazon.com"}},
	})
	got, err := collectDomainCookies(path, ".amazon.com", matcher)
	if err != nil {
		t.Fatalf("collectDomainCookies: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("blocklisted domain should yield no cookies, got %d", len(got))
	}
}

func TestCollectDomainCookies_Allowlist(t *testing.T) {
	path := makeSidecar(t, [][3]string{
		{"amazon.com", "session-token", "tok"},
		{".amazon.com", "x-main", "xm"},
		{"www.amazon.com", "ubid", "ub"},
	})
	matcher := protocol.NewBlocklistMatcher(&config.Blocklist{
		Policy:  config.CookiePolicyAllowlist,
		Domains: []config.BlocklistEntry{{Pattern: "amazon.com"}, {Pattern: "%.amazon.com"}},
	})
	got, err := collectDomainCookies(path, ".amazon.com", matcher)
	if err != nil {
		t.Fatalf("collectDomainCookies: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("allowlisted domain should yield all matching cookies, got %d", len(got))
	}

	denyAll := protocol.NewBlocklistMatcher(&config.Blocklist{Policy: config.CookiePolicyAllowlist})
	got, err = collectDomainCookies(path, ".amazon.com", denyAll)
	if err != nil {
		t.Fatalf("collectDomainCookies empty allowlist: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("empty allowlist should yield no cookies, got %d", len(got))
	}
}

func TestCollectDomainCookies_MissingFile(t *testing.T) {
	got, err := collectDomainCookies(filepath.Join(t.TempDir(), "nope.db"), ".amazon.com", nil)
	if err != nil {
		t.Fatalf("missing sidecar should not error, got %v", err)
	}
	if got != nil {
		t.Errorf("missing sidecar should return nil, got %v", got)
	}
}

func TestCookiesCommandMalformedBlocklistReturnsError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := t.TempDir()
	writeCLIFile(t, filepath.Join(configDir, "blocklist.yaml"), `
version: 1
domains: []
unexpected: true
`)

	out, err := runCookiesCommandForTest(t, configDir, ".amazon.com", false)
	if err == nil {
		t.Fatal("cookies command should fail on malformed blocklist")
	}
	if !strings.Contains(err.Error(), "load blocklist") {
		t.Errorf("error should name blocklist load, got %v", err)
	}
	if out != "" {
		t.Errorf("malformed blocklist should not emit cookies, got %q", out)
	}
}

func TestCookiesCommandWellFormedBlocklist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sidecarPath := filepath.Join(home, ".agentcookie", "cookies-plain.db")
	makeSidecarAt(t, sidecarPath, [][3]string{
		{"amazon.com", "session-token", "tok"},
		{"www.amazon.com", "ubid", "ub"},
	})
	configDir := t.TempDir()
	writeCLIFile(t, filepath.Join(configDir, "blocklist.yaml"), `
version: 1
domains:
  - pattern: "amazon.com"
  - pattern: "%.amazon.com"
`)

	out, err := runCookiesCommandForTest(t, configDir, ".amazon.com", false)
	if err != nil {
		t.Fatalf("cookies command: %v", err)
	}
	if got := strings.TrimSpace(out); got != "" {
		t.Errorf("blocklisted domain should emit no cookies, got %q", out)
	}
}

func TestCookiesCommandAllowlist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sidecarPath := filepath.Join(home, ".agentcookie", "cookies-plain.db")
	makeSidecarAt(t, sidecarPath, [][3]string{
		{"amazon.com", "session-token", "tok"},
		{"www.amazon.com", "ubid", "ub"},
	})
	configDir := t.TempDir()
	writeCLIFile(t, filepath.Join(configDir, "blocklist.yaml"), `
version: 1
policy: allowlist
domains:
  - pattern: "amazon.com"
  - pattern: "%.amazon.com"
`)

	out, err := runCookiesCommandForTest(t, configDir, ".amazon.com", false)
	if err != nil {
		t.Fatalf("cookies command: %v", err)
	}
	if got := strings.TrimSpace(out); got != "session-token=tok; ubid=ub" {
		t.Errorf("allowlisted domain output = %q", out)
	}
}

func TestCookiesCommandMissingBlocklistSyncAll(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sidecarPath := filepath.Join(home, ".agentcookie", "cookies-plain.db")
	makeSidecarAt(t, sidecarPath, [][3]string{
		{"amazon.com", "session-token", "tok"},
	})
	configDir := t.TempDir()

	out, err := runCookiesCommandForTest(t, configDir, ".amazon.com", false)
	if err != nil {
		t.Fatalf("cookies command missing blocklist: %v", err)
	}
	if strings.TrimSpace(out) != "session-token=tok" {
		t.Errorf("missing blocklist output = %q, want session-token=tok", out)
	}
}

func TestEmitCookies_Header(t *testing.T) {
	var buf bytes.Buffer
	cookies := []sidecar.Cookie{
		{Name: "a", Value: "1"},
		{Name: "b", Value: "2"},
	}
	if err := emitCookies(&buf, cookies, false); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "a=1; b=2\n" {
		t.Errorf("header = %q, want %q", got, "a=1; b=2\n")
	}
}

func TestEmitCookies_JSON(t *testing.T) {
	var buf bytes.Buffer
	cookies := []sidecar.Cookie{{Name: "a", Value: "1", HostKey: ".amazon.com", Path: "/", IsSecure: true}}
	if err := emitCookies(&buf, cookies, true); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, buf.String())
	}
	if len(out) != 1 || out[0]["name"] != "a" || out[0]["value"] != "1" || out[0]["secure"] != true {
		t.Errorf("unexpected JSON shape: %s", buf.String())
	}
}

func TestEmitCookies_EmptyJSON(t *testing.T) {
	var buf bytes.Buffer
	if err := emitCookies(&buf, nil, true); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "[]\n" {
		t.Errorf("empty JSON = %q, want %q", got, "[]\n")
	}
}

func runCookiesCommandForTest(t *testing.T, configDir, domain string, asJSON bool) (string, error) {
	t.Helper()
	oldDir := common.ConfigDir
	oldJSON := common.JSON
	oldDomain := cookiesDomain
	common.ConfigDir = configDir
	common.JSON = asJSON
	cookiesDomain = domain
	t.Cleanup(func() {
		common.ConfigDir = oldDir
		common.JSON = oldJSON
		cookiesDomain = oldDomain
	})

	out := &bytes.Buffer{}
	err := cookiesCmd.RunE(commandWithOutput(out), nil)
	return out.String(), err
}

// TestChromeStoreSortOrder verifies that Chrome stores are sorted deterministically:
// Default profile first, then alphabetically by profile name. This ensures that
// when multiple profiles have the same cookie (host+name), the winner is predictable.
func TestChromeStoreSortOrder(t *testing.T) {
	stores := []chromepaths.Store{
		{Browser: "Chrome", Profile: "Profile 3", IsDefault: false},
		{Browser: "Chrome", Profile: "Default", IsDefault: true},
		{Browser: "Chrome", Profile: "Profile 1", IsDefault: false},
		{Browser: "Chrome", Profile: "Profile 2", IsDefault: false},
	}

	// Apply the same sort logic as collectDomainCookiesFromChrome.
	sort.Slice(stores, func(i, j int) bool {
		if stores[i].IsDefault != stores[j].IsDefault {
			return stores[i].IsDefault
		}
		return stores[i].Profile < stores[j].Profile
	})

	// Verify order: Default first, then alphabetical.
	expected := []string{"Default", "Profile 1", "Profile 2", "Profile 3"}
	for i, exp := range expected {
		if stores[i].Profile != exp {
			t.Errorf("position %d: got %q, want %q", i, stores[i].Profile, exp)
		}
	}
}

// TestChromeStoreSortOrderMultipleBrowsers verifies deterministic iteration
// across multiple browsers: browsers are sorted alphabetically, then stores
// within each browser are sorted (Default first, then alphabetically).
func TestChromeStoreSortOrderMultipleBrowsers(t *testing.T) {
	browserStores := map[string][]chromepaths.Store{
		"Chrome Canary": {
			{Browser: "Chrome Canary", Profile: "Profile 2", IsDefault: false},
			{Browser: "Chrome Canary", Profile: "Default", IsDefault: true},
		},
		"Chromium": {
			{Browser: "Chromium", Profile: "Profile 1", IsDefault: false},
			{Browser: "Chromium", Profile: "Default", IsDefault: true},
		},
		"Google Chrome": {
			{Browser: "Google Chrome", Profile: "Profile B", IsDefault: false},
			{Browser: "Google Chrome", Profile: "Profile A", IsDefault: false},
			{Browser: "Google Chrome", Profile: "Default", IsDefault: true},
		},
	}

	// Sort browser names (same logic as collectDomainCookiesFromChrome).
	browserNames := make([]string, 0, len(browserStores))
	for name := range browserStores {
		browserNames = append(browserNames, name)
	}
	sort.Strings(browserNames)

	// Verify browser order is deterministic and alphabetical.
	expectedBrowsers := []string{"Chrome Canary", "Chromium", "Google Chrome"}
	for i, exp := range expectedBrowsers {
		if browserNames[i] != exp {
			t.Errorf("browser %d: got %q, want %q", i, browserNames[i], exp)
		}
	}

	// Verify that running the sort 100 times produces the same result.
	// This catches any non-determinism in the sorting.
	for run := range 100 {
		names := make([]string, 0, len(browserStores))
		for name := range browserStores {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, exp := range expectedBrowsers {
			if names[i] != exp {
				t.Fatalf("run %d: browser order changed, got %v", run, names)
			}
		}
	}
}

// TestChromeStoreSortOrderCookiesPathTiebreaker verifies that when two stores
// have the same browser, default-ness, and profile name (e.g., two Default
// profiles from different roots), the one with the lexicographically earlier
// CookiesPath wins (appears first and thus wins first-wins deduplication).
func TestChromeStoreSortOrderCookiesPathTiebreaker(t *testing.T) {
	stores := []chromepaths.Store{
		{Browser: "chrome", Profile: "Default", IsDefault: false, CookiesPath: "/home/user/chrome-profile/Cookies"},
		{Browser: "chrome", Profile: "Default", IsDefault: false, CookiesPath: "/home/user/.agentcookie/chrome-profile/Cookies"},
		{Browser: "chrome", Profile: "Default", IsDefault: true, CookiesPath: "/home/user/.config/google-chrome/Default/Cookies"},
	}

	// Apply the same sort logic as collectDomainCookiesFromChrome.
	sort.Slice(stores, func(i, j int) bool {
		if stores[i].IsDefault != stores[j].IsDefault {
			return stores[i].IsDefault
		}
		if stores[i].Profile != stores[j].Profile {
			return stores[i].Profile < stores[j].Profile
		}
		return stores[i].CookiesPath < stores[j].CookiesPath
	})

	// Expected order:
	// 1. IsDefault=true first (the standard Chrome Default)
	// 2. Then the two IsDefault=false stores sorted by CookiesPath:
	//    - /home/user/.agentcookie/chrome-profile/Cookies (lexically earlier)
	//    - /home/user/chrome-profile/Cookies
	expected := []string{
		"/home/user/.config/google-chrome/Default/Cookies",
		"/home/user/.agentcookie/chrome-profile/Cookies",
		"/home/user/chrome-profile/Cookies",
	}
	for i, exp := range expected {
		if stores[i].CookiesPath != exp {
			t.Errorf("position %d: got %q, want %q", i, stores[i].CookiesPath, exp)
		}
	}

	// Run 100 times to verify determinism.
	for run := range 100 {
		s := []chromepaths.Store{
			{Browser: "chrome", Profile: "Default", IsDefault: false, CookiesPath: "/z/later"},
			{Browser: "chrome", Profile: "Default", IsDefault: false, CookiesPath: "/a/earlier"},
		}
		sort.Slice(s, func(i, j int) bool {
			if s[i].IsDefault != s[j].IsDefault {
				return s[i].IsDefault
			}
			if s[i].Profile != s[j].Profile {
				return s[i].Profile < s[j].Profile
			}
			return s[i].CookiesPath < s[j].CookiesPath
		})
		if s[0].CookiesPath != "/a/earlier" {
			t.Fatalf("run %d: expected /a/earlier first, got %s", run, s[0].CookiesPath)
		}
	}
}

// TestCollectDomainCookiesUnion_SkipChromeSQLiteNeverReadsSafeStorage covers
// #137 for `cookies --domain`: with skip_chrome_sqlite set in sink.yaml, the
// command returns sidecar cookies and never reads Chrome Safe Storage.
func TestCollectDomainCookiesUnion_SkipChromeSQLiteNeverReadsSafeStorage(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := t.TempDir()
	withConfigDir(t, configDir)
	writeFile(t, filepath.Join(configDir, "sink.yaml"), `listen:
  addr: 100.80.229.80:9999
peer:
  hostname: macbook-pro
skip_chrome_sqlite: true
`)
	seedExtraChromeProfile(t, home, []chrome.Cookie{
		{HostKey: ".example.com", Name: "extra", Value: "from-profile", Path: "/"},
	})
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	path := makeSidecar(t, [][3]string{{".example.com", "sess", "from-sidecar"}})

	got, err := collectDomainCookiesUnion(path, "example.com", nil)
	if err != nil {
		t.Fatalf("collectDomainCookiesUnion: %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("Chrome Safe Storage read %d time(s) under skip_chrome_sqlite; want 0", n)
	}
	if len(got) != 1 || got[0].Value != "from-sidecar" {
		t.Errorf("want only the sidecar cookie; got %+v", got)
	}
}

func TestCollectDomainCookiesUnion_UnloadableSinkConfigNeverReadsSafeStorage(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := t.TempDir()
	withConfigDir(t, configDir)
	// No listen.addr, so LoadSink rejects the file even though it opts out.
	writeFile(t, filepath.Join(configDir, "sink.yaml"), `peer:
  hostname: macbook-pro
skip_chrome_sqlite: true
`)
	seedExtraChromeProfile(t, home, []chrome.Cookie{
		{HostKey: ".example.com", Name: "extra", Value: "from-profile", Path: "/"},
	})
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	path := makeSidecar(t, [][3]string{{".example.com", "sess", "from-sidecar"}})

	got, err := collectDomainCookiesUnion(path, "example.com", nil)
	if err != nil {
		t.Fatalf("collectDomainCookiesUnion: %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("Chrome Safe Storage read %d time(s) with an unloadable sink.yaml; want 0", n)
	}
	if len(got) != 1 || got[0].Value != "from-sidecar" {
		t.Errorf("want only the sidecar cookie; got %+v", got)
	}
}

func TestCollectDomainCookiesUnion_UnreadableConfigDirNeverReadsSafeStorage(t *testing.T) {
	skipUnlessDarwin(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := t.TempDir()
	withConfigDir(t, configDir)
	writeFile(t, filepath.Join(configDir, "sink.yaml"), `listen:
  addr: 100.80.229.80:9999
peer:
  hostname: macbook-pro
skip_chrome_sqlite: true
`)
	if err := os.Chmod(configDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(configDir, 0o700) })
	seedExtraChromeProfile(t, home, []chrome.Cookie{
		{HostKey: ".example.com", Name: "extra", Value: "from-profile", Path: "/"},
	})
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	path := makeSidecar(t, [][3]string{{".example.com", "sess", "from-sidecar"}})

	if _, err := collectDomainCookiesUnion(path, "example.com", nil); err != nil {
		t.Fatalf("collectDomainCookiesUnion: %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("Chrome Safe Storage read %d time(s) with an unreadable config dir; want 0", n)
	}
}

// seedDiaProfile writes a Dia profile store under home so discovery labels
// it dia/<profile>.
func seedDiaProfile(t *testing.T, home, profile string, cookies []chrome.Cookie) {
	t.Helper()
	dir := filepath.Join(home, "Library", "Application Support", "Dia", "User Data", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", profile, err)
	}
	seedSourceCookiesDB(t, filepath.Join(dir, "Cookies"), cookies, safeStorageTestKey)
}

// seedTwoGoogleProfiles models two profiles signed in to different Google
// accounts: a first-wins union would hand back Profile 10's session.
func seedTwoGoogleProfiles(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CHROME_USER_DATA_DIR", "")
	withConfigDir(t, t.TempDir())
	seedDiaProfile(t, home, "Profile 10", []chrome.Cookie{
		{HostKey: ".google.com", Name: "SID", Value: "profile-10", Path: "/"},
	})
	seedDiaProfile(t, home, "Profile 11", []chrome.Cookie{
		{HostKey: ".google.com", Name: "SID", Value: "profile-11", Path: "/"},
		{HostKey: "accounts.google.com", Name: "LSID", Value: "profile-11-lsid", Path: "/"},
		{HostKey: ".example.com", Name: "other", Value: "off-domain", Path: "/"},
	})
	return home
}

func TestCollectDomainCookiesFromStore_ReadsOnlyThatProfile(t *testing.T) {
	skipUnlessDarwin(t)
	seedTwoGoogleProfiles(t)
	stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

	got, err := collectDomainCookiesFromStore("dia/Profile 11", ".google.com", nil)
	if err != nil {
		t.Fatalf("collectDomainCookiesFromStore: %v", err)
	}
	values := map[string]string{}
	for _, c := range got {
		values[c.Name] = c.Value
	}
	if len(got) != 2 || values["SID"] != "profile-11" || values["LSID"] != "profile-11-lsid" {
		t.Errorf("want only Profile 11's google.com cookies; got %+v", got)
	}
}

func TestCollectDomainCookiesFromStore_UnknownStoreListsAvailable(t *testing.T) {
	skipUnlessDarwin(t)
	seedTwoGoogleProfiles(t)
	stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

	_, err := collectDomainCookiesFromStore("dia/Profile 12", ".google.com", nil)
	if err == nil || !strings.Contains(err.Error(), "dia/Profile 10, dia/Profile 11") {
		t.Fatalf("want an error listing the available stores; got %v", err)
	}
}

func TestCollectDomainCookiesFromStore_SkipChromeSQLiteNeverReadsSafeStorage(t *testing.T) {
	skipUnlessDarwin(t)
	seedTwoGoogleProfiles(t)
	writeFile(t, filepath.Join(common.ConfigDir, "sink.yaml"), `listen:
  addr: 100.80.229.80:9999
peer:
  hostname: macbook-pro
skip_chrome_sqlite: true
`)
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

	if _, err := collectDomainCookiesFromStore("dia/Profile 11", ".google.com", nil); err == nil || !strings.Contains(err.Error(), "skip_chrome_sqlite") {
		t.Fatalf("want a skip_chrome_sqlite refusal; got %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("Chrome Safe Storage read %d time(s) under skip_chrome_sqlite; want 0", n)
	}
}

func TestCookiesCommandStoreExcludesSidecar(t *testing.T) {
	skipUnlessDarwin(t)
	home := seedTwoGoogleProfiles(t)
	stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	sidecarPath, err := sidecar.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sidecarPath, home) {
		t.Fatalf("sidecar %s is outside the test home", sidecarPath)
	}
	makeSidecarAt(t, sidecarPath, [][3]string{{".google.com", "SID", "from-sidecar"}})

	var out bytes.Buffer
	cookiesCmd.SetOut(&out)
	t.Cleanup(func() { cookiesCmd.SetOut(nil); cookiesDomain, cookiesStore = "", "" })
	cookiesDomain, cookiesStore = ".google.com", "dia/Profile 11"
	if err := cookiesCmd.RunE(cookiesCmd, nil); err != nil {
		t.Fatalf("cookies --store: %v", err)
	}
	if got := strings.TrimSpace(out.String()); !strings.Contains(got, "SID=profile-11") || strings.Contains(got, "from-sidecar") {
		t.Errorf("want Profile 11's SID and no sidecar cookie; got %q", got)
	}
}

func TestStoresCommandListsLabelsWithoutSafeStorage(t *testing.T) {
	skipUnlessDarwin(t)
	seedTwoGoogleProfiles(t)
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	var out bytes.Buffer
	storesCmd.SetOut(&out)
	t.Cleanup(func() { storesCmd.SetOut(nil); common.JSON = false })
	common.JSON = true
	if err := storesCmd.RunE(storesCmd, nil); err != nil {
		t.Fatalf("stores: %v", err)
	}
	var labels []string
	if err := json.Unmarshal(out.Bytes(), &labels); err != nil || strings.Join(labels, ",") != "dia/Profile 10,dia/Profile 11" {
		t.Fatalf("stores --json = %s (%v)", out.String(), err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("stores read Safe Storage %d time(s); want 0", n)
	}
}

func TestCookiesCommandExplicitEmptyStoreFlagRejected(t *testing.T) {
	skipUnlessDarwin(t)
	home := seedTwoGoogleProfiles(t)
	sidecarPath, err := sidecar.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	makeSidecarAt(t, sidecarPath, [][3]string{{".google.com", "SID", "from-sidecar"}})

	for _, rawVal := range []string{"", "   "} {
		t.Run("store="+rawVal, func(t *testing.T) {
			stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
			var out bytes.Buffer
			cookiesCmd.SetOut(&out)
			cookiesCmd.SetErr(&bytes.Buffer{})
			t.Cleanup(func() {
				cookiesCmd.SetOut(nil)
				cookiesCmd.SetErr(nil)
				cookiesCmd.SetArgs(nil)
				cookiesDomain, cookiesStore = "", ""
				if f := cookiesCmd.Flags().Lookup("store"); f != nil {
					f.Changed = false
				}
				if f := cookiesCmd.Flags().Lookup("domain"); f != nil {
					f.Changed = false
				}
			})

			if err := cookiesCmd.ParseFlags([]string{"--domain", ".google.com", "--store", rawVal}); err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			err := cookiesCmd.RunE(cookiesCmd, nil)
			if err == nil || !strings.Contains(err.Error(), "--store requires a non-empty") {
				t.Fatalf("expected empty --store rejection; got err=%v out=%q", err, out.String())
			}
			if out.Len() != 0 {
				t.Errorf("empty --store emitted cookies: %q", out.String())
			}
			if n := stub.count(); n != 0 {
				t.Errorf("empty --store read Safe Storage %d time(s); want 0", n)
			}
		})
	}
	_ = home
}

func TestCollectDomainCookiesFromStore_NoStoresCleanError(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CHROME_USER_DATA_DIR", "")
	withConfigDir(t, t.TempDir())
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

	_, err := collectDomainCookiesFromStore("chrome/Default", ".google.com", nil)
	if err == nil || !strings.Contains(err.Error(), "no browser profiles discovered") {
		t.Fatalf("expected clean no-profiles error; got %v", err)
	}
	if strings.Contains(err.Error(), "available:") {
		t.Errorf("error should not have dangling available list: %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("Safe Storage read %d time(s); want 0", n)
	}
}

func TestCollectDomainCookiesFromStore_EnforcesBlocklist(t *testing.T) {
	skipUnlessDarwin(t)
	seedTwoGoogleProfiles(t)
	stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	matcher := protocol.NewBlocklistMatcher(&config.Blocklist{
		Domains: []config.BlocklistEntry{{Pattern: "google.com"}, {Pattern: "%.google.com"}},
	})

	got, err := collectDomainCookiesFromStore("dia/Profile 11", ".google.com", matcher)
	if err != nil {
		t.Fatalf("collectDomainCookiesFromStore: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("blocklisted domain should yield 0 cookies; got %+v", got)
	}
}

func TestStoresOmitsAmbiguousCollidingLabels(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CHROME_USER_DATA_DIR", "")
	configDir := t.TempDir()
	withConfigDir(t, configDir)

	// Two distinct Chrome roots both containing a Default profile -> both label as chrome/Default.
	stdDefault := filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "Default")
	if err := os.MkdirAll(stdDefault, 0o700); err != nil {
		t.Fatal(err)
	}
	seedSourceCookiesDB(t, filepath.Join(stdDefault, "Cookies"), []chrome.Cookie{
		{HostKey: ".example.com", Name: "a", Value: "1", Path: "/"},
	}, safeStorageTestKey)

	cdpRoot := filepath.Join(home, "custom-cdp-root")
	cdpDefault := filepath.Join(cdpRoot, "Default")
	if err := os.MkdirAll(cdpDefault, 0o700); err != nil {
		t.Fatal(err)
	}
	seedSourceCookiesDB(t, filepath.Join(cdpDefault, "Cookies"), []chrome.Cookie{
		{HostKey: ".example.com", Name: "b", Value: "2", Path: "/"},
	}, safeStorageTestKey)

	writeFile(t, filepath.Join(configDir, "sink.yaml"), "listen:\n  addr: 100.80.229.80:9999\npeer:\n  hostname: macbook-pro\ncdp:\n  profile_dir: "+cdpRoot+"\n")
	// Plus one unambiguous Dia store.
	seedDiaProfile(t, home, "Profile 11", []chrome.Cookie{
		{HostKey: ".google.com", Name: "SID", Value: "profile-11", Path: "/"},
	})
	// Plus an unsupported Chromium store that cookies --store cannot decrypt.
	chromiumDefault := filepath.Join(home, "Library", "Application Support", "Chromium", "Default")
	if err := os.MkdirAll(chromiumDefault, 0o700); err != nil {
		t.Fatal(err)
	}
	seedSourceCookiesDB(t, filepath.Join(chromiumDefault, "Cookies"), []chrome.Cookie{
		{HostKey: ".example.com", Name: "c", Value: "3", Path: "/"},
	}, safeStorageTestKey)

	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
	var out, errBuf bytes.Buffer
	storesCmd.SetOut(&out)
	storesCmd.SetErr(&errBuf)
	t.Cleanup(func() { storesCmd.SetOut(nil); storesCmd.SetErr(nil); common.JSON = false })
	common.JSON = true

	if err := storesCmd.RunE(storesCmd, nil); err != nil {
		t.Fatalf("stores: %v", err)
	}
	if n := stub.count(); n != 0 {
		t.Errorf("stores read Safe Storage %d time(s); want 0", n)
	}
	var labels []string
	if err := json.Unmarshal(out.Bytes(), &labels); err != nil {
		t.Fatalf("unmarshal stores --json (%q): %v", out.String(), err)
	}
	if strings.Join(labels, ",") != "dia/Profile 11" {
		t.Fatalf("stores must omit ambiguous chrome/Default and keep dia/Profile 11; got %v", labels)
	}
	if !strings.Contains(errBuf.String(), `omitting ambiguous store "chrome/Default"`) {
		t.Errorf("expected ambiguity diagnostic on stderr; got %q", errBuf.String())
	}
	// Every advertised label resolves to exactly one store.
	for _, lbl := range labels {
		got, err := collectDomainCookiesFromStore(lbl, ".google.com", nil)
		if err != nil || len(got) != 1 || got[0].Value != "profile-11" {
			t.Errorf("advertised store %q failed resolution: got=%+v err=%v", lbl, got, err)
		}
	}
}

func TestStoresNonDarwinAndSkipChromeSQLite(t *testing.T) {
	t.Run("non-darwin returns empty JSON array without Safe Storage", func(t *testing.T) {
		prev := storesOnMacOS
		storesOnMacOS = func() bool { return false }
		t.Cleanup(func() { storesOnMacOS = prev })

		stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })
		var out bytes.Buffer
		storesCmd.SetOut(&out)
		t.Cleanup(func() { storesCmd.SetOut(nil); common.JSON = false })
		common.JSON = true
		if err := storesCmd.RunE(storesCmd, nil); err != nil {
			t.Fatalf("stores on non-darwin: %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "[]" {
			t.Errorf("stores --json on non-darwin = %q, want []", got)
		}
		if n := stub.count(); n != 0 {
			t.Errorf("Safe Storage read %d time(s); want 0", n)
		}
	})

	t.Run("skip_chrome_sqlite returns empty array with stderr note", func(t *testing.T) {
		skipUnlessDarwin(t)
		seedTwoGoogleProfiles(t)
		writeFile(t, filepath.Join(common.ConfigDir, "sink.yaml"), "listen:\n  addr: 100.80.229.80:9999\npeer:\n  hostname: macbook-pro\nskip_chrome_sqlite: true\n")
		stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

		var out, errBuf bytes.Buffer
		storesCmd.SetOut(&out)
		storesCmd.SetErr(&errBuf)
		t.Cleanup(func() { storesCmd.SetOut(nil); storesCmd.SetErr(nil); common.JSON = false })
		common.JSON = true
		if err := storesCmd.RunE(storesCmd, nil); err != nil {
			t.Fatalf("stores under skip_chrome_sqlite: %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "[]" {
			t.Errorf("stores --json = %q, want []", got)
		}
		if !strings.Contains(errBuf.String(), "skip_chrome_sqlite") {
			t.Errorf("expected skip_chrome_sqlite note on stderr; got %q", errBuf.String())
		}
		if n := stub.count(); n != 0 {
			t.Errorf("Safe Storage read %d time(s); want 0", n)
		}
	})
}

func TestProfileReadGateAndStores_FailClosedOnMalformedAndUnreadableSinkYAML(t *testing.T) {
	skipUnlessDarwin(t)

	t.Run("malformed sink.yaml fails closed", func(t *testing.T) {
		seedTwoGoogleProfiles(t)
		writeFile(t, filepath.Join(common.ConfigDir, "sink.yaml"), "peer:\n  hostname: macbook-pro\n")
		stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

		if _, err := collectDomainCookiesFromStore("dia/Profile 11", ".google.com", nil); err == nil || !strings.Contains(err.Error(), "could not be loaded") {
			t.Fatalf("expected malformed sink.yaml refusal from --store; got %v", err)
		}
		if _, err := listUsableStores(&bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "could not be loaded") {
			t.Fatalf("expected malformed sink.yaml refusal from stores; got %v", err)
		}
		if n := stub.count(); n != 0 {
			t.Errorf("Safe Storage read %d time(s); want 0", n)
		}
	})

	t.Run("unreadable sink.yaml fails closed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file modes")
		}
		seedTwoGoogleProfiles(t)
		sinkPath := filepath.Join(common.ConfigDir, "sink.yaml")
		writeFile(t, sinkPath, "listen:\n  addr: 100.80.229.80:9999\npeer:\n  hostname: macbook-pro\n")
		if err := os.Chmod(sinkPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sinkPath, 0o600) })
		stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

		if _, err := collectDomainCookiesFromStore("dia/Profile 11", ".google.com", nil); err == nil || !strings.Contains(err.Error(), "could not be loaded") {
			t.Fatalf("expected unreadable sink.yaml refusal from --store; got %v", err)
		}
		if _, err := listUsableStores(&bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "could not be loaded") {
			t.Fatalf("expected unreadable sink.yaml refusal from stores; got %v", err)
		}
		if n := stub.count(); n != 0 {
			t.Errorf("Safe Storage read %d time(s); want 0", n)
		}
	})
}
