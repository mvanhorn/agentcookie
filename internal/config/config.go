// Package config loads agentcookie's on-disk configuration: source.yaml,
// sink.yaml, and blocklist.yaml. Each file is independently optional so
// `agentcookie status` can report partial state.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mvanhorn/agentcookie/internal/cdpsource"
	"github.com/mvanhorn/agentcookie/internal/gecko"
	"gopkg.in/yaml.v3"
)

// SourceConfig captures the source machine's settings: where to push, which
// Chrome profile to read from, and how transport is authenticated. After
// pairing (U5), Peer.Hostname references a key in the keystore. The
// legacy Security.SharedSecret field is kept for backwards compat with v0
// configs that predate pairing.
type SourceConfig struct {
	// Sinks is the multi-sink fan-out list: each entry carries its own
	// URL and peer (key). When non-empty it is authoritative and the
	// legacy scalar Sink/Peer fields below are ignored. When empty, a
	// legacy single-sink config is synthesized into a one-element list
	// from Sink+Peer (see ResolvedSinks), so every pre-multi-sink
	// source.yaml keeps working with no migration. omitempty keeps a
	// legacy-only config from emitting an empty sinks: key.
	Sinks   []SinkTarget `yaml:"sinks,omitempty" json:"sinks,omitempty"`
	Sink    SinkRef      `yaml:"sink,omitempty" json:"sink,omitempty"`
	Chrome  ChromeRef    `yaml:"chrome" json:"chrome"`
	Browser BrowserRef   `yaml:"browser,omitempty" json:"browser,omitempty"`
	// CDPSource reads the cookie jar through an existing loopback-only CDP
	// endpoint instead of opening the browser's encrypted SQLite database.
	// It is mutually exclusive with the browser/Chrome source reader at runtime.
	CDPSource CDPSourceRef `yaml:"cdp_source,omitempty" json:"cdp_source,omitempty"`
	Peer      PeerRef      `yaml:"peer,omitempty" json:"peer,omitempty"`
	Security  SecurityRef  `yaml:"security,omitempty" json:"security,omitempty"`
	// Cmux configures the same-machine local loop: `agentcookie cmux-sync`
	// reads this machine's Chrome and injects into this machine's cmux
	// browser. Independent of the sink/peer push path; absent = loop off.
	// Reuses the CmuxRef shape (see SinkConfig.Cmux).
	Cmux CmuxRef `yaml:"cmux,omitempty" json:"cmux,omitempty"`
}

// SinkConfig captures the sink machine's settings.
//
// SkipChromeSQLite is the v0.12.0-beta.3 headless-sink flag. When true,
// the sink never reads Chrome Safe Storage and never writes Chrome's
// SQLite/leveldb/indexeddb files. The sidecar (~/.agentcookie/cookies-plain.db,
// pair-derived shared key) and adapter push (per-PP-CLI session files)
// remain the cookie-delivery paths and are unaffected. This unblocks
// SSH-only installs on headless Mac minis where no GUI session can
// answer the Chrome Safe Storage Keychain prompt.
//
// Delivery is the v0.13 universal-cookie-delivery marker. It records the
// INTENT a wizard install resolved to, so `doctor` can report "any cookie
// CLI works here" vs "degraded" without re-inferring it from
// SkipChromeSQLite + keychain probe state. Values: "universal" (real
// Default Chrome profile + any-app keychain open) or "degraded" (the
// -T/skip_chrome_sqlite opt-out). It is omitempty: an existing sink.yaml
// written before this field keeps its current behavior with no migration
// and no silent flip on a binary upgrade.
type SinkConfig struct {
	Listen           ListenRef   `yaml:"listen" json:"listen"`
	Chrome           ChromeRef   `yaml:"chrome" json:"chrome"`
	Peer             PeerRef     `yaml:"peer,omitempty" json:"peer,omitempty"`
	Security         SecurityRef `yaml:"security,omitempty" json:"security,omitempty"`
	SkipChromeSQLite bool        `yaml:"skip_chrome_sqlite,omitempty" json:"skip_chrome_sqlite,omitempty"`
	CDP              CDPRef      `yaml:"cdp,omitempty" json:"cdp,omitempty"`
	LiveCDP          LiveCDPRef  `yaml:"live_cdp,omitempty" json:"live_cdp,omitempty"`
	Cmux             CmuxRef     `yaml:"cmux,omitempty" json:"cmux,omitempty"`
	Delivery         string      `yaml:"delivery,omitempty" json:"delivery,omitempty"`
	// Pull makes this sink a puller (a teammate written by `agentcookie
	// join`): it polls the pinned laptop's GET /pull and never binds a
	// listener, so listen.addr is not required.
	Pull PullRef `yaml:"pull,omitempty" json:"pull,omitempty"`
}

// PullRef configures pull mode. From is the laptop's pinned MagicDNS name
// (host or host:port; the port defaults to 9998). Cadence is turn or
// turn+timer. Proxy, when set, carries every pull and pairing request and
// wins over HTTP_PROXY/HTTPS_PROXY. As is this agent's Tincan name (join's
// --as); pulls name it in X-Agentcookie-Teammate so a laptop serving two
// agents on one machine knows whose key was lost.
type PullRef struct {
	From    string  `yaml:"from" json:"from"`
	Cadence Cadence `yaml:"cadence,omitempty" json:"cadence,omitempty"`
	Proxy   string  `yaml:"proxy,omitempty" json:"proxy,omitempty"`
	As      string  `yaml:"as,omitempty" json:"as,omitempty"`
}

// PullMode reports whether sink.yaml configures pull mode.
func (c *SinkConfig) PullMode() bool { return c != nil && c.Pull.From != "" }

// CmuxRef configures the cmux cookie-delivery surface (a fourth surface
// alongside Chrome SQLite, the sidecar, and the per-CLI adapters). When
// Enabled, the sink injects the synced cookies into cmux's embedded
// WebKit browser after each /sync via `cmux rpc browser.cookies.set`, so
// an agent driving cmux's browser wakes up authenticated. cmux holds its
// own WebKit cookie jar (separate from Chrome's SQLite), so this surface
// is purely additive.
//
// omitempty keeps a pre-cmux sink.yaml valid with the surface off: an
// absent block decodes to Enabled=false and the sink never touches cmux.
//
// NOTE: cmux's RPC socket defaults to socketControlMode "cmuxOnly", which
// rejects this sink (a LaunchAgent, not a cmux child). `agentcookie
// doctor` detects that and prints the one-line remediation
// (socketControlMode allowAll/password in ~/.config/cmux/cmux.json, then
// a full cmux restart -- the mode is read only at app launch).
type CmuxRef struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// CmuxPath overrides the cmux CLI location. Empty uses the
	// canonical app-bundle path with a PATH fallback (see
	// internal/sinkpush.NewCmux).
	CmuxPath string `yaml:"cmux_path,omitempty" json:"cmux_path,omitempty"`
	// DomainFilter narrows which cookies reach cmux, as SQLite-LIKE
	// host_key patterns (e.g. "%github.com"). Empty means deliver the
	// full synced set (after the sink's blocklist filter).
	DomainFilter []string `yaml:"domain_filter,omitempty" json:"domain_filter,omitempty"`
}

// CDPRef configures the v0.12.0-beta.3 CDP-injection mode. When Enabled,
// the sink launches a headless Chrome via chromedp after each /sync and
// pushes the synced cookies through Storage.setCookies. Chrome encrypts
// its own SQLite with its own Safe Storage key; agentcookie never reads
// Chrome's Keychain item on this path.
type CDPRef struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	ProfileDir string `yaml:"profile_dir,omitempty" json:"profile_dir,omitempty"`
}

// LiveCDPRef configures the Linux sink's attach-to-existing-Chrome CDP
// injection path. Unlike CDPRef (which launches its own Chrome), LiveCDP
// attaches to a Chrome that the agent runtime (e.g., Grok Bot) already
// started with --remote-debugging-port. This is the primary Linux sink
// injection mechanism: no Keychain, no Chrome SQLite rewrite.
type LiveCDPRef struct {
	Enabled  bool   `yaml:"enabled" json:"enabled"`
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"` // default http://127.0.0.1:9223
}

// PeerRef names the other side of a paired sync relationship. Hostname is
// the key under ~/.config/agentcookie/keys/.
type PeerRef struct {
	Hostname string `yaml:"hostname" json:"hostname"`
}

type SinkRef struct {
	URL string `yaml:"url" json:"url"`
}

// SinkTarget is one entry in the multi-sink fan-out list: a sink URL plus
// the peer hostname naming its key under keys/. A push seals the payload
// once per SinkTarget with that peer's key and POSTs it to URL. Peer may
// be empty only for a legacy single-sink config synthesized from the
// scalar Sink/Peer fields, in which case the transport falls back to the
// legacy Security.SharedSecret (see ResolvedSinks and LoadSource).
type SinkTarget struct {
	URL  string `yaml:"url" json:"url"`
	Peer string `yaml:"peer,omitempty" json:"peer,omitempty"`
}

// ResolvedSinks returns the effective fan-out list. Sinks wins when
// present; otherwise a legacy scalar Sink.URL is synthesized into a
// one-element list carrying the scalar Peer.Hostname. When neither is set
// it returns nil (no delivery), so a mis-written config fails visibly at
// the caller rather than POSTing to an empty URL. Every consumer resolves
// sinks through this method so the legacy fallback lives in one place.
func (c *SourceConfig) ResolvedSinks() []SinkTarget {
	if len(c.Sinks) > 0 {
		return c.Sinks
	}
	if c.Sink.URL != "" {
		return []SinkTarget{{URL: c.Sink.URL, Peer: c.Peer.Hostname}}
	}
	return nil
}

type ListenRef struct {
	Addr string `yaml:"addr" json:"addr"`
}

type ChromeRef struct {
	DBPath string `yaml:"db_path" json:"db_path"`
}

// CDPSourceRef selects a pre-existing browser to read through CDP. The
// endpoint is restricted to a loopback HTTP origin during config loading.
type CDPSourceRef struct {
	Enabled  bool   `yaml:"enabled" json:"enabled"`
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
}

type BrowserRef struct {
	Name    string `yaml:"name" json:"name"`
	Profile string `yaml:"profile" json:"profile"`
}

type browserPathRef struct {
	SupportDir []string
}

const (
	defaultBrowserName    = "chrome"
	defaultBrowserProfile = "Default"
)

// Mirror of internal/chrome's browser registry (path side only). Kept in
// sync by the guard tests in internal/cli; config stays free of the chrome
// package's CGO sqlite dependency. See internal/chrome/browser.go for the
// keychain strings and per-browser notes.
var sourceBrowserPaths = map[string]browserPathRef{
	defaultBrowserName: {SupportDir: []string{"Google", "Chrome"}},
	"atlas":            {SupportDir: []string{"com.openai.atlas", "browser-data", "host"}},
	"brave":            {SupportDir: []string{"BraveSoftware", "Brave-Browser"}},
	"edge":             {SupportDir: []string{"Microsoft Edge"}},
	"arc":              {SupportDir: []string{"Arc", "User Data"}},
	"dia":              {SupportDir: []string{"Dia", "User Data"}},
	"ardia":            {SupportDir: []string{"com.ardia.browser", "Chromium"}},
}

// SecurityRef holds transport credentials. SharedSecret is the pre-pairing
// stopgap; U5 replaces it with a pairing-derived per-peer key persisted in the
// OS keychain.
type SecurityRef struct {
	SharedSecret string `yaml:"shared_secret" json:"-"` // never marshal to JSON
}

// LoadSource reads source.yaml from dir.
func LoadSource(dir string) (*SourceConfig, error) {
	path := filepath.Join(dir, "source.yaml")
	var cfg SourceConfig
	if err := loadYAML(path, &cfg); err != nil {
		return nil, err
	}
	sinks := cfg.ResolvedSinks()
	if len(sinks) == 0 {
		// Teammate mode delivers by pull only, so a source with listed
		// teammates needs no push sink. teammates.yaml is consulted only
		// here; source.yaml itself gains no keys (older binaries still
		// load it with strict decoding).
		tm, tmErr := LoadTeammates(dir)
		if tmErr != nil {
			return nil, fmt.Errorf("%s: no sink configured and %s did not load: %w", path, TeammatesFile, tmErr)
		}
		if tm == nil || len(tm.Teammates) == 0 {
			return nil, fmt.Errorf("%s: at least one sink is required (set sink.url, or a sinks: list, or list teammates in %s)", path, TeammatesFile)
		}
	}
	for i, s := range sinks {
		if s.URL == "" {
			return nil, fmt.Errorf("%s: sinks[%d].url is required", path, i)
		}
		// Each sink needs a credential: its own peer key, or the legacy
		// shared secret when the sink carries no peer (the synthesized
		// legacy single-sink case). A sink with no peer and no shared
		// secret has no way to seal, so reject it rather than silently
		// producing an unsealable push.
		if s.Peer == "" && cfg.Security.SharedSecret == "" {
			return nil, fmt.Errorf("%s: sink %q needs either a peer (paired key) or security.shared_secret (legacy)", path, s.URL)
		}
	}
	if err := validateSharedSecret(path, cfg.Security.SharedSecret); err != nil {
		return nil, err
	}
	if err := resolveSourcePaths(path, &cfg, false); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadSourceLocal loads source.yaml for local-only consumers like
// `cmux-sync`, which read Chrome and act on this machine alone. Unlike
// LoadSource it does NOT require sink.url or a peer/secret -- the local
// loop has no push target, so demanding push config would break the
// documented "no sink, no peer" use case. A missing source.yaml is fine:
// it yields defaults (default Chrome path, no blocklist, cmux off).
func LoadSourceLocal(dir string) (*SourceConfig, error) {
	return LoadSourceLocalForBrowser(dir, "")
}

// LoadSourceLocalForBrowser is LoadSourceLocal for a command run with a
// --browser override. When source.yaml names a Gecko browser and override
// names a different browser, the configured browser's profile is not
// resolved: the override replaces it, so a missing or ambiguous profile of
// the configured browser must not block the command. Chrome.DBPath is then
// left empty for the caller's override handling to fill in. An empty
// override behaves exactly like LoadSourceLocal.
func LoadSourceLocalForBrowser(dir, override string) (*SourceConfig, error) {
	path := filepath.Join(dir, "source.yaml")
	var cfg SourceConfig
	if _, statErr := os.Stat(path); statErr == nil {
		if err := loadYAML(path, &cfg); err != nil {
			return nil, err
		}
	}
	override = strings.TrimSpace(override)
	skipGeckoProfile := override != "" && gecko.IsBrowser(cfg.Browser.Name) &&
		!strings.EqualFold(override, strings.TrimSpace(cfg.Browser.Name))
	if err := resolveSourcePaths(path, &cfg, skipGeckoProfile); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// resolveSourcePaths applies the browser/Chrome-path/cmux-path resolution
// shared by LoadSource and LoadSourceLocal (everything except the
// push-only sink/peer/secret validation). skipGeckoProfile leaves an unset
// Chrome.DBPath empty instead of resolving the configured Gecko profile.
func resolveSourcePaths(path string, cfg *SourceConfig, skipGeckoProfile bool) error {
	if cfg.CDPSource.Enabled {
		if err := cdpsource.ValidateEndpoint(cfg.CDPSource.Endpoint); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if cfg.Chrome.DBPath != "" || cfg.Browser.Name != "" || cfg.Browser.Profile != "" {
			return fmt.Errorf("%s: cdp_source cannot be combined with chrome.db_path or browser configuration", path)
		}
		return nil
	}
	cfg.Chrome.DBPath = ExpandTilde(cfg.Chrome.DBPath)
	if cfg.Browser.Name != "" && !gecko.IsBrowser(cfg.Browser.Name) {
		if _, err := lookupSourceBrowserPath(cfg.Browser.Name); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if cfg.Chrome.DBPath == "" && !skipGeckoProfile {
		if cfg.Browser.Name != "" || cfg.Browser.Profile != "" {
			dbPath, err := SourceBrowserCookiesPath(cfg.Browser.Name, cfg.Browser.Profile)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			cfg.Chrome.DBPath = dbPath
		} else {
			cfg.Chrome.DBPath = DefaultChromeCookiesPath()
		}
	}
	if cfg.Cmux.CmuxPath != "" {
		cfg.Cmux.CmuxPath = ExpandTilde(cfg.Cmux.CmuxPath)
	}
	return nil
}

// LoadSink reads sink.yaml from dir.
func LoadSink(dir string) (*SinkConfig, error) {
	path := filepath.Join(dir, "sink.yaml")
	data, err := readYAMLFile(path)
	if err != nil {
		return nil, err
	}
	var cfg SinkConfig
	if err := decodeYAMLStrict(path, data, &cfg); err != nil {
		return nil, err
	}
	// Probe the same bytes for an explicit live_cdp.enabled so the Linux
	// default below can tell "set to false" from "not set" (#149).
	liveCDPEnabled, err := probeLiveCDPEnabled(data)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	cfg.Chrome.DBPath = ExpandTilde(cfg.Chrome.DBPath)
	// v0.12 S1: no permissive default for listen.addr. Pre-v0.12 sink.yaml
	// files that omit the address used to fall through to 127.0.0.1:9999;
	// that masked the wizard's silent-detection-failure -> 0.0.0.0 path
	// further upstream. Empty here is now a config error; the wizard
	// install writes a concrete tailnet 100.x address (see
	// internal/tsclient.RequireTailnetIP).
	// Pull mode never binds, so it needs no listen.addr.
	if cfg.PullMode() {
		switch cfg.Pull.Cadence {
		case "", CadenceTurn, CadenceTurnTimer:
		default:
			return nil, fmt.Errorf("%s: pull.cadence must be %q or %q (got %q)", path, CadenceTurn, CadenceTurnTimer, cfg.Pull.Cadence)
		}
	} else if cfg.Listen.Addr == "" {
		return nil, fmt.Errorf("%s: listen.addr is required (run `agentcookie wizard install --as sink` to detect your Tailscale 100.x address, or set it explicitly)", path)
	}
	if cfg.Peer.Hostname == "" && cfg.Security.SharedSecret == "" {
		return nil, fmt.Errorf("%s: either peer.hostname (paired key) or security.shared_secret (legacy) is required", path)
	}
	if err := validateSharedSecret(path, cfg.Security.SharedSecret); err != nil {
		return nil, err
	}
	if cfg.Chrome.DBPath == "" {
		cfg.Chrome.DBPath = DefaultChromeCookiesPath()
	}
	if cfg.Cmux.CmuxPath != "" {
		cfg.Cmux.CmuxPath = ExpandTilde(cfg.Cmux.CmuxPath)
	}
	// Linux sink defaults: skip Chrome SQLite (no Keychain to read Safe Storage),
	// enable live CDP attach (inject into agent runtime's Chrome) unless
	// sink.yaml sets live_cdp.enabled explicitly.
	if IsLinux() {
		applyLinuxSinkDefaults(&cfg, liveCDPEnabled)
	}
	return &cfg, nil
}

// applyLinuxSinkDefaults sets Linux-appropriate sink defaults. Linux cannot
// read Chrome Safe Storage via macOS Keychain, so it skips Chrome SQLite
// writes by default. The primary injection path is live CDP attach to a
// Chrome the agent runtime already started with --remote-debugging-port.
//
// liveCDPEnabled is the explicit live_cdp.enabled value from sink.yaml,
// or nil when the key is absent (see probeLiveCDPEnabled).
func applyLinuxSinkDefaults(cfg *SinkConfig, liveCDPEnabled *bool) {
	// skip_chrome_sqlite is always true on Linux: there is no Keychain to
	// decrypt Chrome's SQLite, so don't try. This is forced on purpose and
	// sink.yaml cannot turn it off.
	cfg.SkipChromeSQLite = true

	// Default live_cdp.enabled to true on Linux only when sink.yaml does
	// not set it and the launch-our-own-Chrome CDP path is off. This is
	// the primary Linux injection path: attach to the agent runtime's
	// Chrome CDP port (default 9223). An explicit value, including false,
	// is kept as decoded.
	if liveCDPEnabled == nil && !cfg.CDP.Enabled {
		cfg.LiveCDP.Enabled = true
	}
}

// probeLiveCDPEnabled reports whether data sets live_cdp.enabled
// explicitly. It returns nil when the key is absent, including when the
// live_cdp block sets only other fields. It decodes without KnownFields:
// callers run the strict decode first, so this never loosens validation.
func probeLiveCDPEnabled(data []byte) (*bool, error) {
	var probe struct {
		LiveCDP struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"live_cdp"`
	}
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&probe); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return probe.LiveCDP.Enabled, nil
}

// validateSharedSecret enforces a 32-byte minimum on the legacy
// security.shared_secret YAML field. v0.12 rejects shorter values
// because newGCM derives the AES key by SHA-256-hashing the secret;
// a short secret produced a weak AEAD key. Pairing-derived 32-byte
// keys bypass the SHA-256 step entirely and never fail this check.
// Empty secret is permitted here: the paired-key path is the
// canonical credential and the legacy field is optional.
func validateSharedSecret(path, secret string) error {
	if secret == "" {
		return nil
	}
	if len(secret) < 32 {
		return fmt.Errorf("%s: security.shared_secret must be at least 32 bytes (got %d); prefer pairing (`agentcookie pair`) over a typed secret", path, len(secret))
	}
	return nil
}

func loadYAML(path string, out any) error {
	data, err := readYAMLFile(path)
	if err != nil {
		return err
	}
	return decodeYAMLStrict(path, data, out)
}

// readYAMLFile reads a config file, naming it in the error.
func readYAMLFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("not found: %s (start from examples/ in this repo): %w", path, err)
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return data, nil
}

// decodeYAMLStrict decodes data into out, rejecting unknown keys.
func decodeYAMLStrict(path string, data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// ExpandTilde turns a leading "~/" into the user's home dir. Leaves all other
// paths alone.
func ExpandTilde(p string) string {
	if !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}

// DefaultChromeCookiesPath returns the default Chrome cookies SQLite path on
// macOS. Kept here so config can populate omitted db_path fields without
// importing chrome (which pulls CGO sqlite).
func DefaultChromeCookiesPath() string {
	path, _ := SourceBrowserCookiesPath(defaultBrowserName, defaultBrowserProfile)
	return path
}

// SourceBrowserCookiesPath returns the Cookies SQLite path for the configured
// source browser. Empty name/profile default to Chrome/Default.
// On macOS: ~/Library/Application Support/<browser>/<profile>/Cookies
// On Linux: ~/.config/<browser>/<profile>/Cookies
func SourceBrowserCookiesPath(name, profile string) (string, error) {
	if b, ok := gecko.Lookup(name); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir, err := gecko.ResolveProfile(b, home, IsLinux(), profile)
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, gecko.CookiesFile), nil
	}
	ref, err := lookupSourceBrowserPath(name)
	if err != nil {
		return "", err
	}
	if profile == "" {
		profile = defaultBrowserProfile
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	var parts []string
	if IsLinux() {
		parts = []string{home, ".config"}
		parts = append(parts, linuxSupportDir(ref.SupportDir)...)
	} else {
		parts = []string{home, "Library", "Application Support"}
		parts = append(parts, ref.SupportDir...)
	}
	parts = append(parts, profile, "Cookies")
	return filepath.Join(parts...), nil
}

// linuxSupportDir converts macOS Application Support subdirectory names to
// their Linux ~/.config equivalents.
func linuxSupportDir(macDirs []string) []string {
	if len(macDirs) == 0 {
		return macDirs
	}
	// Map known macOS paths to Linux equivalents.
	switch macDirs[0] {
	case "Google":
		if len(macDirs) >= 2 && macDirs[1] == "Chrome" {
			return []string{"google-chrome"}
		}
		return macDirs
	case "Chromium":
		return []string{"chromium"}
	case "BraveSoftware":
		return macDirs // Same structure on Linux
	case "Microsoft Edge":
		return []string{"microsoft-edge"}
	case "com.openai.atlas":
		return macDirs // Atlas is macOS-only
	case "Arc", "Dia", "com.ardia.browser":
		return macDirs // Arc, Dia, and Ardia are macOS-only
	default:
		return macDirs
	}
}

func lookupSourceBrowserPath(name string) (browserPathRef, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		key = defaultBrowserName
	}
	ref, ok := sourceBrowserPaths[key]
	if !ok {
		return browserPathRef{}, fmt.Errorf("unsupported browser %q (supported: %s)", name, strings.Join(SupportedBrowserNames(), ", "))
	}
	ref.SupportDir = append([]string(nil), ref.SupportDir...)
	return ref, nil
}

// SupportedBrowserNames returns the source-browser adapter names accepted by
// source.yaml.
func SupportedBrowserNames() []string {
	names := make([]string, 0, len(sourceBrowserPaths))
	for name := range sourceBrowserPaths {
		names = append(names, name)
	}
	names = append(names, gecko.Names()...)
	sort.Strings(names)
	return names
}
