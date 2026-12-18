package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mvanhorn/agentcookie/internal/chrome"
	"github.com/mvanhorn/agentcookie/internal/config"
	"github.com/mvanhorn/agentcookie/internal/keystore"
	"github.com/mvanhorn/agentcookie/internal/launchd"
	"github.com/mvanhorn/agentcookie/internal/sinkpush"
	"github.com/mvanhorn/agentcookie/internal/state"
)

// TestCheckBinarySignature covers the three branches the binary
// identity check can produce: Developer-ID signed (OK), ad-hoc local
// build (WARN), and a no-codesign environment (also WARN, never FAIL).
func TestCheckBinarySignature(t *testing.T) {
	cases := []struct {
		name     string
		output   string
		err      error
		wantSev  Severity
		wantSubs string
	}{
		{
			name: "developer id signed",
			output: `Executable=/usr/local/bin/agentcookie
designated => identifier "com.mvanhorn.agentcookie" and anchor apple generic and certificate leaf[subject.OU] = "NM8VT393AR"`,
			wantSev:  SeverityOK,
			wantSubs: "NM8VT393AR",
		},
		{
			name:     "ad-hoc signed",
			output:   `Executable=/usr/local/bin/agentcookie\ndesignated => anchor apple generic and certificate leaf[subject.OU] = "OTHER"`,
			wantSev:  SeverityWarn,
			wantSubs: "ad-hoc",
		},
		{
			name:     "codesign missing",
			output:   "",
			err:      errors.New("codesign not found"),
			wantSev:  SeverityWarn,
			wantSubs: "codesign",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := checkBinarySignatureWith(func() (string, error) { return tc.output, tc.err })
			if c.Severity != tc.wantSev {
				t.Errorf("severity: got %q, want %q (detail=%q)", c.Severity, tc.wantSev, c.Detail)
			}
			if tc.wantSubs != "" && !strings.Contains(c.Detail, tc.wantSubs) {
				t.Errorf("detail missing %q: %q", tc.wantSubs, c.Detail)
			}
		})
	}
}

// TestCheckTailscale validates the two outcomes RequireTailnetIP can
// produce as far as doctor cares: an IP (OK) or any error (FAIL with
// a remediation).
func TestCheckTailscale(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		c := checkTailscaleWith(func() (string, error) { return "100.80.229.80", nil })
		if c.Severity != SeverityOK {
			t.Fatalf("got %q, want OK; detail=%q", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "100.80.229.80") {
			t.Errorf("detail missing IP: %q", c.Detail)
		}
	})
	t.Run("daemon down", func(t *testing.T) {
		c := checkTailscaleWith(func() (string, error) { return "", errors.New("daemon down") })
		if c.Severity != SeverityFail {
			t.Fatalf("got %q, want FAIL", c.Severity)
		}
		if !strings.Contains(c.Remediation, "tailscale up") {
			t.Errorf("remediation missing `tailscale up`: %q", c.Remediation)
		}
	})
}

// TestCheckConfig covers the three branches: neither file (FAIL),
// sink-only (OK), source-only (OK).
func TestCheckConfig(t *testing.T) {
	t.Run("neither file", func(t *testing.T) {
		dir := t.TempDir()
		c := checkConfig(dir)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q, want FAIL", c.Severity)
		}
		if !strings.Contains(c.Remediation, "wizard install") {
			t.Errorf("remediation missing wizard install: %q", c.Remediation)
		}
	})
	t.Run("sink only", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "sink.yaml"), `listen:
  addr: 100.80.229.80:9999
peer:
  hostname: macbook-pro
`)
		c := checkConfig(dir)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
	})
	t.Run("source only", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "source.yaml"), `sink:
  url: https://100.80.229.80:9999
peer:
  hostname: mac-mini
`)
		c := checkConfig(dir)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
	})
}

func TestCheckCookiePolicy(t *testing.T) {
	t.Run("missing blocklist is sync all", func(t *testing.T) {
		c := checkCookiePolicy(t.TempDir())
		if c.Severity != SeverityInfo {
			t.Fatalf("got %q, want INFO", c.Severity)
		}
		if !strings.Contains(c.Detail, "sync-all") {
			t.Errorf("detail should report sync-all, got %q", c.Detail)
		}
	})
	t.Run("allowlist with patterns", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "blocklist.yaml"), `version: 1
policy: allowlist
domains:
  - pattern: "example.com"
`)
		c := checkCookiePolicy(dir)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "allowlist") {
			t.Errorf("detail should report allowlist, got %q", c.Detail)
		}
	})
	t.Run("empty allowlist warns", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "blocklist.yaml"), `version: 1
policy: allowlist
domains: []
`)
		c := checkCookiePolicy(dir)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
		if !strings.Contains(c.Detail, "0 patterns") {
			t.Errorf("detail should report empty allowlist, got %q", c.Detail)
		}
	})
	t.Run("malformed policy fails", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "blocklist.yaml"), `version: 1
policy: denylist
domains: []
`)
		c := checkCookiePolicy(dir)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q, want FAIL", c.Severity)
		}
		if !strings.Contains(c.Detail, "policy") {
			t.Errorf("detail should report policy failure, got %q", c.Detail)
		}
	})
}

// TestCheckKeystore covers paired-key presence + mode 0600 enforcement.
func TestCheckKeystore(t *testing.T) {
	t.Run("key present mode 0600", func(t *testing.T) {
		dir := t.TempDir()
		writeKey(t, dir, "macbook-pro", 0o600)
		c := checkKeystore(dir, []string{"macbook-pro"})
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("key missing", func(t *testing.T) {
		dir := t.TempDir()
		c := checkKeystore(dir, []string{"macbook-pro"})
		if c.Severity != SeverityFail {
			t.Fatalf("got %q", c.Severity)
		}
		if !strings.Contains(c.Remediation, "agentcookie pair") {
			t.Errorf("remediation missing `agentcookie pair`: %q", c.Remediation)
		}
	})
	t.Run("key wrong mode", func(t *testing.T) {
		dir := t.TempDir()
		writeKey(t, dir, "macbook-pro", 0o644)
		c := checkKeystore(dir, []string{"macbook-pro"})
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("no peers (skipped)", func(t *testing.T) {
		dir := t.TempDir()
		c := checkKeystore(dir, nil)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want skipped", c.Severity)
		}
	})
}

// TestCheckSinkListener: if we can bind the address ourselves, the
// sink is NOT listening; FAIL. If bind fails because the port is in
// use, the sink (or something) is listening; OK.
func TestCheckSinkListener(t *testing.T) {
	t.Run("port in use means sink is up", func(t *testing.T) {
		// Bind a port locally so the doctor's competing-bind probe
		// fails -- which is exactly the "sink already listening" path.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		c := checkSinkListener(ln.Addr().String())
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
	})
	t.Run("port free means sink is down", func(t *testing.T) {
		// Pick a free port by binding+immediately-closing.
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := ln.Addr().String()
		ln.Close()
		c := checkSinkListener(addr)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Remediation, "launchctl") {
			t.Errorf("remediation missing launchctl: %q", c.Remediation)
		}
	})
}

// TestCheckSinkState covers the three age branches: fresh (OK),
// stale (WARN), missing (FAIL).
func TestCheckSinkState(t *testing.T) {
	t.Run("fresh reports mode", func(t *testing.T) {
		// v0.12.0-beta.3: the detail line surfaces LastWriteMode so a
		// friend reading `doctor` sees whether they're in legacy or
		// headless mode at a glance.
		st := &state.SinkState{
			LastWrite:     time.Now().Add(-5 * time.Minute),
			LastWriteMode: "sidecar+adapter",
		}
		c := checkSinkStateFrom(st, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "mode=sidecar+adapter") {
			t.Errorf("detail should report mode=sidecar+adapter, got %q", c.Detail)
		}
	})
	t.Run("fresh missing mode falls back to unknown", func(t *testing.T) {
		st := &state.SinkState{LastWrite: time.Now().Add(-5 * time.Minute)}
		c := checkSinkStateFrom(st, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "mode=unknown") {
			t.Errorf("missing LastWriteMode should fall back to mode=unknown, got %q", c.Detail)
		}
	})
	t.Run("stale (>24h)", func(t *testing.T) {
		st := &state.SinkState{LastWrite: time.Now().Add(-26 * time.Hour)}
		c := checkSinkStateFrom(st, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
	})
	t.Run("missing", func(t *testing.T) {
		c := checkSinkStateFrom(nil, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
}

// TestCheckSourceState covers fresh+clean (OK), stale (WARN),
// failures>0 (WARN), missing (FAIL).
func TestCheckSourceState(t *testing.T) {
	t.Run("fresh and clean", func(t *testing.T) {
		st := &state.SourceState{LastPush: time.Now().Add(-5 * time.Minute)}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("stale", func(t *testing.T) {
		st := &state.SourceState{LastPush: time.Now().Add(-26 * time.Hour)}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q", c.Severity)
		}
	})
	t.Run("has failures", func(t *testing.T) {
		st := &state.SourceState{LastPush: time.Now(), TotalFailures: 3}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("missing", func(t *testing.T) {
		c := checkSourceStateFrom(nil, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q", c.Severity)
		}
	})
	t.Run("per-sink failure names the failing sink", func(t *testing.T) {
		st := &state.SourceState{
			LastPush:      time.Now(),
			TotalFailures: 1,
			Sinks: []state.SinkPushState{
				{Peer: "alpha", URL: "http://a.test/sync", TotalPushes: 4},
				{Peer: "bravo", URL: "http://b.test/sync", TotalFailures: 1, LastError: "connection refused"},
			},
		}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q", c.Severity)
		}
		if !strings.Contains(c.Detail, "bravo") {
			t.Errorf("detail should name the failing sink, got %q", c.Detail)
		}
	})
	t.Run("carried-over per-sink failure warns with zero run totals", func(t *testing.T) {
		st := &state.SourceState{
			LastPush:    time.Now(),
			TotalPushes: 1,
			Sinks: []state.SinkPushState{
				{Peer: "alpha", URL: "http://a.test/sync", TotalPushes: 1},
				{Peer: "bravo", URL: "http://b.test/sync", TotalFailures: 2, ConsecutiveFailures: 2, LastError: "connection refused", BackoffUntil: time.Now().Add(time.Minute)},
			},
		}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "bravo") || strings.Contains(c.Detail, "total failures") {
			t.Errorf("detail should name the failing sink without a zero total, got %q", c.Detail)
		}
	})
	t.Run("healthy multi-sink notes sink count", func(t *testing.T) {
		st := &state.SourceState{
			LastPush: time.Now(),
			Sinks: []state.SinkPushState{
				{Peer: "alpha", URL: "http://a.test/sync", TotalPushes: 4},
				{Peer: "bravo", URL: "http://b.test/sync", TotalPushes: 4},
			},
		}
		c := checkSourceStateFrom(st, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "2 sinks") {
			t.Errorf("detail should note the sink count, got %q", c.Detail)
		}
	})
}

func TestCheckDBSC(t *testing.T) {
	t.Run("no state is OK", func(t *testing.T) {
		c := checkDBSCFrom(nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("zero suspects is OK", func(t *testing.T) {
		c := checkDBSCFrom(&state.SourceState{LastPush: time.Now()})
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
	t.Run("suspects warn with remediation", func(t *testing.T) {
		st := &state.SourceState{
			LastDBSCWarned: 2,
			LastDBSCSample: []string{"cookie \"SID\" on known DBSC host \".google.com\""},
		}
		c := checkDBSCFrom(st)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if c.Remediation == "" {
			t.Fatalf("expected remediation guidance")
		}
	})
}

func TestCheckSecretsBus(t *testing.T) {
	t.Run("skipped", func(t *testing.T) {
		c := checkSecretsBusFrom(&state.SourceState{LastPush: time.Now(), LastSecretsSkipped: true})
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if c.Detail != "skipped (--skip-secrets or AGENTCOOKIE_SKIP_SECRETS)" {
			t.Fatalf("detail = %q", c.Detail)
		}
	})
	t.Run("shipping", func(t *testing.T) {
		c := checkSecretsBusFrom(&state.SourceState{LastPush: time.Now(), LastSecretsCLIs: 3})
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
		if c.Detail != "shipping 3 cli(s)" {
			t.Fatalf("detail = %q", c.Detail)
		}
	})
	t.Run("no state is OK", func(t *testing.T) {
		if c := checkSecretsBusFrom(nil); c.Severity != SeverityOK {
			t.Fatalf("got %q (%q)", c.Severity, c.Detail)
		}
	})
}

// TestCheckSealing emits an informational OK either way.
func TestCheckSealing(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		c := checkSealingWith(func() bool { return true })
		if c.Severity != SeverityOK {
			t.Fatalf("got %q", c.Severity)
		}
		if !strings.Contains(c.Detail, "enabled") {
			t.Errorf("detail: %q", c.Detail)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		c := checkSealingWith(func() bool { return false })
		if c.Severity != SeverityOK {
			t.Fatalf("got %q", c.Severity)
		}
		if !strings.Contains(c.Detail, "disabled") {
			t.Errorf("detail: %q", c.Detail)
		}
	})
}

// TestCheckCDPInjector covers the v0.12.0-beta.3 CDP-injection check.
// cdp.enabled=false reports SKIPPED. cdp.enabled=true with a valid
func TestCheckCmuxDelivery(t *testing.T) {
	okProbe := func(string) (string, error) { return "allowAll", nil }
	cmuxOnlyProbe := func(string) (string, error) { return "cmuxOnly", nil }
	errProbe := func(string) (string, error) { return "", errors.New("broken pipe") }

	t.Run("disabled is skipped", func(t *testing.T) {
		cfg := &config.SinkConfig{Cmux: config.CmuxRef{Enabled: false}}
		c := checkCmuxDeliveryWith(cfg.Cmux, "cmux delivery", okProbe)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("enabled but cmux binary missing warns", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-cmux")
		cfg := &config.SinkConfig{Cmux: config.CmuxRef{Enabled: true, CmuxPath: missing}}
		c := checkCmuxDeliveryWith(cfg.Cmux, "cmux delivery", okProbe)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "not found") {
			t.Errorf("detail: %q", c.Detail)
		}
	})

	t.Run("cmuxOnly mode warns with restart remediation", func(t *testing.T) {
		bin := writeExecutable(t)
		cfg := &config.SinkConfig{Cmux: config.CmuxRef{Enabled: true, CmuxPath: bin}}
		c := checkCmuxDeliveryWith(cfg.Cmux, "cmux delivery", cmuxOnlyProbe)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
		if !strings.Contains(c.Detail, "cmuxOnly") {
			t.Errorf("detail should name cmuxOnly: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "socketControlMode") || !strings.Contains(c.Remediation, "restart") {
			t.Errorf("remediation should mention socketControlMode + restart: %q", c.Remediation)
		}
	})

	t.Run("unreachable socket warns", func(t *testing.T) {
		bin := writeExecutable(t)
		cfg := &config.SinkConfig{Cmux: config.CmuxRef{Enabled: true, CmuxPath: bin}}
		c := checkCmuxDeliveryWith(cfg.Cmux, "cmux delivery", errProbe)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
	})

	t.Run("reachable non-cmuxOnly mode is OK", func(t *testing.T) {
		bin := writeExecutable(t)
		cfg := &config.SinkConfig{Cmux: config.CmuxRef{Enabled: true, CmuxPath: bin}}
		c := checkCmuxDeliveryWith(cfg.Cmux, "cmux delivery", okProbe)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "allowAll") {
			t.Errorf("detail should report the mode: %q", c.Detail)
		}
	})
}

func writeExecutable(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cmux")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// profile dir reports OK when Chrome is found. cdp.enabled=true with
// no profile dir reports WARN.
func TestCheckCDPInjector(t *testing.T) {
	t.Run("disabled is skipped", func(t *testing.T) {
		cfg := &config.SinkConfig{CDP: config.CDPRef{Enabled: false}}
		c := checkCDPInjector(cfg)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})
	t.Run("missing profile_dir warns", func(t *testing.T) {
		tmp := t.TempDir()
		missing := filepath.Join(tmp, "no-such-dir")
		cfg := &config.SinkConfig{CDP: config.CDPRef{Enabled: true, ProfileDir: missing}}
		c := checkCDPInjector(cfg)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "profile_dir does not exist") {
			t.Errorf("detail: %q", c.Detail)
		}
	})
	t.Run("present profile_dir reports OK or chrome WARN", func(t *testing.T) {
		// We exercise the path-exists code branch. Whether Chrome is
		// found on the test runner is environment-dependent (CI without
		// Chrome installed will get WARN with a chrome-not-found
		// remediation). Both severities are valid for this test; what
		// we're asserting is that we don't FAIL out.
		tmp := t.TempDir()
		cfg := &config.SinkConfig{CDP: config.CDPRef{Enabled: true, ProfileDir: tmp}}
		c := checkCDPInjector(cfg)
		if c.Severity != SeverityOK && c.Severity != SeverityWarn {
			t.Fatalf("got %q, want OK or WARN", c.Severity)
		}
	})
}

// TestCheckCookieDelivery covers the universal-cookie-delivery check's
// branches (U4): source-only skip, universal OK, degraded INFO, genuinely-
// ungranted partial WARN, locked-SSH false-negative INFO, and the
// duplicate-item race WARN. Uses injected probe + item counter so the test
// never touches the host Keychain.
func TestCheckCookieDelivery(t *testing.T) {
	okProbe := func() (int, error) { return 24, nil }
	ungrantedProbe := func() (int, error) { return 0, errors.New("not readable by this process") }
	lockedProbe := func() (int, error) {
		return 0, errors.New("keybase keychain GetGenericPassword: User interaction is not allowed. (-25308)")
	}
	oneItem := func() (int, error) { return 1, nil }
	twoItems := func() (int, error) { return 2, nil }

	t.Run("source-only skipped", func(t *testing.T) {
		c := checkCookieDeliveryWith(nil, okProbe, oneItem)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("universal OK when profile written, key readable, one item", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: false, Delivery: "universal"}
		c := checkCookieDeliveryWith(cfg, okProbe, oneItem)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "universal") {
			t.Errorf("detail should mention universal: %q", c.Detail)
		}
	})

	t.Run("universal OK without delivery marker still reads probe as truth", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: false} // Delivery unset
		c := checkCookieDeliveryWith(cfg, okProbe, oneItem)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "any unmodified cookie CLI works here") {
			t.Errorf("detail: %q", c.Detail)
		}
	})

	t.Run("degraded is INFO and names the one-password grant, not --any-app", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: true, Delivery: "degraded"}
		c := checkCookieDeliveryWith(cfg, okProbe, oneItem)
		if c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "degraded") {
			t.Errorf("detail should mention degraded: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "set-keychain-access") {
			t.Errorf("remediation missing set-keychain-access: %q", c.Remediation)
		}
		if strings.Contains(c.Remediation, "--any-app") {
			t.Errorf("remediation must not advise the obsolete --any-app: %q", c.Remediation)
		}
	})

	t.Run("genuinely ungranted (not locked, one item) warns partial with one-password fix", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: false, Delivery: "universal"}
		c := checkCookieDeliveryWith(cfg, ungrantedProbe, oneItem)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "partial") {
			t.Errorf("detail should mention partial: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "set-keychain-access") || strings.Contains(c.Remediation, "--any-app") {
			t.Errorf("remediation should be the one-password grant, not --any-app: %q", c.Remediation)
		}
	})

	t.Run("locked SSH keychain is an INFO false-negative, no destructive fix", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: false, Delivery: "universal"}
		c := checkCookieDeliveryWith(cfg, lockedProbe, oneItem)
		if c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO (locked-SSH is not a failure)", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "locked") {
			t.Errorf("detail should explain the locked keychain: %q", c.Detail)
		}
		if strings.Contains(c.Remediation, "--any-app") {
			t.Errorf("locked-SSH must not advise --any-app: %q", c.Remediation)
		}
	})

	t.Run("duplicate-item race warns regardless of probe", func(t *testing.T) {
		cfg := &config.SinkConfig{SkipChromeSQLite: false, Delivery: "universal"}
		// Even with a readable probe, >1 item is the race signature and wins.
		c := checkCookieDeliveryWith(cfg, okProbe, twoItems)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "race") || !strings.Contains(c.Detail, "2") {
			t.Errorf("detail should name the race and item count: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "converge") {
			t.Errorf("remediation should mention converge: %q", c.Remediation)
		}
	})
}

func TestCheckSourceAdapter(t *testing.T) {
	exists := func(string) error { return nil }
	password := func(chrome.Browser) (string, error) { return "safe-storage-password", nil }
	decryptOK := func(string, []byte) error { return nil }

	t.Run("sink-only skipped", func(t *testing.T) {
		c := checkSourceAdapter(nil, exists, password, decryptOK, nil)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("ok reports adapter", func(t *testing.T) {
		cfg := &config.SourceConfig{
			Chrome:  config.ChromeRef{DBPath: "/tmp/Cookies"},
			Browser: config.BrowserRef{Name: "atlas"},
		}
		c := checkSourceAdapter(cfg, exists, password, decryptOK, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "adapter: atlas") {
			t.Errorf("detail should name atlas adapter: %q", c.Detail)
		}
	})

	t.Run("missing cookies path fails loud", func(t *testing.T) {
		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: "/tmp/missing"}}
		c := checkSourceAdapter(cfg, func(string) error { return os.ErrNotExist }, password, decryptOK, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "cookies SQLite missing") {
			t.Errorf("detail: %q", c.Detail)
		}
	})

	t.Run("keychain unreadable fails loud", func(t *testing.T) {
		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: "/tmp/Cookies"}}
		c := checkSourceAdapter(cfg, exists, func(chrome.Browser) (string, error) {
			return "", errors.New("not allowed")
		}, decryptOK, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "Safe Storage keychain entry unreadable") {
			t.Errorf("detail: %q", c.Detail)
		}
	})

	t.Run("decrypt failure uses requested unsupported shape", func(t *testing.T) {
		cfg := &config.SourceConfig{
			Chrome:  config.ChromeRef{DBPath: "/tmp/Cookies"},
			Browser: config.BrowserRef{Name: "atlas"},
		}
		c := checkSourceAdapter(cfg, exists, password, func(string, []byte) error {
			return errors.New("bad prefix")
		}, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if c.Detail != "adapter: atlas - decryption: unsupported on this build" {
			t.Errorf("detail: got %q", c.Detail)
		}
	})

	t.Run("no encrypted cookies warns", func(t *testing.T) {
		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: "/tmp/Cookies"}}
		c := checkSourceAdapter(cfg, exists, password, func(string, []byte) error {
			return errSourceAdapterNoEncryptedCookies
		}, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "no encrypted cookies") {
			t.Errorf("detail: %q", c.Detail)
		}
	})

	t.Run("unknown browser lists supported names", func(t *testing.T) {
		cfg := &config.SourceConfig{
			Chrome:  config.ChromeRef{DBPath: "/tmp/Cookies"},
			Browser: config.BrowserRef{Name: "vivaldi"},
		}
		c := checkSourceAdapter(cfg, exists, password, decryptOK, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "supported:") || !strings.Contains(c.Detail, "chrome") {
			t.Errorf("detail should list supported names: %q", c.Detail)
		}
	})
}

// TestHostMatchesAnyAdapter covers the substring fallback used by the
// adapter coverage check.
func TestHostMatchesAnyAdapter(t *testing.T) {
	adapters := []sinkpush.Adapter{&stubAdapter{patterns: []string{"%instacart.com", "%airbnb.com"}}}
	if !hostMatchesAnyAdapter(".instacart.com", adapters) {
		t.Errorf("expected match for .instacart.com")
	}
	if hostMatchesAnyAdapter(".example.com", adapters) {
		t.Errorf("did not expect match for .example.com")
	}
	// Look-alike hosts must not count as covered. The old substring
	// approximation matched these.
	domainAdapters := []sinkpush.Adapter{&stubAdapter{patterns: sinkpush.DomainHostPatterns("ebay.com")}}
	for _, h := range []string{"ebay.com", ".ebay.com", "www.ebay.com"} {
		if !hostMatchesAnyAdapter(h, domainAdapters) {
			t.Errorf("expected match for %s", h)
		}
	}
	for _, h := range []string{"webay.com", "ebay.evil.com", "ebay.com.attacker.net"} {
		if hostMatchesAnyAdapter(h, domainAdapters) {
			t.Errorf("did not expect match for look-alike %s", h)
		}
	}
	// Empty pattern shouldn't crash; treated as non-matching.
	emptyAdapter := []sinkpush.Adapter{&stubAdapter{patterns: []string{"%"}}}
	if hostMatchesAnyAdapter("anything", emptyAdapter) {
		t.Errorf("bare %% pattern should not match (the stripped form is empty)")
	}
}

type stubAdapter struct {
	patterns []string
}

func (s *stubAdapter) Name() string                 { return "stub" }
func (s *stubAdapter) CLIBinary() string            { return "/usr/local/bin/stub-pp-cli" }
func (s *stubAdapter) IsInstalled() bool            { return true }
func (s *stubAdapter) CookieHostPatterns() []string { return s.patterns }
func (s *stubAdapter) Push(_ []chrome.Cookie) error { return nil }

// TestRunDoctorJSONEnvelope confirms --json emits a stable envelope
// with all eight checks present (skipped for the wrong role).
func TestRunDoctorJSONEnvelope(t *testing.T) {
	dir := t.TempDir()
	// Set up a source-only install: source.yaml, paired key, and
	// a source-state.json under home/.agentcookie/.
	writeFile(t, filepath.Join(dir, "source.yaml"), `sink:
  url: https://100.80.229.80:9999
peer:
  hostname: mac-mini
`)
	writeKey(t, dir, "mac-mini", 0o600)

	report := buildReport(doctorDeps{
		ConfigDir: dir,
		BinarySignature: func() (string, error) {
			return "designated => anchor apple generic and certificate leaf[subject.OU] = \"NM8VT393AR\"", nil
		},
		TailscaleIP: func() (string, error) { return "100.80.229.80", nil },
		LoadSourceState: func() (*state.SourceState, error) {
			return &state.SourceState{LastPush: time.Now().Add(-30 * time.Second)}, nil
		},
		LoadSinkState:              func() (*state.SinkState, error) { return nil, nil },
		MasterKeyExists:            func() bool { return false },
		SourceAdapterCookiesExists: func(string) error { return nil },
		SourceAdapterPassword:      func(chrome.Browser) (string, error) { return "safe-storage-password", nil },
		SourceAdapterDecrypt:       func(string, []byte) error { return nil },
		// Stub so the envelope test never opens a live cmux browser surface.
		CmuxSessionHealth: func(config.CmuxRef) Check {
			return Check{Name: "cmux session health", Severity: SeveritySkipped, Detail: "stub"}
		},
	})

	// v0.12.0-beta.3 added two checks: Adapter coverage + CDP injector.
	// v0.13 added the Secrets bus check. DBSC resilience added the DBSC
	// check (source role only; present here since this fixture is source).
	// The consumption bridge added the Secret coverage + Binary install checks.
	// Universal cookie delivery added the Cookie delivery check. Source browser
	// adapters added the Source adapter check. The cmux delivery surface added
	// the cmux delivery check. Browser-bound-session honesty added the cmux
	// session health check (source role only; present here since this fixture
	// is source). Linux sink polish added Live CDP endpoint + Daemon binary
	// path checks. Chrome extra profile discovery added the Chrome stores check.
	// --skip-secrets added the Secrets push check (source role only).
	if got := len(report.Checks); got != 24 {
		t.Fatalf("got %d checks, want 24", got)
	}

	// Serialize the envelope and confirm it round-trips.
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back DoctorReport
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ExitCode != report.ExitCode {
		t.Errorf("exit code round-trip drifted: %d vs %d", back.ExitCode, report.ExitCode)
	}

	// Sink-only checks should be Skipped on a source-only install.
	want := map[string]Severity{
		"Sink listener":   SeveritySkipped,
		"Sink state":      SeveritySkipped,
		"Sealing":         SeveritySkipped,
		"Cookie delivery": SeveritySkipped,
		"Source adapter":  SeverityOK,
	}
	for _, c := range report.Checks {
		if w, ok := want[c.Name]; ok && c.Severity != w {
			t.Errorf("%s: got %q, want %q", c.Name, c.Severity, w)
		}
	}
}

// TestRunDoctorExitCodes confirms exit_code maps to FAIL presence.
func TestRunDoctorExitCodes(t *testing.T) {
	dir := t.TempDir()
	// All-fail-ish: no config at all.
	report := buildReport(doctorDeps{
		ConfigDir:       dir,
		BinarySignature: func() (string, error) { return "", errors.New("missing") },
		TailscaleIP:     func() (string, error) { return "", errors.New("daemon down") },
		LoadSourceState: func() (*state.SourceState, error) { return nil, nil },
		LoadSinkState:   func() (*state.SinkState, error) { return nil, nil },
		MasterKeyExists: func() bool { return false },
	})
	if report.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code when checks FAIL; got 0")
	}
}

// --- helpers ---

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeKey(t *testing.T, configDir, peer string, mode os.FileMode) {
	t.Helper()
	dir := keystore.Dir(configDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, peer+".json")
	if err := os.WriteFile(path, []byte(`{"peer":"`+peer+`","key":"AAAA"}`), mode); err != nil {
		t.Fatal(err)
	}
	// os.WriteFile may not set the requested mode if the file exists with
	// a different one; chmod explicitly.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestCheckCmuxLocalLoop(t *testing.T) {
	agentUp := func(launchd.Spec) bool { return true }
	agentDown := func(launchd.Spec) bool { return false }
	okProbe := func(string) (string, error) { return "allowAll", nil }
	cmuxOnlyProbe := func(string) (string, error) { return "cmuxOnly", nil }

	t.Run("agent down + cmux absent = skipped (not set up)", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: filepath.Join(t.TempDir(), "no-cmux")}
		c := checkCmuxLocalLoopWith(cfg, agentDown, okProbe)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("agent down + cmux present = warn run enable", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxLocalLoopWith(cfg, agentDown, okProbe)
		if c.Severity != SeverityWarn || !strings.Contains(c.Remediation, "enable") {
			t.Fatalf("got %q / %q, want WARN + enable hint", c.Severity, c.Remediation)
		}
	})

	t.Run("agent up + still cmuxOnly = warn restart", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxLocalLoopWith(cfg, agentUp, cmuxOnlyProbe)
		if c.Severity != SeverityWarn || !strings.Contains(c.Remediation, "RESTART") {
			t.Fatalf("got %q / %q, want WARN + restart hint", c.Severity, c.Remediation)
		}
	})

	t.Run("agent up + allowAll = OK live", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxLocalLoopWith(cfg, agentUp, okProbe)
		if c.Severity != SeverityOK || !strings.Contains(c.Detail, "loop active") {
			t.Fatalf("got %q / %q, want OK + loop active", c.Severity, c.Detail)
		}
	})
}

func TestCheckCmuxSessionHealth(t *testing.T) {
	okProbe := func(string) (string, error) { return "allowAll", nil }
	downProbe := func(string) (string, error) { return "", errors.New("connection refused") }
	authedVerify := func([]sinkpush.VerifySpec) []sinkpush.VerifyResult {
		return []sinkpush.VerifyResult{{Host: "github.com", State: sinkpush.AuthYes}}
	}
	notAuthedVerify := func([]sinkpush.VerifySpec) []sinkpush.VerifyResult {
		return []sinkpush.VerifyResult{{Host: "github.com", State: sinkpush.AuthNo, Detail: "bound"}}
	}
	unknownVerify := func([]sinkpush.VerifySpec) []sinkpush.VerifyResult {
		return []sinkpush.VerifyResult{{Host: "github.com", State: sinkpush.AuthUnknown, Detail: "timeout"}}
	}
	mustNotVerify := func([]sinkpush.VerifySpec) []sinkpush.VerifyResult {
		t.Helper()
		t.Fatal("verify should not run when cmux is absent or unreachable")
		return nil
	}

	t.Run("cmux absent = skipped, no probe", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: filepath.Join(t.TempDir(), "no-cmux")}
		c := checkCmuxSessionHealthWith(cfg, func(string) (string, error) {
			t.Fatal("probe should not run when cmux is absent")
			return "", nil
		}, mustNotVerify)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("cmux not running = skipped, no verify", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxSessionHealthWith(cfg, downProbe, mustNotVerify)
		if c.Severity != SeveritySkipped || !strings.Contains(c.Detail, "not running") {
			t.Fatalf("got %q / %q, want SKIPPED + not running", c.Severity, c.Detail)
		}
	})

	t.Run("authenticated = OK", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxSessionHealthWith(cfg, okProbe, authedVerify)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q / %q, want OK", c.Severity, c.Detail)
		}
	})

	t.Run("not authenticated = WARN with native-login fix", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxSessionHealthWith(cfg, okProbe, notAuthedVerify)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
		if !strings.Contains(c.Detail, "github.com") || !strings.Contains(c.Remediation, "log in") {
			t.Fatalf("WARN must name the host and the native-login fix, got %q / %q", c.Detail, c.Remediation)
		}
	})

	t.Run("inconclusive probe = skipped, never FAIL", func(t *testing.T) {
		cfg := config.CmuxRef{CmuxPath: writeExecutable(t)}
		c := checkCmuxSessionHealthWith(cfg, okProbe, unknownVerify)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED (a flaky probe must never FAIL doctor)", c.Severity)
		}
	})
}

func TestCheckCmuxLocalLoop_ConfigEnabledButAgentDown(t *testing.T) {
	// Greptile: cmux.enabled in config but the launch agent is not running
	// means the loop is not actually syncing -> WARN, not OK.
	agentDown := func(launchd.Spec) bool { return false }
	okProbe := func(string) (string, error) { return "allowAll", nil }
	cfg := config.CmuxRef{Enabled: true, CmuxPath: writeExecutable(t)}
	c := checkCmuxLocalLoopWith(cfg, agentDown, okProbe)
	if c.Severity != SeverityWarn {
		t.Fatalf("config-enabled + agent down should WARN, got %q (%q)", c.Severity, c.Detail)
	}
	if !strings.Contains(c.Remediation, "enable") {
		t.Errorf("remediation should point at enable: %q", c.Remediation)
	}
}

// TestCheckLiveCDPEndpoint covers the Linux sink's live CDP endpoint check.
func TestCheckLiveCDPEndpoint(t *testing.T) {
	okProbe := func(string) error { return nil }
	errProbe := func(string) error { return errors.New("connection refused") }

	t.Run("disabled is skipped", func(t *testing.T) {
		cfg := &config.SinkConfig{LiveCDP: config.LiveCDPRef{Enabled: false}}
		c := checkLiveCDPEndpointWith(cfg, okProbe)
		if c.Severity != SeveritySkipped {
			t.Fatalf("got %q, want SKIPPED", c.Severity)
		}
	})

	t.Run("enabled and reachable is OK", func(t *testing.T) {
		cfg := &config.SinkConfig{LiveCDP: config.LiveCDPRef{Enabled: true, Endpoint: "http://127.0.0.1:9223"}}
		c := checkLiveCDPEndpointWith(cfg, okProbe)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "9223") {
			t.Errorf("detail should mention the endpoint: %q", c.Detail)
		}
	})

	t.Run("unreachable with no alternatives is FAIL", func(t *testing.T) {
		cfg := &config.SinkConfig{LiveCDP: config.LiveCDPRef{Enabled: true, Endpoint: "http://127.0.0.1:9999"}}
		c := checkLiveCDPEndpointWith(cfg, errProbe)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Remediation, "--remote-debugging-port") {
			t.Errorf("remediation should mention --remote-debugging-port: %q", c.Remediation)
		}
	})

	t.Run("unreachable but alternative found is WARN", func(t *testing.T) {
		calls := make(map[string]bool)
		probe := func(ep string) error {
			calls[ep] = true
			if ep == "http://127.0.0.1:9228" {
				return nil
			}
			return errors.New("connection refused")
		}
		cfg := &config.SinkConfig{LiveCDP: config.LiveCDPRef{Enabled: true, Endpoint: "http://127.0.0.1:9999"}}
		c := checkLiveCDPEndpointWith(cfg, probe)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "found Chrome at") {
			t.Errorf("detail should mention found Chrome: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "9228") {
			t.Errorf("remediation should suggest the reachable port: %q", c.Remediation)
		}
	})

	t.Run("default endpoint used when empty", func(t *testing.T) {
		var probed string
		probe := func(ep string) error {
			probed = ep
			return nil
		}
		cfg := &config.SinkConfig{LiveCDP: config.LiveCDPRef{Enabled: true}}
		c := checkLiveCDPEndpointWith(cfg, probe)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q, want OK", c.Severity)
		}
		if probed != "http://127.0.0.1:9223" {
			t.Errorf("expected default endpoint 9223, got %q", probed)
		}
	})
}

// TestCheckDaemonBinaryPath covers the daemon binary path mismatch check.
func TestCheckDaemonBinaryPath(t *testing.T) {
	t.Run("no configs is OK", func(t *testing.T) {
		c, _ := checkDaemonBinaryPath(nil, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q, want OK", c.Severity)
		}
	})

	t.Run("no plist files is OK (Linux or fresh install)", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srcCfg := &config.SourceConfig{}
		sinkCfg := &config.SinkConfig{}
		c, _ := checkDaemonBinaryPath(srcCfg, sinkCfg)
		// On Linux, this will be OK because we skip LaunchAgent checks.
		// On macOS without plist files, it's also OK because extractLaunchAgentBinaryPath
		// returns empty string when the file doesn't exist.
		if c.Severity != SeverityOK {
			t.Fatalf("got %q, want OK (no plist files)", c.Severity)
		}
	})
}

// TestCheckChromeStores_SkipChromeSQLiteListsWithoutReading covers #137 for
// doctor: under skip_chrome_sqlite the Chrome stores check still lists the
// discovered stores, reports INFO, and never reads Chrome Safe Storage.
func TestCheckChromeStores_SkipChromeSQLiteListsWithoutReading(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	seedExtraChromeProfile(t, home, []chrome.Cookie{
		{HostKey: ".example.com", Name: "extra", Value: "v", Path: "/"},
	})
	stub := stubChromeDecryptKey(t, func(int) ([]byte, error) { return safeStorageTestKey, nil })

	c := checkChromeStores(&config.SinkConfig{SkipChromeSQLite: true})
	if n := stub.count(); n != 0 {
		t.Errorf("Chrome Safe Storage read %d time(s) under skip_chrome_sqlite; want 0", n)
	}
	if c.Severity != SeverityInfo {
		t.Errorf("severity = %q, want INFO (detail %q)", c.Severity, c.Detail)
	}
	if !strings.Contains(c.Detail, "chrome/chrome-profile") || !strings.Contains(c.Detail, "skip_chrome_sqlite") {
		t.Errorf("detail should list the store and name skip_chrome_sqlite; got %q", c.Detail)
	}
}

func TestCheckSourceAdapterGecko(t *testing.T) {
	// Either step running turns the check into a failure the cases catch.
	noKeychain := func(chrome.Browser) (string, error) {
		return "", errors.New("a Gecko source must not read the Keychain")
	}
	noDecrypt := func(string, []byte) error {
		return errors.New("a Gecko source has nothing to decrypt")
	}

	t.Run("resolved profile reports a cookie count", func(t *testing.T) {
		home := t.TempDir()
		path := writeGeckoProfile(t, home, "zen", []geckoTestCookie{
			{".example.com", "a", "1", futureMS()},
			{".example.org", "b", "2", futureMS()},
		})
		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: path}, Browser: config.BrowserRef{Name: "zen"}}
		c := checkSourceAdapter(cfg, nil, noKeychain, noDecrypt, nil)
		if c.Severity != SeverityOK {
			t.Fatalf("got %q (%q), want OK", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "adapter: zen") || !strings.Contains(c.Detail, "2 cookies") {
			t.Errorf("detail should name zen and the count: %q", c.Detail)
		}
	})

	t.Run("missing cookies.sqlite names the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "Profiles", "x.default", "cookies.sqlite")
		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: path}, Browser: config.BrowserRef{Name: "firefox"}}
		c := checkSourceAdapter(cfg, nil, noKeychain, noDecrypt, nil)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q (%q), want FAIL", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, path) {
			t.Errorf("detail should name %s: %q", path, c.Detail)
		}
	})
}

// On macOS, a TCC denial reading the browser profile is the terminal's limit,
// not a FAIL.
func TestCheckSourceAdapter_PermissionDenied(t *testing.T) {
	password := func(chrome.Browser) (string, error) { return "safe-storage-password", nil }
	decryptOK := func(string, []byte) error { return nil }
	eperm := func(string) error {
		return &os.PathError{Op: "stat", Path: "/tmp/Cookies", Err: syscall.EPERM}
	}
	cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: "/tmp/Cookies"}}
	fresh := &state.SourceState{LastPush: time.Now().Add(-2 * time.Minute)}

	setMac := func(t *testing.T, mac bool) {
		old := doctorOnMacOS
		doctorOnMacOS = func() bool { return mac }
		t.Cleanup(func() { doctorOnMacOS = old })
	}

	t.Run("EPERM with a fresh push is INFO", func(t *testing.T) {
		setMac(t, true)
		c := checkSourceAdapter(cfg, eperm, password, decryptOK, fresh)
		if c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "macOS privacy rules or a sandbox") || !strings.Contains(c.Detail, "pushed 2m0s ago") {
			t.Errorf("detail should be neutral and cite the push: %q", c.Detail)
		}
		if strings.Contains(c.Detail, "not agentcookie") || strings.Contains(c.Detail, "macOS blocks this terminal") {
			t.Errorf("detail should not blame macOS or the terminal: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "Full Disk Access") || !strings.Contains(c.Remediation, "optional") {
			t.Errorf("remediation should name optional Full Disk Access: %q", c.Remediation)
		}
	})

	t.Run("EPERM with no state is WARN", func(t *testing.T) {
		setMac(t, true)
		c := checkSourceAdapter(cfg, eperm, password, decryptOK, nil)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
		if !strings.Contains(c.Detail, "macOS privacy rules or a sandbox") || strings.Contains(c.Detail, "macOS blocks this terminal") {
			t.Errorf("WARN detail should be neutral: %q", c.Detail)
		}
		if !strings.Contains(c.Remediation, "sandbox") {
			t.Errorf("remediation should cover the sandbox case: %q", c.Remediation)
		}
	})

	t.Run("EPERM with a stale push is WARN", func(t *testing.T) {
		setMac(t, true)
		stale := &state.SourceState{LastPush: time.Now().Add(-48 * time.Hour)}
		if c := checkSourceAdapter(cfg, eperm, password, decryptOK, stale); c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
	})

	t.Run("EPERM while the daemon is failing is WARN", func(t *testing.T) {
		setMac(t, true)
		failing := &state.SourceState{LastPush: time.Now().Add(-time.Minute), TotalFailures: 3}
		if c := checkSourceAdapter(cfg, eperm, password, decryptOK, failing); c.Severity != SeverityWarn {
			t.Fatalf("got %q, want WARN", c.Severity)
		}
	})

	t.Run("EPERM after the daemon recovered from an older error is INFO", func(t *testing.T) {
		setMac(t, true)
		recovered := &state.SourceState{
			LastPush:      time.Now().Add(-time.Minute),
			TotalFailures: 2,
			LastErrorAt:   time.Now().Add(-10 * time.Minute),
		}
		if c := checkSourceAdapter(cfg, eperm, password, decryptOK, recovered); c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO", c.Severity, c.Detail)
		}
	})

	t.Run("EPERM with an error newer than LastPush is WARN", func(t *testing.T) {
		setMac(t, true)
		unrecovered := &state.SourceState{
			LastPush:      time.Now().Add(-2 * time.Minute),
			TotalFailures: 2,
			LastErrorAt:   time.Now().Add(-30 * time.Second),
		}
		if c := checkSourceAdapter(cfg, eperm, password, decryptOK, unrecovered); c.Severity != SeverityWarn {
			t.Fatalf("got %q (%q), want WARN", c.Severity, c.Detail)
		}
	})

	t.Run("EPERM with a future LastPush is WARN", func(t *testing.T) {
		setMac(t, true)
		for _, offset := range []time.Duration{time.Hour, 300 * time.Millisecond} {
			future := &state.SourceState{LastPush: time.Now().Add(offset)}
			if c := checkSourceAdapter(cfg, eperm, password, decryptOK, future); c.Severity != SeverityWarn {
				t.Fatalf("offset %s: got %q (%q), want WARN", offset, c.Severity, c.Detail)
			}
		}
	})

	t.Run("ENOENT keeps FAIL", func(t *testing.T) {
		setMac(t, true)
		c := checkSourceAdapter(cfg, func(string) error { return os.ErrNotExist }, password, decryptOK, fresh)
		if c.Severity != SeverityFail {
			t.Fatalf("got %q, want FAIL", c.Severity)
		}
	})

	t.Run("EPERM during decrypt smoke is not FAIL", func(t *testing.T) {
		setMac(t, true)
		denied := func(string, []byte) error { return fmt.Errorf("open cookies: %w", fs.ErrPermission) }
		c := checkSourceAdapter(cfg, func(string) error { return nil }, password, denied, fresh)
		if c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO", c.Severity, c.Detail)
		}
	})

	t.Run("Linux is unchanged", func(t *testing.T) {
		setMac(t, false)
		if c := checkSourceAdapter(cfg, eperm, password, decryptOK, fresh); c.Severity != SeverityFail {
			t.Fatalf("got %q, want FAIL", c.Severity)
		}
	})

	t.Run("gecko EPERM is INFO", func(t *testing.T) {
		setMac(t, true)
		gcfg := &config.SourceConfig{
			Chrome:  config.ChromeRef{DBPath: "/tmp/cookies.sqlite"},
			Browser: config.BrowserRef{Name: "firefox"},
		}
		if c := checkSourceAdapter(gcfg, eperm, password, decryptOK, fresh); c.Severity != SeverityInfo {
			t.Fatalf("got %q (%q), want INFO", c.Severity, c.Detail)
		}
	})
}

func TestCheckSourceAdapterGecko_PermissionSourceDistinction(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	old := doctorOnMacOS
	doctorOnMacOS = func() bool { return true }
	t.Cleanup(func() { doctorOnMacOS = old })

	noKeychain := func(chrome.Browser) (string, error) {
		return "", errors.New("a Gecko source must not read the Keychain")
	}
	noDecrypt := func(string, []byte) error {
		return errors.New("a Gecko source has nothing to decrypt")
	}
	fresh := &state.SourceState{LastPush: time.Now().Add(-2 * time.Minute)}

	t.Run("unwritable TMPDIR stays FAIL", func(t *testing.T) {
		home := t.TempDir()
		path := writeGeckoProfile(t, home, "firefox", []geckoTestCookie{
			{".example.com", "a", "1", futureMS()},
		})
		badTmp := filepath.Join(t.TempDir(), "ro-tmp")
		if err := os.MkdirAll(badTmp, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(badTmp, 0o700) })
		t.Setenv("TMPDIR", badTmp)

		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: path}, Browser: config.BrowserRef{Name: "firefox"}}
		c := checkSourceAdapter(cfg, nil, noKeychain, noDecrypt, fresh)
		if c.Severity != SeverityFail {
			t.Fatalf("unwritable TMPDIR must stay FAIL, got %q (%q)", c.Severity, c.Detail)
		}
	})

	t.Run("unreadable source cookies.sqlite reports INFO", func(t *testing.T) {
		home := t.TempDir()
		path := writeGeckoProfile(t, home, "firefox", []geckoTestCookie{
			{".example.com", "a", "1", futureMS()},
		})
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		cfg := &config.SourceConfig{Chrome: config.ChromeRef{DBPath: path}, Browser: config.BrowserRef{Name: "firefox"}}
		c := checkSourceAdapter(cfg, nil, noKeychain, noDecrypt, fresh)
		if c.Severity != SeverityInfo {
			t.Fatalf("unreadable source cookies.sqlite should report INFO, got %q (%q)", c.Severity, c.Detail)
		}
	})
}

// The production decrypt probe goes through SQLite, whose open error does not
// unwrap to the errno; the probe must still report fs.ErrPermission.
func TestSourceAdapterDecryptSmoke_PermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	path := filepath.Join(t.TempDir(), "Cookies")
	if err := os.WriteFile(path, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := sourceAdapterDecryptSmoke(path, nil); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("want fs.ErrPermission, got %v", err)
	}
}

func TestDeferDaemonBinaryPath(t *testing.T) {
	warn := Check{Name: "Daemon binary path", Severity: SeverityWarn, Detail: "orig detail", Remediation: "orig fix"}
	named := map[string]bool{"/a/agentcookie": true, "/b/agentcookie": true}
	got := deferDaemonBinaryPath(warn, named, []string{"/a/agentcookie"})
	if got.Severity != SeverityInfo || !strings.HasPrefix(got.Detail, "same cause as Binary install") || !strings.Contains(got.Detail, "orig detail") || got.Remediation != "" {
		t.Errorf("WARN+named should become INFO: %+v", got)
	}
	if got := deferDaemonBinaryPath(warn, named, []string{"/a/agentcookie", "/b/agentcookie"}); got.Severity != SeverityInfo {
		t.Errorf("all mismatched daemons named should defer: %+v", got)
	}
	if got := deferDaemonBinaryPath(warn, nil, []string{"/a/agentcookie"}); got != warn {
		t.Errorf("WARN without a named daemon must be unchanged: %+v", got)
	}
	// Source and sink daemons with different binaries: Binary install names
	// only the sink's, so the source daemon's own problem must keep its WARN.
	if got := deferDaemonBinaryPath(warn, map[string]bool{"/b/agentcookie": true}, []string{"/a/agentcookie", "/b/agentcookie"}); got != warn {
		t.Errorf("an unnamed mismatched daemon must keep the WARN: %+v", got)
	}
	for _, sev := range []Severity{SeverityOK, SeveritySkipped} {
		ok := Check{Name: "Daemon binary path", Severity: sev, Detail: "x"}
		if got := deferDaemonBinaryPath(ok, named, []string{"/a/agentcookie"}); got != ok {
			t.Errorf("%s must be unchanged: %+v", sev, got)
		}
	}
}
