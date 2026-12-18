package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mvanhorn/agentcookie/internal/config"
	"github.com/mvanhorn/agentcookie/internal/keystore"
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
	want := "agentcookie wizard install --as sink --peer bens-macbook --code ABCD-EFGH-IJKL --pair-url http://100.64.0.1:9998/pair --repair"
	if got != want {
		t.Errorf("fallback should be exactly the runnable IP form with --repair (it is stored as sink_run):\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(why, "MagicDNS") {
		t.Errorf("fallback should say why: %q", why)
	}
}

// --from always dials port 9998, so a source on another --listen port must
// print the explicit form with --repair or an already-paired sink would skip pairing.
func TestSinkHandoffCommandNonDefaultPortUsesIPForm(t *testing.T) {
	got, why := sinkHandoffCommand("bens-macbook.tail1234.ts.net", "bens-macbook", "100.64.0.1:9000", "ABCD-EFGH-IJKL")
	if strings.Contains(got, "--from") || !strings.Contains(got, "--pair-url http://100.64.0.1:9000/pair") || !strings.Contains(got, "--repair") {
		t.Errorf("non-9998 listen should use the explicit form with --repair: %q", got)
	}
	if !strings.Contains(why, "port 9000") {
		t.Errorf("fallback should say why: %q", why)
	}
}

func TestResolveSinkFrom(t *testing.T) {
	stubTailnet(t, miniStatus(), nil)
	peer, url, nodeID, err := resolveSinkFrom(context.Background(), "bens-macbook-src.tail1.ts.net.")
	if err != nil {
		t.Fatal(err)
	}
	if peer != "bens-macbook-src.tail1.ts.net" || url != "http://100.64.0.9:9998/pair" || nodeID != "nSrc" {
		t.Errorf("got %q %q %q", peer, url, nodeID)
	}

	// Ambiguous: lists both nodes and points at the explicit form.
	_, _, _, err = resolveSinkFrom(context.Background(), "jamess-mac-mini")
	if !errors.Is(err, tsclient.ErrAmbiguousNode) || !strings.Contains(err.Error(), "--pair-url") {
		t.Errorf("ambiguous --from: %v", err)
	}
	// Unknown name: fails closed, no system DNS fallback.
	if _, _, _, err = resolveSinkFrom(context.Background(), "ghost"); !errors.Is(err, tsclient.ErrPeerNotFound) {
		t.Errorf("unknown --from: %v", err)
	}
	// No Tailscale: fails closed.
	stubTailnet(t, nil, tsclient.ErrNotInstalled)
	if _, _, _, err = resolveSinkFrom(context.Background(), "bens-macbook-src"); err == nil {
		t.Error("no tailscale must fail closed")
	}
}

func TestValidateWizardFrom(t *testing.T) {
	cases := []struct {
		role, from, pairURL, code, wantErr string
	}{
		{"sink", "src", "", "ABCD-EFGH-IJKL", ""},
		{"sink", "src", "", "", "--code is required with --from"},
		{"sink", "src", "http://x/pair", "ABCD-EFGH-IJKL", "--pair-url"},
		{"source", "src", "", "ABCD-EFGH-IJKL", "--as sink"},
		{"sink", "", "http://x/pair", "", ""},
	}
	for _, c := range cases {
		err := validateWizardFrom(c.role, c.from, c.pairURL, c.code)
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
	msg := err.Error()
	if strings.Index(msg, "--add-sink") > strings.Index(msg, "sinks remove") {
		t.Errorf("--add-sink must come before sinks remove (remove refuses the only sink): %v", err)
	}
}

func writeSinkPeer(t *testing.T, peer string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sink.yaml")
	if err := os.WriteFile(path, []byte("listen:\n  addr: 100.64.0.1:9999\npeer:\n  hostname: "+peer+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfiguredSinkPeerForFrom(t *testing.T) {
	stubTailnet(t, miniStatus(), nil)
	prev := wizardForce
	wizardForce = false
	defer func() { wizardForce = prev }()
	const from = "bens-macbook-src.tail1.ts.net"
	ctx := context.Background()

	// Short configured name, full --from: same node, keep the short name.
	path := writeSinkPeer(t, "bens-macbook-src")
	kept := configuredSinkPeerForFrom(ctx, path, from, "nSrc")
	if kept != "bens-macbook-src" {
		t.Fatalf("kept = %q; want the configured short name", kept)
	}
	if err := guardConfigPeerMismatch("sink", path, kept); err != nil {
		t.Errorf("guard refused the kept name without --force: %v", err)
	}
	if wizardForce {
		t.Error("--force must not be needed or set")
	}

	// Different node: nothing kept, guard refuses.
	for _, name := range []string{"jamess-mac-mini.tail1.ts.net", "ghost", "jamess-mac-mini"} {
		path = writeSinkPeer(t, name)
		if got := configuredSinkPeerForFrom(ctx, path, from, "nSrc"); got != "" {
			t.Errorf("configured %q (other/unknown/ambiguous) kept as %q", name, got)
		}
		if err := guardConfigPeerMismatch("sink", path, from); err == nil {
			t.Errorf("guard must still refuse configured %q vs %q", name, from)
		}
	}

	// Identical name, missing file, no tailscale: nothing to keep.
	if got := configuredSinkPeerForFrom(ctx, writeSinkPeer(t, from), from, "nSrc"); got != "" {
		t.Errorf("identical name kept as %q", got)
	}
	if got := configuredSinkPeerForFrom(ctx, filepath.Join(t.TempDir(), "sink.yaml"), from, "nSrc"); got != "" {
		t.Errorf("missing file kept as %q", got)
	}
	stubTailnet(t, nil, tsclient.ErrNotInstalled)
	if got := configuredSinkPeerForFrom(ctx, writeSinkPeer(t, "bens-macbook-src"), from, "nSrc"); got != "" {
		t.Errorf("no tailscale kept %q", got)
	}
}

func TestSinkPeerFor(t *testing.T) {
	stubTailnet(t, miniStatus(), nil)
	const from = "bens-macbook-src.tail1.ts.net"
	const fromID = "nSrc"
	ctx := context.Background()
	short := writeSinkPeer(t, "bens-macbook-src")

	cases := []struct {
		name, role, explicit, path, want, wantErr string
	}{
		{"sink keeps same-node short name", "sink", "", short, "bens-macbook-src", ""},
		{"explicit same-node short --peer wins over sink.yaml", "sink", "bens-macbook-src", writeSinkPeer(t, from), "bens-macbook-src", ""},
		{"explicit same-node full --peer wins over sink.yaml", "sink", from, short, from, ""},
		{"explicit --peer on different node is rejected", "sink", "jamess-mac-mini.tail1.ts.net", short, "", "different tailnet nodes"},
		{"explicit unknown --peer is rejected", "sink", "custom-name", short, "", "cannot be verified"},
		{"source never uses sink.yaml", "source", "", short, from, ""},
		{"different node falls back to --from", "sink", "", writeSinkPeer(t, "jamess-mac-mini.tail1.ts.net"), from, ""},
		{"no sink.yaml falls back to --from", "sink", "", filepath.Join(t.TempDir(), "sink.yaml"), from, ""},
	}
	for _, c := range cases {
		got, err := sinkPeerFor(ctx, c.role, c.explicit, from, fromID, c.path)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: want error containing %q, got got=%q err=%v", c.name, c.wantErr, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got (%q, %v), want (%q, nil)", c.name, got, err, c.want)
		}
	}
}

func TestSinkShouldPair(t *testing.T) {
	const from = "bens-macbook.tail1.ts.net"
	cases := []struct {
		keyExists, repair bool
		from              string
		want              bool
	}{
		{false, false, "", true},
		{false, true, "", true},
		{false, false, from, true},
		// --from means a source is waiting on this node: re-pair.
		{true, false, from, true},
		// An explicit --pair-url (install-beta.sh re-runs from shell history)
		// keeps the working key and skips pairing.
		{true, false, "", false},
		{true, true, "", true},
		{true, true, from, true},
	}
	for _, c := range cases {
		if got := sinkShouldPair(c.keyExists, c.repair, c.from); got != c.want {
			t.Errorf("sinkShouldPair(%v, %v, %q) = %v; want %v", c.keyExists, c.repair, c.from, got, c.want)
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

func oneMiniStatus() *tsclient.Status {
	return &tsclient.Status{
		Self: &tsclient.PeerStatus{ID: "self", HostName: "bens-macbook", DNSName: "bens-macbook.tail1.ts.net."},
		Peer: map[string]*tsclient.PeerStatus{
			"m": {ID: "nMini", HostName: "jamess-mac-mini", DNSName: "jamess-mac-mini.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.2"}},
			"s": {ID: "nStudio", HostName: "studio", DNSName: "studio.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.4"}},
		},
	}
}

func TestSinkForNode(t *testing.T) {
	st := oneMiniStatus()
	sinks := []config.SinkTarget{
		{URL: "http://gone.example:9999/sync", Peer: "not-on-the-tailnet"},
		{URL: "http://jamess-mac-mini.tail1.ts.net:9999/sync", Peer: "jamess-mac-mini.tail1.ts.net"},
	}
	if s, name, ok := sinkForNode(st, sinks, "nMini"); !ok || name != "jamess-mac-mini.tail1.ts.net" || s.URL != sinks[1].URL {
		t.Errorf("same node: got %q, %+v, %v", name, s, ok)
	}
	if _, name, ok := sinkForNode(st, sinks, "nStudio"); ok {
		t.Errorf("different node must not match, got %q", name)
	}
	// An empty Peer falls back to the URL host.
	legacy := []config.SinkTarget{{URL: "http://jamess-mac-mini:9999/sync"}}
	if _, name, ok := sinkForNode(st, legacy, "nMini"); !ok || name != "jamess-mac-mini" {
		t.Errorf("URL host fallback: got %q, %v", name, ok)
	}
}

// addSinkFixture points the wizard at a temp config dir with one paired sink
// and a single-node tailnet.
func addSinkFixture(t *testing.T, listen string) (sourcePath string, orig []byte) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	prevDir := common.ConfigDir
	common.ConfigDir = dir
	prevPeer, prevRepair, prevListen, prevURL, prevName := wizardPeer, wizardRepair, wizardListen, wizardSinkURL, wizardLocalName
	t.Cleanup(func() {
		common.ConfigDir = prevDir
		wizardPeer, wizardRepair, wizardListen, wizardSinkURL, wizardLocalName = prevPeer, prevRepair, prevListen, prevURL, prevName
	})
	stubTailnet(t, oneMiniStatus(), nil)
	orig = []byte("sinks:\n  - url: http://jamess-mac-mini.tail1.ts.net:9999/sync\n    peer: jamess-mac-mini.tail1.ts.net\nchrome:\n  db_path: /tmp/Cookies\n")
	sourcePath = filepath.Join(dir, "source.yaml")
	if err := os.WriteFile(sourcePath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	wizardPeer, wizardRepair, wizardListen, wizardSinkURL, wizardLocalName = "jamess-mac-mini", false, listen, "", "bens-macbook"
	return sourcePath, orig
}

func TestAddSinkRefusesMacAlreadyPairedUnderAnotherName(t *testing.T) {
	// The test holds the pairing port, so a path that tried to pair would
	// fail with "already in use" rather than "already paired".
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sourcePath, orig := addSinkFixture(t, ln.Addr().String())

	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `already paired as "jamess-mac-mini.tail1.ts.net"`) || !strings.Contains(err.Error(), "--repair") {
		t.Fatalf("want already-paired refusal naming --repair, got %v", err)
	}
	got, _ := os.ReadFile(sourcePath)
	if !bytes.Equal(got, orig) {
		t.Errorf("source.yaml changed:\n%s", got)
	}
	if entries, _ := os.ReadDir(filepath.Join(common.ConfigDir, "keys")); len(entries) != 0 {
		t.Errorf("no key may be written, found %d", len(entries))
	}
}

func TestAddSinkRepairReKeysWithoutAppending(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sourcePath, orig := addSinkFixture(t, ln.Addr().String())
	wizardRepair = true

	// The held port makes pairing fail at bind, which proves --repair got
	// past the duplicate check and tried to pair; nothing may be appended.
	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("--repair must attempt pairing, got %v", err)
	}
	got, _ := os.ReadFile(sourcePath)
	if !bytes.Equal(got, orig) {
		t.Errorf("source.yaml changed:\n%s", got)
	}
}

func TestAddSinkNewMacStillPairs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sourcePath, orig := addSinkFixture(t, ln.Addr().String())
	wizardPeer = "studio"

	// A different node is not a duplicate: it reaches the pairing bind.
	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("a new Mac must attempt pairing, got %v", err)
	}
	got, _ := os.ReadFile(sourcePath)
	if !bytes.Equal(got, orig) {
		t.Errorf("source.yaml must not change when pairing fails:\n%s", got)
	}
}

func TestAddSinkRefusesRepairOfSharedSecretSink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sourcePath, _ := addSinkFixture(t, ln.Addr().String())
	// A sink with no peer authenticates with the shared secret, so a key
	// filed under its URL host would never be read.
	orig := []byte("sinks:\n  - url: http://jamess-mac-mini:9999/sync\nsecurity:\n  shared_secret: test-only-0123456789abcdef0123456789abcdef\nchrome:\n  db_path: /tmp/Cookies\n")
	if err := os.WriteFile(sourcePath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	wizardPeer, wizardRepair = "jamess-mac-mini.tail1.ts.net", true

	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "shared secret") || !strings.Contains(err.Error(), `peer: jamess-mac-mini`) {
		t.Fatalf("want shared-secret refusal, got %v", err)
	}
	got, _ := os.ReadFile(sourcePath)
	if !bytes.Equal(got, orig) {
		t.Errorf("source.yaml changed:\n%s", got)
	}
	if entries, _ := os.ReadDir(filepath.Join(common.ConfigDir, "keys")); len(entries) != 0 {
		t.Errorf("no key may be written, found %d", len(entries))
	}
}

func TestBeginSourcePairingRefusesNodeChange(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addSinkFixture(t, ln.Addr().String())

	// The name now resolves to nMini, not the node the caller checked.
	_, _, err = beginSourcePairing(context.Background(), ln.Addr().String(), "bens-macbook", "jamess-mac-mini", "nOther", "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "changed tailnet node") {
		t.Fatalf("want node-change refusal, got %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(common.ConfigDir, "keys")); len(entries) != 0 {
		t.Errorf("no key may be written, found %d", len(entries))
	}
}

// Legacy single-sink layout: sink: takes only url, so the advice must point at
// the top-level peer.hostname, not a per-sink "peer:" key LoadSource rejects.
func TestAddSinkSharedSecretAdviceForLegacyLayout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sourcePath, _ := addSinkFixture(t, ln.Addr().String())
	orig := []byte("sink:\n  url: http://jamess-mac-mini:9999/sync\nsecurity:\n  shared_secret: test-only-0123456789abcdef0123456789abcdef\nchrome:\n  db_path: /tmp/Cookies\n")
	if err := os.WriteFile(sourcePath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	wizardRepair = true

	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "shared secret") || !strings.Contains(err.Error(), "peer.hostname") {
		t.Fatalf("want top-level peer.hostname advice, got %v", err)
	}
	if got, _ := os.ReadFile(sourcePath); !bytes.Equal(got, orig) {
		t.Errorf("source.yaml changed:\n%s", got)
	}
}

// --add-sink must hand beginSourcePairing the node it checked: if --peer
// resolves to another node on the second status read, it stops before bind.
func TestAddSinkPassesCheckedNodeToPairing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addSinkFixture(t, ln.Addr().String())
	wizardPeer = "studio"
	moved := oneMiniStatus()
	moved.Peer["s"] = &tsclient.PeerStatus{ID: "nImpostor", HostName: "studio", DNSName: "studio.tail1.ts.net.", OS: "macOS", Online: true, TailscaleIPs: []string{"100.64.0.7"}}
	calls := 0
	t.Cleanup(tsclient.SetStatusForTesting(func(context.Context) (*tsclient.Status, error) {
		calls++
		if calls == 1 {
			return oneMiniStatus(), nil
		}
		return moved, nil
	}))

	err = wizardAddSinkToSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "changed tailnet node") {
		t.Fatalf("want node-change refusal, got %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(common.ConfigDir, "keys")); len(entries) != 0 {
		t.Errorf("no key may be written, found %d", len(entries))
	}
}

// A successful --repair runs the real source listener and a real sink
// handshake on loopback (whois stubbed to the checked node), then proves the
// key is re-filed under the sink's existing name and source.yaml is untouched.
func TestAddSinkRepairSuccessReplacesKeyAndKeepsSourceYAML(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := ln.Addr().String()
	ln.Close()
	sourcePath, orig := addSinkFixture(t, listen)
	wizardRepair = true
	t.Cleanup(SetWhoIsForTesting(func(context.Context, string) (*tsclient.WhoIsResult, error) {
		return &tsclient.WhoIsResult{StableID: "nMini", NodeName: "jamess-mac-mini.tail1.ts.net"}, nil
	}))

	const existing = "jamess-mac-mini.tail1.ts.net"
	oldKey := bytes.Repeat([]byte{0x11}, 32)
	if err := keystoreSaveForTest(common.ConfigDir, existing, oldKey); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sinkErr := make(chan error, 1)
	go func() {
		infoPath := filepath.Join(os.Getenv("HOME"), ".agentcookie", "pairing.json")
		for range 200 {
			if b, err := os.ReadFile(infoPath); err == nil {
				var info map[string]string
				if json.Unmarshal(b, &info) == nil && info["code"] != "" {
					_, err := pairing.RunSink(ctx, "http://"+listen+"/pair", pairing.Code(info["code"]), "jamess-mac-mini")
					sinkErr <- err
					return
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		sinkErr <- errors.New("pairing.json never appeared")
	}()

	if err := wizardAddSinkToSource(ctx, "/bin/agentcookie", t.TempDir()); err != nil {
		t.Fatalf("repair: %v", err)
	}
	if err := <-sinkErr; err != nil {
		t.Fatalf("sink handshake: %v", err)
	}
	pk, err := keystore.Load(common.ConfigDir, existing)
	if err != nil {
		t.Fatalf("key must be filed under the existing sink name: %v", err)
	}
	if bytes.Equal(pk.Key, oldKey) {
		t.Error("repair must replace the key")
	}
	if entries, _ := os.ReadDir(filepath.Join(common.ConfigDir, "keys")); len(entries) != 1 {
		t.Errorf("want exactly one key file, found %d", len(entries))
	}
	if got, _ := os.ReadFile(sourcePath); !bytes.Equal(got, orig) {
		t.Errorf("source.yaml must stay byte-identical:\n%s", got)
	}
}

func keystoreSaveForTest(dir, peer string, key []byte) error {
	return keystore.Save(dir, &keystore.PeerKey{Peer: peer, Key: key, PairedAt: time.Now(), Fingerprint: "old", ProtocolVer: pairing.ProtocolVersion})
}

// AE5: a failed or spent code on the sink must leave the working key as it was;
// a good code replaces it. Real handshake against a single-use source handler.
func TestPairSinkAndSaveKeepsWorkingKeyOnFailure(t *testing.T) {
	dir := t.TempDir()
	const peer = "bens-macbook"
	oldKey := bytes.Repeat([]byte{0x22}, 32)
	if err := keystoreSaveForTest(dir, peer, oldKey); err != nil {
		t.Fatal(err)
	}
	const good = "ABCD-EFGH"
	used := false
	srv := httptest.NewServer(pairing.NewHandler(pairing.HandlerConfig{
		LocalHostname: "src",
		Authorize: func(_ *http.Request, req *pairing.SinkRequest) (pairing.Code, string, error) {
			if !pairing.Code(req.Code).Equal(pairing.Code(good)) {
				return "", "", &pairing.PairError{Status: http.StatusUnauthorized, Msg: "invalid pairing code"}
			}
			if used {
				return "", "", &pairing.PairError{Status: http.StatusUnauthorized, Msg: "pairing code already used"}
			}
			return pairing.Code(good), peer, nil
		},
		Complete: func(string, pairing.Code, *pairing.HandshakeResult) error { used = true; return nil },
	}))
	defer srv.Close()
	keyNow := func() []byte {
		pk, err := keystore.Load(dir, peer)
		if err != nil {
			t.Fatal(err)
		}
		return pk.Key
	}

	if _, err := pairSinkAndSave(context.Background(), dir, srv.URL, "WXYZ-WXYZ", "me", peer); err == nil {
		t.Fatal("invalid code must fail")
	}
	if !bytes.Equal(keyNow(), oldKey) {
		t.Fatal("invalid code replaced the working key")
	}
	if _, err := pairSinkAndSave(context.Background(), dir, srv.URL, good, "me", peer); err != nil {
		t.Fatalf("good code: %v", err)
	}
	newKey := keyNow()
	if bytes.Equal(newKey, oldKey) {
		t.Fatal("good code must replace the key")
	}
	if _, err := pairSinkAndSave(context.Background(), dir, srv.URL, good, "me", peer); err == nil {
		t.Fatal("spent code must fail")
	}
	if !bytes.Equal(keyNow(), newKey) {
		t.Fatal("spent code replaced the working key")
	}
}

func TestUnresolvedSinkNames(t *testing.T) {
	st := oneMiniStatus()
	sinks := []config.SinkTarget{
		{URL: "http://gone.example:9999/sync", Peer: "not-on-the-tailnet"},
		{URL: "http://10.0.0.5:9999/sync"},
		{URL: "http://jamess-mac-mini.tail1.ts.net:9999/sync", Peer: "jamess-mac-mini.tail1.ts.net"},
	}
	got := unresolvedSinkNames(st, sinks)
	if len(got) != 2 || got[0] != "not-on-the-tailnet" || got[1] != "10.0.0.5" {
		t.Errorf("got %v", got)
	}
}

func TestRunWizardInstallRejectsConflictingFromAndPeerWithoutTouchingConfigOrKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	prevDir := common.ConfigDir
	common.ConfigDir = dir
	prevRole, prevFrom, prevPeer, prevCode, prevPairURL := wizardRole, wizardFrom, wizardPeer, wizardCode, wizardPairURL
	t.Cleanup(func() {
		common.ConfigDir = prevDir
		wizardRole, wizardFrom, wizardPeer, wizardCode, wizardPairURL = prevRole, prevFrom, prevPeer, prevCode, prevPairURL
	})
	stubTailnet(t, miniStatus(), nil)

	sinkPath := filepath.Join(dir, "sink.yaml")
	origSink := []byte("listen:\n  addr: 100.64.0.1:9999\npeer:\n  hostname: jamess-mac-mini.tail1.ts.net\n")
	if err := os.WriteFile(sinkPath, origSink, 0o600); err != nil {
		t.Fatal(err)
	}
	oldKey := bytes.Repeat([]byte{0x33}, 32)
	if err := keystoreSaveForTest(dir, "jamess-mac-mini.tail1.ts.net", oldKey); err != nil {
		t.Fatal(err)
	}

	wizardRole = "sink"
	wizardFrom = "bens-macbook-src.tail1.ts.net"
	wizardPeer = "jamess-mac-mini.tail1.ts.net"
	wizardCode = "ABCD-EFGH-IJKL"
	wizardPairURL = ""
	wizardInstallCmd.SetContext(context.Background())

	err := runWizardInstall(wizardInstallCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "different tailnet nodes") {
		t.Fatalf("expected conflicting --from/--peer refusal, got %v", err)
	}
	if got, _ := os.ReadFile(sinkPath); !bytes.Equal(got, origSink) {
		t.Errorf("sink.yaml changed:\n%s", got)
	}
	pk, err := keystore.Load(dir, "jamess-mac-mini.tail1.ts.net")
	if err != nil || !bytes.Equal(pk.Key, oldKey) {
		t.Errorf("existing key changed: pk=%v err=%v", pk, err)
	}
}

func TestRunWizardInstallFromWithoutCodeFailsBeforeTailscale(t *testing.T) {
	prevRole, prevFrom, prevPeer, prevCode, prevPairURL := wizardRole, wizardFrom, wizardPeer, wizardCode, wizardPairURL
	t.Cleanup(func() {
		wizardRole, wizardFrom, wizardPeer, wizardCode, wizardPairURL = prevRole, prevFrom, prevPeer, prevCode, prevPairURL
	})
	tailscaleCalled := false
	t.Cleanup(tsclient.SetStatusForTesting(func(context.Context) (*tsclient.Status, error) {
		tailscaleCalled = true
		return miniStatus(), nil
	}))

	wizardRole = "sink"
	wizardFrom = "bens-macbook-src.tail1.ts.net"
	wizardPeer = ""
	wizardCode = ""
	wizardPairURL = ""
	wizardInstallCmd.SetContext(context.Background())

	err := runWizardInstall(wizardInstallCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--code is required with --from") {
		t.Fatalf("expected --code is required with --from, got %v", err)
	}
	if tailscaleCalled {
		t.Error("--from without --code must fail before querying Tailscale")
	}
}

func TestWizardInstallSourceValidatesPeerBeforeWritingConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	prevDir := common.ConfigDir
	common.ConfigDir = dir
	prevPeer, prevAddSink, prevRepair, prevForce := wizardPeer, wizardAddSink, wizardRepair, wizardForce
	t.Cleanup(func() {
		common.ConfigDir = prevDir
		wizardPeer, wizardAddSink, wizardRepair, wizardForce = prevPeer, prevAddSink, prevRepair, prevForce
	})
	stubTailnet(t, oneMiniStatus(), nil)
	wizardPeer, wizardAddSink, wizardRepair, wizardForce = "ghost-node", false, false, false

	err := wizardInstallSource(context.Background(), "/bin/agentcookie", t.TempDir())
	if err == nil || !errors.Is(err, tsclient.ErrPeerNotFound) {
		t.Fatalf("expected ErrPeerNotFound, got %v", err)
	}
	for _, name := range []string{"source.yaml", "blocklist.yaml"} {
		if fileExists(filepath.Join(dir, name)) {
			t.Errorf("%s must not be written when --peer fails validation", name)
		}
	}
}

func TestFallbackHandoffCommandRePairsExistingKey(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir := t.TempDir()
	const peer = "bens-macbook"
	oldKey := bytes.Repeat([]byte{0x44}, 32)
	if err := keystoreSaveForTest(dir, peer, oldKey); err != nil {
		t.Fatal(err)
	}

	const code = "ABCD-EFGH-IJKL"
	srv := httptest.NewServer(pairing.NewHandler(pairing.HandlerConfig{
		LocalHostname: peer,
		Authorize: func(_ *http.Request, req *pairing.SinkRequest) (pairing.Code, string, error) {
			if !pairing.Code(req.Code).Equal(pairing.Code(code)) {
				return "", "", &pairing.PairError{Status: http.StatusUnauthorized, Msg: "invalid pairing code"}
			}
			return pairing.Code(code), peer, nil
		},
		Complete: func(string, pairing.Code, *pairing.HandshakeResult) error { return nil },
	}))
	defer srv.Close()

	listen := strings.TrimPrefix(srv.URL, "http://")
	cmdLine, _ := sinkHandoffCommand("", peer, listen, code)
	if !strings.Contains(cmdLine, "--repair") {
		t.Fatalf("fallback handoff command must include --repair: %q", cmdLine)
	}
	// Simulate the sink wizard deciding whether to pair with the generated fallback flags.
	if !sinkShouldPair(true, strings.Contains(cmdLine, "--repair"), "") {
		t.Fatalf("sinkShouldPair must return true for generated fallback command over an existing key")
	}
	if _, err := pairSinkAndSave(ctx, dir, srv.URL, pairing.Code(code), "mini", peer); err != nil {
		t.Fatalf("fallback handshake failed: %v", err)
	}
	pk, err := keystore.Load(dir, peer)
	if err != nil || bytes.Equal(pk.Key, oldKey) {
		t.Fatalf("fallback handshake must replace existing key; err=%v", err)
	}
}
