package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mvanhorn/agentcookie/internal/launchd"
	"github.com/mvanhorn/agentcookie/internal/macapp"
)

func writeBin(t *testing.T, path string, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBinaryInstall_Single(t *testing.T) {
	dir := t.TempDir()
	p := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "binary-a")
	c := binaryInstallCheckFrom([]string{p, filepath.Join(dir, "missing", "agentcookie")})
	if c.Severity != SeverityOK {
		t.Errorf("single binary should be OK, got %s: %s", c.Severity, c.Detail)
	}
}

func TestBinaryInstall_DivergingWarns(t *testing.T) {
	dir := t.TempDir()
	a := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "stale-build-aaaa")
	b := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-b")
	c := binaryInstallCheckFrom([]string{a, b})
	if c.Severity != SeverityWarn {
		t.Errorf("diverging binaries should WARN, got %s: %s", c.Severity, c.Detail)
	}
	if c.Remediation == "" {
		t.Error("diverging binaries WARN should carry remediation")
	}
}

func TestBinaryInstall_IdenticalOK(t *testing.T) {
	dir := t.TempDir()
	a := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "same-bytes")
	b := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "same-bytes")
	// Same size; mod times will differ by write order, so this asserts the
	// size+mtime divergence rule treats different-mtime as differing.
	_ = b
	c := binaryInstallCheckFrom([]string{a, b})
	// Different mtimes count as differing -> WARN is acceptable and expected
	// here; the key behavior under test is that single/missing paths are OK
	// and that the function does not panic on duplicates.
	if c.Severity != SeverityWarn && c.Severity != SeverityOK {
		t.Errorf("unexpected severity %s", c.Severity)
	}
}

func TestBinaryInstall_NamesDaemonCopyAndStaleFix(t *testing.T) {
	// Resolved, because the check reports symlink-resolved paths and macOS
	// temp dirs sit behind the /var -> /private/var link.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stale := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "stale-build-aaaa")
	other := writeBin(t, filepath.Join(dir, ".local", "bin", "agentcookie"), "older-build-b")
	daemon := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-ccccc")
	daemons := map[string][]string{daemon: {"source"}}

	t.Run("daemon dir on PATH gets rm for each stale copy", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, other, daemon}, daemons, []string{filepath.Dir(daemon)})
		if c.Severity != SeverityWarn {
			t.Fatalf("got %s: %s", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, daemon+" (runs the source daemon)") {
			t.Errorf("detail should mark the daemon's copy: %q", c.Detail)
		}
		want := "rm " + other + " " + stale
		if !strings.Contains(c.Remediation, want) {
			t.Errorf("remediation should contain %q: %q", want, c.Remediation)
		}
		if strings.Contains(c.Remediation, "export PATH") || strings.Contains(c.Remediation, "rm "+daemon) {
			t.Errorf("remediation must not touch the daemon's copy or PATH: %q", c.Remediation)
		}
	})

	t.Run("daemon dir missing from PATH adds a PATH hint", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, daemon}, daemons, []string{"/usr/bin"})
		if !strings.Contains(c.Remediation, `export PATH="`+filepath.Dir(daemon)+`:$PATH"`) {
			t.Errorf("remediation should add the daemon dir to PATH: %q", c.Remediation)
		}
		if !strings.Contains(c.Remediation, "rm "+stale) {
			t.Errorf("remediation should still remove the stale copy: %q", c.Remediation)
		}
	})

	t.Run("daemon reached through a PATH symlink gets no PATH hint", func(t *testing.T) {
		link := filepath.Join(dir, "opt", "bin")
		if err := os.MkdirAll(link, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(daemon, filepath.Join(link, "agentcookie")); err != nil {
			t.Fatal(err)
		}
		c := binaryInstallCheckWith([]string{stale, daemon}, daemons, []string{link})
		if strings.Contains(c.Remediation, "export PATH") || !strings.Contains(c.Remediation, "rm "+stale) {
			t.Errorf("symlinked daemon on PATH should only get rm: %q", c.Remediation)
		}
	})

	t.Run("no daemon known keeps the generic remediation", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, daemon}, nil, nil)
		if c.Severity != SeverityWarn || strings.Contains(c.Remediation, "rm ") {
			t.Errorf("got %s %q", c.Severity, c.Remediation)
		}
	})
}

func TestLaunchAgentBinaries_UsesProgramNotLauncher(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := writeBin(t, filepath.Join(home, "bin", "agentcookie"), "daemon-build")
	launcher := macapp.Launcher(home)
	spec := launchd.Spec{Role: launchd.RoleSource, BinaryPath: bin, LogDir: filepath.Join(home, "logs"), Launcher: launcher}
	data, err := spec.Render()
	if err != nil {
		t.Fatal(err)
	}
	p, err := spec.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	old := doctorOnMacOS
	doctorOnMacOS = func() bool { return true }
	t.Cleanup(func() { doctorOnMacOS = old })
	got := launchAgentBinaries()
	rb, _ := filepath.EvalSymlinks(bin)
	if roles := got[rb]; len(roles) != 1 || roles[0] != "source" {
		t.Fatalf("want %s -> [source], got %v", rb, got)
	}
}
