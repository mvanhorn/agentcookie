package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mvanhorn/agentcookie/internal/pairing"
	"github.com/mvanhorn/agentcookie/internal/tsclient"
)

func stubTailnet(t *testing.T, st *tsclient.Status, err error) {
	t.Helper()
	t.Cleanup(tsclient.SetStatusForTesting(func(context.Context) (*tsclient.Status, error) { return st, err }))
}

func miniStatus() *tsclient.Status {
	return &tsclient.Status{
		Self: &tsclient.PeerStatus{ID: "self", HostName: "bens-macbook", DNSName: "bens-macbook.tail1.ts.net."},
		Peer: map[string]*tsclient.PeerStatus{
			"m": {ID: "nMini", HostName: "jamess-mac-mini", DNSName: "jamess-mac-mini.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.2"}},
			"t": {ID: "nTsnet", HostName: "jamess-mac-mini", DNSName: "jamess-mac-mini-1.tail1.ts.net.", OS: "linux", Online: true, TailscaleIPs: []string{"100.64.0.3"}},
			"s": {ID: "nSrc", HostName: "bens-macbook-src", DNSName: "bens-macbook-src.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.9"}},
		},
	}
}

// AE1: the handoff has the tailnet name and no IP or binary path.
func TestPairingInfoWriterShortForm(t *testing.T) {
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := &pairingInfoWriter{
		listen: "100.64.0.1:9998", peer: "bens-macbook", from: "bens-macbook.tail1.ts.net",
		path: filepath.Join(dir, "pairing.json"), notify: make(chan pairing.Code, 1), onPlainLine: out,
	}
	if _, err := w.Write([]byte("  pairing code: ABCD-EFGH-IJKL\n")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(w.path)
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]string
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	want := "agentcookie wizard install --as sink --from bens-macbook.tail1.ts.net --code ABCD-EFGH-IJKL"
	if info["sink_run"] != want {
		t.Errorf("sink_run = %q, want %q", info["sink_run"], want)
	}
	if info["from"] != "bens-macbook.tail1.ts.net" {
		t.Errorf("from = %q", info["from"])
	}
	if strings.Contains(info["sink_run"], "100.") || strings.Contains(info["sink_run"], "/bin/") {
		t.Errorf("sink_run leaks an IP or path: %q", info["sink_run"])
	}
	if info["pair_url"] != "http://100.64.0.1:9998/pair" {
		t.Errorf("pair_url key must stay for compatibility, got %q", info["pair_url"])
	}
}

func TestSinkHandoffCommandFallsBackToIPForm(t *testing.T) {
	got, why := sinkHandoffCommand("", "bens-macbook", "100.64.0.1:9998", "ABCD-EFGH-IJKL")
	want := "agentcookie wizard install --as sink --peer bens-macbook --code ABCD-EFGH-IJKL --pair-url http://100.64.0.1:9998/pair"
	if got != want {
		t.Errorf("fallback should be exactly the runnable IP form (it is stored as sink_run):\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(why, "MagicDNS") {
		t.Errorf("fallback should say why: %q", why)
	}
}

// --from always dials port 9998, so a source on another --listen port must
// print the explicit form or the sink would dial the wrong port.
func TestSinkHandoffCommandNonDefaultPortUsesIPForm(t *testing.T) {
	got, why := sinkHandoffCommand("bens-macbook.tail1234.ts.net", "bens-macbook", "100.64.0.1:9000", "ABCD-EFGH-IJKL")
	if strings.Contains(got, "--from") || !strings.Contains(got, "--pair-url http://100.64.0.1:9000/pair") {
		t.Errorf("non-9998 listen should use the explicit form: %q", got)
	}
	if !strings.Contains(why, "port 9000") {
		t.Errorf("fallback should say why: %q", why)
	}
}

func TestResolveSinkFrom(t *testing.T) {
	stubTailnet(t, miniStatus(), nil)
	peer, url, err := resolveSinkFrom(context.Background(), "bens-macbook-src.tail1.ts.net.")
	if err != nil {
		t.Fatal(err)
	}
	if peer != "bens-macbook-src.tail1.ts.net" || url != "http://100.64.0.9:9998/pair" {
		t.Errorf("got %q %q", peer, url)
	}

	// Ambiguous: lists both nodes and points at the explicit form.
	_, _, err = resolveSinkFrom(context.Background(), "jamess-mac-mini")
	if !errors.Is(err, tsclient.ErrAmbiguousNode) || !strings.Contains(err.Error(), "--pair-url") {
		t.Errorf("ambiguous --from: %v", err)
	}
	// Unknown name: fails closed, no system DNS fallback.
	if _, _, err = resolveSinkFrom(context.Background(), "ghost"); !errors.Is(err, tsclient.ErrPeerNotFound) {
		t.Errorf("unknown --from: %v", err)
	}
	// No Tailscale: fails closed.
	stubTailnet(t, nil, tsclient.ErrNotInstalled)
	if _, _, err = resolveSinkFrom(context.Background(), "bens-macbook-src"); err == nil {
		t.Error("no tailscale must fail closed")
	}
}

func TestValidateWizardFrom(t *testing.T) {
	cases := []struct {
		role, from, pairURL, wantErr string
	}{
		{"sink", "src", "", ""},
		{"sink", "src", "http://x/pair", "--pair-url"},
		{"source", "src", "", "--as sink"},
		{"sink", "", "http://x/pair", ""},
	}
	for _, c := range cases {
		err := validateWizardFrom(c.role, c.from, c.pairURL)
		if (c.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%+v: got %v", c, err)
		}
	}
}

// AE2: only the named node passes; a lookup error fails closed.
func TestPeerNodeAuthorizer(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/pair", nil)
	req.RemoteAddr = "100.64.0.7:5555"
	lookup := func(id string, err error) func(context.Context, string) (*tsclient.WhoIsResult, error) {
		return func(context.Context, string) (*tsclient.WhoIsResult, error) {
			if err != nil {
				return nil, err
			}
			return &tsclient.WhoIsResult{StableID: id, NodeName: id + ".ts.net"}, nil
		}
	}
	for _, c := range []struct {
		name    string
		id      string
		err     error
		wantErr bool
	}{
		{"right node", "nMini", nil, false},
		{"other node", "nTsnet", nil, true},
		{"lookup error", "", errors.New("whois down"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Cleanup(SetWhoIsForTesting(lookup(c.id, c.err)))
			err := peerNodeAuthorizer("nMini", "jamess-mac-mini")(req)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, wantErr %v", err, c.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "whois down") {
				t.Errorf("refusal sent to the caller must not carry whois detail: %v", err)
			}
		})
	}
}

func TestPairListenError(t *testing.T) {
	inUse := fmt.Errorf("listen 100.64.0.1:9998: %w", syscall.EADDRINUSE)
	got := pairListenError("100.64.0.1:9998", inUse)
	for _, want := range []string{"9998", "launchctl bootout gui/$(id -u)/dev.agentcookie.source", "launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.agentcookie.source.plist", "KeepAlive"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("port-in-use error missing %q: %v", want, got)
		}
	}
	for _, bad := range []string{"launchctl stop", "launchctl start"} {
		if strings.Contains(got.Error(), bad) {
			t.Errorf("port-in-use error must not advise %q (KeepAlive restarts the daemon): %v", bad, got)
		}
	}
	other := errors.New("boom")
	if pairListenError("100.64.0.1:9998", other) != other {
		t.Error("other errors must pass through unchanged")
	}
}

func TestGuardConfigPeerMismatchNamesBothFixes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.yaml")
	if err := os.WriteFile(path, []byte("peer:\n  hostname: old-mini\nsink:\n  url: http://100.64.0.5:9999/sync\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := wizardForce
	wizardForce = false
	defer func() { wizardForce = prev }()
	err := guardConfigPeerMismatch("source", path, "new-mini")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"agentcookie sinks remove old-mini", "--add-sink", "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("source mismatch error missing %q: %v", want, err)
		}
	}
}

func TestSinkShouldPair(t *testing.T) {
	cases := []struct {
		keyExists, repair bool
		code              string
		want              bool
	}{
		{false, false, "", true},
		{false, true, "", true},
		{false, false, "ABCD-EFGH-JKLM", true},
		{true, false, "", false},
		{true, false, "ABCD-EFGH-JKLM", true},
		{true, true, "", true},
	}
	for _, c := range cases {
		if got := sinkShouldPair(c.keyExists, c.repair, c.code); got != c.want {
			t.Errorf("sinkShouldPair(%v, %v, %q) = %v, want %v", c.keyExists, c.repair, c.code, got, c.want)
		}
	}
}

func TestSinkConfigNote(t *testing.T) {
	if got := sinkConfigNote(true, "universal"); !strings.Contains(got, "wrote sink.yaml") || !strings.Contains(got, "universal") {
		t.Errorf("written note = %q", got)
	}
	got := sinkConfigNote(false, "universal")
	if !strings.Contains(got, "keeping existing sink.yaml") || !strings.Contains(got, "--force") || strings.Contains(got, "rendering") {
		t.Errorf("kept note = %q", got)
	}
}
