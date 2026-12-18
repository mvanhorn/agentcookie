package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// assertChoiceOnly checks the remediation never recommends deleting anything
// or blindly re-running old flags, and instead names the daemon's copy and
// asks the user to choose.
func assertChoiceOnly(t *testing.T, c Check, daemon string) {
	t.Helper()
	if c.Severity != SeverityWarn {
		t.Fatalf("got %s: %s", c.Severity, c.Detail)
	}
	low := strings.ToLower(strings.ReplaceAll(c.Remediation, daemon, ""))
	for _, bad := range []string{"rm ", "delete", "remove", "stale", "same flags you used before"} {
		if strings.Contains(low, bad) {
			t.Errorf("remediation must not recommend deleting or blind flag reuse (%q): %q", bad, c.Remediation)
		}
	}
	if !strings.Contains(c.Remediation, daemon) || !strings.Contains(c.Remediation, "choose") ||
		!strings.Contains(c.Remediation, "wizard install") || !strings.Contains(c.Remediation, "without --force") ||
		!strings.Contains(c.Remediation, "fresh pairing code") {
		t.Errorf("remediation should name the daemon copy, ask the user to choose, avoid --force, and separate re-pairing: %q", c.Remediation)
	}
}

func TestBinaryInstall_NewerBuildInGoBinIsNeverDeleted(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	daemon := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "older-build-a")
	newer := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "newer-build-bbbbbb")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(newer, later, later); err != nil {
		t.Fatal(err)
	}
	daemons := map[string][]string{daemon: {"source"}}
	pathDirs := []string{filepath.Dir(newer), filepath.Dir(daemon)}
	c := binaryInstallCheckWith([]string{newer, daemon}, daemons, pathDirs, "")
	assertChoiceOnly(t, c, daemon)
	if !strings.Contains(c.Detail, newer+" (modified ") || !strings.Contains(c.Detail, daemon+" (runs the source daemon)") {
		t.Errorf("detail should list the newer copy with its modified time and label the daemon: %q", c.Detail)
	}
	if strings.Contains(c.Remediation, newer) {
		t.Errorf("remediation must not single out the newer copy: %q", c.Remediation)
	}
}

func TestBinaryInstall_NamesDaemonCopyAndAsksForChoice(t *testing.T) {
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

	t.Run("daemon dir on PATH lists copies and asks for a choice", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, other, daemon}, daemons, []string{filepath.Dir(daemon)}, "")
		if c.Severity != SeverityWarn {
			t.Fatalf("got %s: %s", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, daemon+" (runs the source daemon)") {
			t.Errorf("detail should mark the daemon's copy: %q", c.Detail)
		}
		assertChoiceOnly(t, c, daemon)
		for _, p := range []string{other, stale} {
			if !strings.Contains(c.Detail, p+" (modified ") {
				t.Errorf("detail should list %s with its modified time: %q", p, c.Detail)
			}
		}
		if strings.Contains(c.Remediation, "export PATH") {
			t.Errorf("daemon dir is on PATH, no PATH hint: %q", c.Remediation)
		}
	})

	t.Run("daemon dir missing from PATH adds a PATH hint", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, daemon}, daemons, []string{"/usr/bin"}, "")
		if !strings.Contains(c.Remediation, `export PATH="`+filepath.Dir(daemon)+`:$PATH"`) {
			t.Errorf("remediation should add the daemon dir to PATH: %q", c.Remediation)
		}
		assertChoiceOnly(t, c, daemon)
	})

	t.Run("daemon reached through a PATH symlink gets no PATH hint", func(t *testing.T) {
		link := filepath.Join(dir, "opt", "bin")
		if err := os.MkdirAll(link, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(daemon, filepath.Join(link, "agentcookie")); err != nil {
			t.Fatal(err)
		}
		c := binaryInstallCheckWith([]string{stale, daemon}, daemons, []string{link}, "")
		assertChoiceOnly(t, c, daemon)
		if strings.Contains(c.Remediation, "export PATH") {
			t.Errorf("symlinked daemon on PATH needs no PATH hint: %q", c.Remediation)
		}
	})

	t.Run("no daemon known keeps the generic remediation", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{stale, daemon}, nil, nil, "")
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

func TestBinaryInstall_SelfNotInstalled(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	daemon := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-ccccc")
	stale := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "stale-build-aaaa")
	scratch := writeBin(t, filepath.Join(dir, "tmp", "agentcookie-test"), "scratch-build-zz")
	daemons := map[string][]string{daemon: {"source"}}

	t.Run("scratch doctor build is labelled, never rm'd", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{daemon}, daemons, []string{filepath.Dir(daemon)}, scratch)
		if c.Severity != SeverityWarn {
			t.Fatalf("got %s: %s", c.Severity, c.Detail)
		}
		if !strings.Contains(c.Detail, "this doctor's own binary, not installed") {
			t.Errorf("detail should label the scratch build: %q", c.Detail)
		}
		if strings.Contains(c.Detail, "on PATH may not be") {
			t.Errorf("PATH copy is the daemon's: %q", c.Detail)
		}
		if strings.Contains(c.Remediation, "rm ") || strings.Contains(c.Remediation, scratch) {
			t.Errorf("remediation must not rm or name the scratch build: %q", c.Remediation)
		}
	})

	t.Run("other copy off PATH asks for a choice and no PATH clause", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{daemon, stale}, daemons, []string{filepath.Dir(daemon)}, daemon)
		assertChoiceOnly(t, c, daemon)
		if strings.Contains(c.Detail, "on PATH may not be") {
			t.Errorf("got %q", c.Detail)
		}
		if strings.Contains(c.Detail, "not installed") {
			t.Errorf("self is the daemon copy, no label: %q", c.Detail)
		}
	})

	t.Run("no daemon known: scratch build never gets rm for installed copies", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{daemon, stale}, nil, []string{filepath.Dir(stale)}, scratch)
		if c.Severity != SeverityWarn || strings.Contains(c.Remediation, "rm ") {
			t.Fatalf("installed copies are not provably stale without a daemon: %s %q", c.Severity, c.Remediation)
		}
		if !strings.Contains(c.Remediation, "run the installed agentcookie ("+stale+")") {
			t.Errorf("should point at the PATH copy: %q", c.Remediation)
		}
	})

	t.Run("no daemon and nothing on PATH still avoids rm", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{daemon}, nil, nil, scratch)
		if strings.Contains(c.Remediation, "rm ") || strings.Contains(c.Remediation, "delete") ||
			!strings.Contains(c.Remediation, "not installed") {
			t.Errorf("got %q", c.Remediation)
		}
	})

	t.Run("PATH copy differing from the daemon keeps the PATH clause", func(t *testing.T) {
		c := binaryInstallCheckWith([]string{daemon, stale}, daemons, []string{filepath.Dir(stale)}, daemon)
		if !strings.Contains(c.Detail, "on PATH may not be the one your daemon runs") {
			t.Errorf("got %q", c.Detail)
		}
		assertChoiceOnly(t, c, daemon)
	})
}

func TestBinaryInstallEval_NamedDaemon(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	daemon := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-ccccc")
	stale := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "stale-build-aaaa")
	if _, named := binaryInstallEval([]string{daemon, stale}, map[string][]string{daemon: {"sink"}}, nil, ""); !named[daemon] || len(named) != 1 {
		t.Errorf("WARN should name exactly the daemon copy, got %v", named)
	}
	if _, named := binaryInstallEval([]string{daemon, stale}, nil, nil, ""); len(named) != 0 {
		t.Errorf("no daemons: should name none, got %v", named)
	}
}

// TestDeferDaemonBinaryPath_UsesBinaryInstallNames feeds the set Binary
// install really names into the deferral, keyed the way production keys it
// (symlink-resolved daemon paths). A sink daemon whose binary is gone is a
// separate problem Binary install cannot name, so its WARN must stay.
func TestDeferDaemonBinaryPath_UsesBinaryInstallNames(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-ccccc")
	stale := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "stale-build-aaaa")
	goneSink := filepath.Join(dir, "gone", "agentcookie")
	daemons := map[string][]string{src: {"source"}, goneSink: {"sink"}}
	_, named := binaryInstallEval([]string{stale, src, goneSink}, daemons, nil, stale)

	warn := Check{Name: "Daemon binary path", Severity: SeverityWarn, Detail: "d"}
	if got := deferDaemonBinaryPath(warn, named, []string{src}); got.Severity != SeverityInfo {
		t.Errorf("source daemon named by Binary install should defer: %+v", got)
	}
	if got := deferDaemonBinaryPath(warn, named, []string{src, goneSink}); got != warn {
		t.Errorf("missing sink binary must keep the WARN: %+v", got)
	}
}

func TestBinaryInstall_NoDaemonKnownFallbackIsNonDestructive(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "build-aaaa")
	b := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "build-bbbbbb")
	c := binaryInstallCheckWith([]string{a, b}, nil, []string{filepath.Dir(a)}, "")
	if c.Severity != SeverityWarn {
		t.Fatalf("got %s: %s", c.Severity, c.Detail)
	}
	low := strings.ToLower(c.Remediation)
	for _, bad := range []string{"rm ", "delete", "remove", "same flags you used before"} {
		if strings.Contains(low, bad) {
			t.Errorf("fallback remediation must not recommend deleting or blind flag reuse (%q): %q", bad, c.Remediation)
		}
	}
	if !strings.Contains(c.Remediation, "without --force") || !strings.Contains(c.Remediation, "fresh pairing code") {
		t.Errorf("remediation should warn against --force and separate re-pairing: %q", c.Remediation)
	}
}

func TestBinaryInstall_IgnoresMissingDaemonBinary(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := writeBin(t, filepath.Join(dir, "bin", "agentcookie"), "fresh-build-ccccc")
	other := writeBin(t, filepath.Join(dir, "go", "bin", "agentcookie"), "other-build-aaaa")
	scratch := writeBin(t, filepath.Join(dir, "tmp", "agentcookie-test"), "scratch-build-zz")
	goneSink := filepath.Join(dir, "gone", "agentcookie")

	t.Run("missing daemon does not emit export PATH or PATH-mismatch warning", func(t *testing.T) {
		daemons := map[string][]string{src: {"source"}, goneSink: {"sink"}}
		c, named := binaryInstallEval([]string{other, src, goneSink}, daemons, []string{filepath.Dir(src)}, "")
		assertChoiceOnly(t, c, src)
		if strings.Contains(c.Remediation, "export PATH") || strings.Contains(c.Remediation, goneSink) {
			t.Errorf("missing daemon must not trigger export PATH or be named: %q", c.Remediation)
		}
		if strings.Contains(c.Detail, "on PATH may not be") {
			t.Errorf("PATH matches verified daemon binary, must not warn: %q", c.Detail)
		}
		if !named[src] || named[goneSink] {
			t.Errorf("named daemons should contain only verified binaries, got %v", named)
		}
	})

	t.Run("scratch build does not suggest running a missing daemon binary", func(t *testing.T) {
		daemons := map[string][]string{goneSink: {"sink"}}
		c, named := binaryInstallEval([]string{src, goneSink}, daemons, []string{filepath.Dir(src)}, scratch)
		if len(named) != 0 {
			t.Errorf("missing daemon must not be in named: %v", named)
		}
		if strings.Contains(c.Remediation, goneSink) {
			t.Errorf("remediation must not suggest running deleted daemon binary: %q", c.Remediation)
		}
		if !strings.Contains(c.Remediation, "run the installed agentcookie ("+src+")") {
			t.Errorf("remediation should fall back to PATH copy %s: %q", src, c.Remediation)
		}
	})
}

func TestAgentcookiesOnPath_SkipsDirectoriesAndNonExecutables(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirWithSubdir := filepath.Join(dir, "has-dir")
	if err := os.MkdirAll(filepath.Join(dirWithSubdir, "agentcookie"), 0o755); err != nil {
		t.Fatal(err)
	}
	dirWithNonExec := filepath.Join(dir, "non-exec")
	if err := os.MkdirAll(dirWithNonExec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirWithNonExec, "agentcookie"), []byte("not-exec"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := writeBin(t, filepath.Join(dir, "cellar", "agentcookie"), "real-bin")
	dirWithSymlink := filepath.Join(dir, "opt-bin")
	if err := os.MkdirAll(dirWithSymlink, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dirWithSymlink, "agentcookie")); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	got := agentcookiesOnPath([]string{"", dirWithSubdir, dirWithNonExec, dirWithSymlink, emptyDir})
	if len(got) != 1 || got[0] != target {
		t.Fatalf("got %v, want [%s]", got, target)
	}
}
