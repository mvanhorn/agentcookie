package tsclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestStatus_ParseSampleJSON(t *testing.T) {
	// Sample shape from `tailscale status --json` on a real tailnet,
	// trimmed to the fields tsclient consumes.
	raw := `{
	  "Version": "1.96.5",
	  "Self": {
	    "HostName": "matts-mac-mini",
	    "DNSName": "matts-mac-mini.tail-xxxx.ts.net.",
	    "TailscaleIPs": ["100.80.229.80"],
	    "ExitNodeOption": false,
	    "ExitNode": false,
	    "Online": true
	  },
	  "Peer": {
	    "abc123": {
	      "HostName": "MacBook Pro (44)",
	      "DNSName": "macbook-pro-44.tail-xxxx.ts.net.",
	      "TailscaleIPs": ["100.98.176.68"],
	      "ExitNodeOption": true,
	      "ExitNode": false,
	      "Online": true
	    }
	  }
	}`
	var st Status
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	if st.SelfHostname() != "matts-mac-mini" {
		t.Errorf("self hostname: got %q", st.SelfHostname())
	}
	if st.SelfAdvertisesExitNode() {
		t.Error("self should not advertise exit-node")
	}
	if st.SelfUsesExitNode() {
		t.Error("self should not be using exit-node")
	}

	p := st.FindPeer("macbook-pro-44")
	if p == nil {
		t.Fatal("expected to find peer by DNS label")
	}
	if !p.ExitNodeOption {
		t.Error("peer should advertise exit-node")
	}
	if p.TailscaleIPs[0] != "100.98.176.68" {
		t.Errorf("peer IP: got %v", p.TailscaleIPs)
	}
}

func TestFindPeer_Misses(t *testing.T) {
	st := &Status{Peer: map[string]*PeerStatus{
		"a": {HostName: "alpha", DNSName: "alpha.example.ts.net."},
	}}
	if got := st.FindPeer("zulu"); got != nil {
		t.Errorf("expected nil for missing peer, got %v", got)
	}
	if got := (*Status)(nil).FindPeer("alpha"); got != nil {
		t.Errorf("nil receiver should return nil, got %v", got)
	}
}

func TestResolvePeerIP(t *testing.T) {
	cases := []struct {
		name     string
		status   *Status
		hostname string
		wantIP   string
		wantErr  error
	}{
		{
			name: "online peer by hostname",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantIP:   "100.124.19.34",
		},
		{
			name: "online peer by MagicDNS short name",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot-1", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantIP:   "100.124.19.34",
		},
		{
			name: "online peer by full FQDN",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot-1", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot.tail-xxxx.ts.net.",
			wantIP:   "100.124.19.34",
		},
		{
			name: "online peer by FQDN without trailing dot",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot-1", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot.tail-xxxx.ts.net",
			wantIP:   "100.124.19.34",
		},
		{
			name: "duplicate hostname: prefer online over offline",
			status: &Status{Peer: map[string]*PeerStatus{
				"stale": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.87.49.2"}, Online: false},
				"live":  {HostName: "grok-bot-1", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantIP:   "100.124.19.34",
		},
		{
			name: "duplicate hostname both share MagicDNS: prefer online",
			status: &Status{Peer: map[string]*PeerStatus{
				"old": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.87.49.2"}, Online: false},
				"new": {HostName: "grok-bot", DNSName: "grok-bot-1.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantIP:   "100.124.19.34",
		},
		{
			name: "all matching peers offline",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.87.49.2"}, Online: false},
				"b": {HostName: "grok-bot", DNSName: "grok-bot-2.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.87.49.3"}, Online: false},
			}},
			hostname: "grok-bot",
			wantErr:  ErrPeerOffline,
		},
		{
			name: "ambiguous: multiple online peers same hostname",
			status: &Status{Peer: map[string]*PeerStatus{
				"node1": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.87.49.2"}, Online: true},
				"node2": {HostName: "grok-bot", DNSName: "grok-bot-2.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantErr:  ErrAmbiguousPeer,
		},
		{
			name: "peer not found",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "alpha", DNSName: "alpha.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.80.229.80"}, Online: true},
			}},
			hostname: "grok-bot",
			wantErr:  ErrPeerNotFound,
		},
		{
			name:     "nil status",
			status:   nil,
			hostname: "grok-bot",
			wantErr:  ErrPeerNotFound,
		},
		{
			name: "peer online but no IPv4",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"fd7a:115c:a1e0::1"}, Online: true},
			}},
			hostname: "grok-bot",
			wantErr:  ErrPeerNoIPv4,
		},
		{
			name: "case insensitive match",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "Grok-Bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
			}},
			hostname: "GROK-BOT",
			wantIP:   "100.124.19.34",
		},
		{
			name: "peer with multiple IPs picks first IPv4",
			status: &Status{Peer: map[string]*PeerStatus{
				"a": {HostName: "grok-bot", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"fd7a:115c:a1e0::1", "100.124.19.34"}, Online: true},
			}},
			hostname: "grok-bot",
			wantIP:   "100.124.19.34",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.status.ResolvePeerIP(tc.hostname)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("expected error %v, got nil (ip=%q)", tc.wantErr, got)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("error: got %v, want sentinel %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantIP {
				t.Errorf("ip: got %q, want %q", got, tc.wantIP)
			}
		})
	}
}

func TestIsIPAddress(t *testing.T) {
	cases := map[string]bool{
		"100.80.229.80":             true,
		"192.168.1.1":               true,
		"127.0.0.1":                 true,
		"0.0.0.0":                   true,
		"::1":                       true,
		"fd7a:115c:a1e0::1":         true,
		"grok-bot":                  false,
		"grok-bot.tail-xxxx.ts.net": false,
		"localhost":                 false,
		"":                          false,
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			if got := isIPAddress(in); got != want {
				t.Errorf("isIPAddress(%q) = %v, want %v", in, got, want)
			}
		})
	}
}

func TestResolveSinkURL_IPPassthrough(t *testing.T) {
	// When the URL already contains an IP, ResolveSinkURL should return it unchanged.
	// This test doesn't need Tailscale CLI since IP URLs bypass resolution.
	cases := []string{
		"http://100.80.229.80:9999/sync",
		"http://127.0.0.1:9999/sync",
		"http://192.168.1.1:8080/healthz",
	}
	for _, rawURL := range cases {
		t.Run(rawURL, func(t *testing.T) {
			// Even if Tailscale is not available, IP URLs should pass through
			got, err := resolveSinkURLWithStatus(nil, rawURL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != rawURL {
				t.Errorf("got %q, want %q", got, rawURL)
			}
		})
	}
}

func TestResolveSinkURL_HostnameResolution(t *testing.T) {
	st := &Status{Peer: map[string]*PeerStatus{
		"live": {HostName: "grok-bot-1", DNSName: "grok-bot.tail-xxxx.ts.net.", TailscaleIPs: []string{"100.124.19.34"}, Online: true},
	}}

	cases := []struct {
		name    string
		rawURL  string
		wantURL string
	}{
		{
			name:    "short hostname",
			rawURL:  "http://grok-bot:9999/sync",
			wantURL: "http://100.124.19.34:9999/sync",
		},
		{
			name:    "FQDN hostname",
			rawURL:  "http://grok-bot.tail-xxxx.ts.net:9999/sync",
			wantURL: "http://100.124.19.34:9999/sync",
		},
		{
			name:    "preserves path",
			rawURL:  "http://grok-bot:9999/healthz",
			wantURL: "http://100.124.19.34:9999/healthz",
		},
		{
			name:    "preserves query",
			rawURL:  "http://grok-bot:9999/sync?foo=bar",
			wantURL: "http://100.124.19.34:9999/sync?foo=bar",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSinkURLWithStatus(st, tc.rawURL)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantURL {
				t.Errorf("got %q, want %q", got, tc.wantURL)
			}
		})
	}
}

func TestResolveSinkURL_HostnameNotFound(t *testing.T) {
	st := &Status{Peer: map[string]*PeerStatus{}}
	rawURL := "http://unknown-host:9999/sync"

	got, err := resolveSinkURLWithStatus(st, rawURL)
	if err == nil {
		t.Fatal("expected error for unknown hostname")
	}
	if !errors.Is(err, ErrPeerNotFound) {
		t.Errorf("error: got %v, want sentinel %v", err, ErrPeerNotFound)
	}
	// Should return original URL on error
	if got != rawURL {
		t.Errorf("on error, should return original URL: got %q, want %q", got, rawURL)
	}
}

// resolveSinkURLWithStatus is a test helper that resolves a sink URL using a
// pre-populated Status rather than calling the Tailscale CLI.
func resolveSinkURLWithStatus(st *Status, rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, err
	}

	host := parsed.Hostname()
	port := parsed.Port()

	if isIPAddress(host) {
		return rawURL, nil
	}

	if st == nil {
		return rawURL, nil
	}

	resolvedIP, err := st.ResolvePeerIP(host)
	if err != nil {
		return rawURL, err
	}

	newHost := resolvedIP
	if port != "" {
		newHost = resolvedIP + ":" + port
	}
	parsed.Host = newHost

	return parsed.String(), nil
}

// Doctor names a teammate's ACL tag by looking up its bound node's
// StableID in `tailscale status --json`.
func TestStatus_PeerByStableIDCarriesTags(t *testing.T) {
	raw := `{"Peer": {
	  "k1": {"ID": "nUSER", "HostName": "laptop"},
	  "k2": {"ID": "nGROK", "HostName": "grok-bot", "Tags": ["tag:grokbot", "tag:agents"]}
	}}`
	var st Status
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	p := st.PeerByStableID("nGROK")
	if p == nil || p.HostName != "grok-bot" || len(p.Tags) != 2 || p.Tags[0] != "tag:grokbot" {
		t.Fatalf("peer = %+v", p)
	}
	if st.PeerByStableID("nNONE") != nil || st.PeerByStableID("") != nil {
		t.Fatal("unknown or empty StableID must match nothing")
	}
}

func TestIsTailscaleIP(t *testing.T) {
	cases := map[string]bool{
		"100.64.0.1":         true,
		"100.127.255.254":    true,
		"100.63.255.255":     false,
		"100.128.0.1":        false,
		"192.168.1.1":        false,
		"fd7a:115c:a1e0::1":  true,
		"fd7a:115c:a1e1::1":  false,
		"::ffff:100.100.1.1": true,
		"grok-bot":           false,
		"":                   false,
	}
	for in, want := range cases {
		if got := IsTailscaleIP(in); got != want {
			t.Errorf("IsTailscaleIP(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPeerByIP(t *testing.T) {
	st := &Status{Peer: map[string]*PeerStatus{
		"a": {HostName: "a", TailscaleIPs: []string{"100.101.102.103", "fd7a:115c:a1e0::abcd"}},
		"b": {HostName: "b", TailscaleIPs: []string{"100.87.49.2"}},
	}}
	if p := st.PeerByIP("100.87.49.2"); p == nil || p.HostName != "b" {
		t.Errorf("IPv4 lookup = %+v, want b", p)
	}
	if p := st.PeerByIP("fd7a:115c:a1e0:0::abcd"); p == nil || p.HostName != "a" {
		t.Errorf("IPv6 lookup = %+v, want a", p)
	}
	if p := st.PeerByIP("100.64.0.9"); p != nil {
		t.Errorf("unknown IP = %+v, want nil", p)
	}
	var nilStatus *Status
	if p := nilStatus.PeerByIP("100.87.49.2"); p != nil {
		t.Errorf("nil status = %+v, want nil", p)
	}
}

func TestCurrentStatusUsesSeam(t *testing.T) {
	want := &Status{Version: "test"}
	restore := SetStatusForTesting(func(context.Context) (*Status, error) { return want, nil })
	defer restore()
	got, err := CurrentStatus(context.Background())
	if err != nil || got != want {
		t.Fatalf("CurrentStatus = %v, %v", got, err)
	}
}

func nodeStatus() *Status {
	return &Status{
		Self: &PeerStatus{ID: "self", HostName: "bens-macbook", DNSName: "bens-macbook.tail1.ts.net.", OS: "macOS"},
		Peer: map[string]*PeerStatus{
			"a": {ID: "nA", HostName: "jamess-mac-mini", DNSName: "jamess-mac-mini.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.2"}},
			"b": {ID: "nB", HostName: "jamess-mac-mini", DNSName: "jamess-mac-mini-1.tail1.ts.net.", OS: "linux", Online: true, TailscaleIPs: []string{"100.64.0.3"}},
			"c": {ID: "nC", HostName: "studio", DNSName: "studio.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.4"}},
		},
	}
}

func TestResolvePeerNode(t *testing.T) {
	st := nodeStatus()

	p, err := st.ResolvePeerNode("studio")
	if err != nil || p.ID != "nC" {
		t.Fatalf("short name: got %v, %v", p, err)
	}
	p, err = st.ResolvePeerNode("jamess-mac-mini-1.tail1.ts.net")
	if err != nil || p.ID != "nB" {
		t.Fatalf("full DNS name picks the one node: got %v, %v", p, err)
	}

	// AE3: two online nodes share HostName; the error lists both with OS.
	_, err = st.ResolvePeerNode("jamess-mac-mini")
	if !errors.Is(err, ErrAmbiguousNode) {
		t.Fatalf("want ErrAmbiguousNode, got %v", err)
	}
	for _, want := range []string{"multiple tailnet nodes match", "use the exact full MagicDNS name", "jamess-mac-mini.tail1.ts.net", "jamess-mac-mini-1.tail1.ts.net", "macOS", "linux"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ambiguity error missing %q: %v", want, err)
		}
	}

	// An offline duplicate still makes the name ambiguous: HostName is
	// self-reported, so the online match must not win by default.
	st.Peer["a"].Online = false
	_, err = st.ResolvePeerNode("jamess-mac-mini")
	if !errors.Is(err, ErrAmbiguousNode) {
		t.Fatalf("offline duplicate: want ErrAmbiguousNode, got %v", err)
	}
	if strings.Contains(err.Error(), "online") || errors.Is(err, ErrAmbiguousPeer) {
		t.Errorf("node ambiguity must not claim the matches are online: %v", err)
	}

	if _, err = st.ResolvePeerNode("nope"); !errors.Is(err, ErrPeerNotFound) {
		t.Fatalf("want ErrPeerNotFound, got %v", err)
	}

	// Empty or dot-only names must never match peers with blank HostName/DNSName.
	st.Peer["blank"] = &PeerStatus{ID: "nBlank", HostName: "", DNSName: ""}
	for _, blank := range []string{"", "   ", "."} {
		if _, err = st.ResolvePeerNode(blank); !errors.Is(err, ErrPeerNotFound) {
			t.Errorf("blank name %q: want ErrPeerNotFound, got %v", blank, err)
		}
	}

	// Missing StableID must be rejected so identity comparisons never match "" == "".
	st.Peer["noid"] = &PeerStatus{ID: "", HostName: "no-id-box", DNSName: "no-id-box.tail1.ts.net."}
	if _, err = st.ResolvePeerNode("no-id-box"); !errors.Is(err, ErrPeerNoStableID) {
		t.Fatalf("missing StableID: want ErrPeerNoStableID, got %v", err)
	}

	// Ambiguity formatting handles missing DNSName and missing OS without " ()".
	st.Peer["d1"] = &PeerStatus{ID: "nD1", HostName: "dup-box", DNSName: "", OS: ""}
	st.Peer["d2"] = &PeerStatus{ID: "nD2", HostName: "dup-box", DNSName: "dup-box.tail1.ts.net.", OS: ""}
	_, err = st.ResolvePeerNode("dup-box")
	if !errors.Is(err, ErrAmbiguousNode) {
		t.Fatalf("dup-box: want ErrAmbiguousNode, got %v", err)
	}
	if strings.Contains(err.Error(), "()") || !strings.Contains(err.Error(), "dup-box") || !strings.Contains(err.Error(), "dup-box.tail1.ts.net") {
		t.Errorf("ambiguous formatting with empty OS/DNSName looks malformed: %v", err)
	}
}

func TestSelfDNSName(t *testing.T) {
	restore := SetStatusForTesting(func(context.Context) (*Status, error) { return nodeStatus(), nil })
	defer restore()
	got, err := SelfDNSName(context.Background())
	if err != nil || got != "bens-macbook.tail1.ts.net" {
		t.Fatalf("got %q, %v", got, err)
	}

	restore2 := SetStatusForTesting(func(context.Context) (*Status, error) { return &Status{Self: &PeerStatus{}}, nil })
	defer restore2()
	if _, err := SelfDNSName(context.Background()); err == nil {
		t.Fatal("no MagicDNS name must error")
	}

	restore3 := SetStatusForTesting(func(context.Context) (*Status, error) { return nil, ErrNotInstalled })
	defer restore3()
	if _, err := SelfDNSName(context.Background()); err == nil {
		t.Fatal("no Tailscale must error")
	}
}
