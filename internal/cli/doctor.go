package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agentcookie/internal/chrome"
	"github.com/mvanhorn/agentcookie/internal/chromepaths"
	"github.com/mvanhorn/agentcookie/internal/config"
	"github.com/mvanhorn/agentcookie/internal/gecko"
	"github.com/mvanhorn/agentcookie/internal/keystore"
	"github.com/mvanhorn/agentcookie/internal/launchd"
	"github.com/mvanhorn/agentcookie/internal/macapp"
	"github.com/mvanhorn/agentcookie/internal/secretsbus"
	"github.com/mvanhorn/agentcookie/internal/sinkpush"
	"github.com/mvanhorn/agentcookie/internal/state"
	"github.com/mvanhorn/agentcookie/internal/tsclient"
)

// Severity tags a single doctor check. The OK/WARN/FAIL trio drive
// human output coloring and the overall exit code; INFO is reserved
// for purely informational lines; SKIPPED marks checks that do not
// apply on this role (e.g. sink-only checks on a source-only box).
type Severity string

const (
	SeverityOK      Severity = "ok"
	SeverityWarn    Severity = "warn"
	SeverityFail    Severity = "fail"
	SeverityInfo    Severity = "info"
	SeveritySkipped Severity = "skipped"
)

// Check is one row of a DoctorReport. Detail is the human-readable
// one-liner; Remediation names the concrete next step the user can
// run when Severity is FAIL or WARN.
type Check struct {
	Name        string   `json:"name"`
	Severity    Severity `json:"severity"`
	Detail      string   `json:"detail"`
	Remediation string   `json:"remediation,omitempty"`
}

// DoctorReport is the JSON envelope emitted by `agentcookie doctor --json`.
// The shape is part of the agent-facing contract; field names should
// not change without bumping the schema.
type DoctorReport struct {
	Version  string  `json:"version"`
	ExitCode int     `json:"exit_code"`
	Checks   []Check `json:"checks"`
}

// doctorDeps holds the system-surface dependencies the doctor checks
// need, injected for testability. Production callers fill in real
// implementations; tests substitute fakes.
type doctorDeps struct {
	ConfigDir       string
	BinarySignature func() (string, error)
	TailscaleIP     func() (string, error)
	LoadSourceState func() (*state.SourceState, error)
	LoadSinkState   func() (*state.SinkState, error)
	MasterKeyExists func() bool

	SourceAdapterCookiesExists func(path string) error
	SourceAdapterPassword      func(chrome.Browser) (string, error)
	SourceAdapterDecrypt       func(path string, key []byte) error

	// Home is the user's home directory (teammates-state.json lives under
	// it). Now is the clock for teammate ages; nil means time.Now.
	// NodeTags returns a Tailscale node's ACL tags by StableID; nil means
	// the live `tailscale status --json` lookup.
	Home     string
	Now      func() time.Time
	NodeTags func(nodeID string) ([]string, error)

	// CmuxSessionHealth verifies that browser-bound-session hosts (e.g.
	// github.com) actually authenticate in the live cmux browser. Injected so
	// tests don't open a real browser surface; nil falls back to the live
	// checkCmuxSessionHealth.
	CmuxSessionHealth func(config.CmuxRef) Check

	// LoginItems reports whether the LaunchAgents show as "agentcookie" in
	// macOS Login Items. nil skips the check (tests, Linux).
	LoginItems func() Check

	// ProfileKeepalive reports the Chrome profile keep-alive. nil skips the
	// check (tests, Linux).
	ProfileKeepalive func() Check

	// ClaudeAccounts compares each Chrome profile's Claude in Chrome account
	// with its claude.ai login. nil skips the check (tests, Linux).
	ClaudeAccounts func(sinkCfg *config.SinkConfig) Check
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Run a self-check of the local agentcookie install and report OK / WARN / FAIL per check",
	Long: `doctor walks 8 health checks (binary signature, Tailscale, config,
keystore, sink listener, sink state, source state, sealing state) and
prints one line per check. Exit code is 0 only when no check FAILs.

Use --json to emit a stable machine-readable envelope. doctor opens
no network connections beyond local Tailscale daemon introspection;
it never phones home.

Typical run:
  agentcookie doctor

Run after install to confirm the box is healthy; run anytime later if
syncs look stuck.`,
	RunE: runDoctor,
}

func runDoctor(cmd *cobra.Command, args []string) error {
	home, _ := os.UserHomeDir()
	deps := doctorDeps{
		ConfigDir:       common.ConfigDir,
		Home:            home,
		BinarySignature: probeBinarySignature,
		TailscaleIP: func() (string, error) {
			return tsclient.RequireTailnetIP(context.Background())
		},
		LoadSourceState: func() (*state.SourceState, error) {
			cfg, err := config.LoadSource(common.ConfigDir)
			if err != nil {
				return nil, err
			}
			return state.LoadSource(sourceStatePathForConfig(cfg, common.ConfigDir, home))
		},
		LoadSinkState: func() (*state.SinkState, error) {
			return state.LoadSink(state.SinkPath(home))
		},
		MasterKeyExists: keystore.MasterKeyExists,
		SourceAdapterCookiesExists: func(path string) error {
			_, err := os.Stat(path)
			return err
		},
		SourceAdapterPassword: chrome.SafeStoragePasswordFor,
		SourceAdapterDecrypt:  sourceAdapterDecryptSmoke,
	}
	if !config.IsLinux() {
		deps.ProfileKeepalive = checkProfileKeepalive
		deps.ClaudeAccounts = checkClaudeAccounts
		deps.LoginItems = func() Check {
			return checkLoginItems(loginItemsEnv{
				home:         home,
				validateApp:  macapp.Validate,
				verifyTarget: macapp.VerifyTarget,
			})
		}
	}

	report := buildReport(deps)

	if common.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
		if report.ExitCode != 0 {
			os.Exit(report.ExitCode)
		}
		return nil
	}

	printHuman(os.Stdout, report)
	if report.ExitCode != 0 {
		os.Exit(report.ExitCode)
	}
	return nil
}

// buildReport runs all eight checks in order and computes the exit code.
// Pure function over doctorDeps so tests don't need a real Tailscale
// daemon, codesign binary, or filesystem layout outside the temp dir.
func buildReport(d doctorDeps) DoctorReport {
	checks := []Check{}

	// 1. Binary identity.
	checks = append(checks, checkBinarySignatureWith(d.BinarySignature))

	// 2. Tailscale.
	checks = append(checks, checkTailscaleWith(d.TailscaleIP))

	// 3. Config.
	configCheck, srcCfg, sinkCfg := checkConfigLoaded(d.ConfigDir)
	checks = append(checks, configCheck)
	checks = append(checks, checkCookiePolicy(d.ConfigDir))

	// 4. Keystore: union of source/sink peer hostnames.
	peers := []string{}
	if srcCfg != nil && srcCfg.Peer.Hostname != "" {
		peers = append(peers, srcCfg.Peer.Hostname)
	}
	if sinkCfg != nil && sinkCfg.Peer.Hostname != "" {
		peers = append(peers, sinkCfg.Peer.Hostname)
	}
	checks = append(checks, checkKeystore(d.ConfigDir, peers))

	// 5. Sink listener -- sink role only.
	if sinkCfg != nil {
		checks = append(checks, checkSinkListener(sinkCfg.Listen.Addr))
	} else {
		checks = append(checks, Check{
			Name:     "Sink listener",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 6. Sink state -- sink role only.
	if sinkCfg != nil {
		st, err := d.LoadSinkState()
		checks = append(checks, checkSinkStateFrom(st, err))
	} else {
		checks = append(checks, Check{
			Name:     "Sink state",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 7. Source state -- source role only.
	if srcCfg != nil {
		st, err := d.LoadSourceState()
		checks = append(checks, checkSourceStateFrom(st, err))
		checks = append(checks, checkDBSCFrom(st))
		checks = append(checks, checkSecretsBusFrom(st))
		checks = append(checks, checkSourceAdapter(srcCfg, d.SourceAdapterCookiesExists, d.SourceAdapterPassword, d.SourceAdapterDecrypt, st))
	} else {
		checks = append(checks, Check{
			Name:     "Source state",
			Severity: SeveritySkipped,
			Detail:   "sink-only install",
		})
		checks = append(checks, Check{
			Name:     "Source adapter",
			Severity: SeveritySkipped,
			Detail:   "sink-only install",
		})
	}

	// 7a. Teammates -- only when teammates.yaml exists: the pull
	// listener, the list, Tincan, and one line per teammate.
	checks = append(checks, checkTeammates(d)...)

	// 8. Sealing -- sink role only.
	if sinkCfg != nil {
		checks = append(checks, checkSealingWith(d.MasterKeyExists))
	} else {
		checks = append(checks, Check{
			Name:     "Sealing",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 9. Adapter coverage (v0.12.0-beta.3) -- sink role only. Surfaces
	// the risk that a configured sink syncs cookie domains that no
	// adapter writes and no sidecar-reading PP CLI consumes. WARN, not
	// FAIL, because the sidecar always covers sidecar-aware callers; the
	// gap is for kooky-only readers that don't link pkg/sidecar.
	if sinkCfg != nil {
		checks = append(checks, checkAdapterCoverage(sinkCfg))
	} else {
		checks = append(checks, Check{
			Name:     "Adapter coverage",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 10. CDP injector (v0.12.0-beta.3) -- sink role only. Verifies the
	// CDP profile dir exists when cdp.enabled, and Chrome.app is
	// installed on this Mac. WARN when configured but unusable.
	if sinkCfg != nil {
		checks = append(checks, checkCDPInjector(sinkCfg))
	} else {
		checks = append(checks, Check{
			Name:     "CDP injector",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 10a. Live CDP endpoint (Linux sink primary injection path) -- verifies
	// the configured live_cdp.endpoint is reachable. If not, probes common
	// loopback debug ports to suggest the correct setting.
	if sinkCfg != nil {
		checks = append(checks, checkLiveCDPEndpoint(sinkCfg))
	} else {
		checks = append(checks, Check{
			Name:     "Live CDP endpoint",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 10b. cmux delivery (sink surface) -- verifies the opt-in cmux sink
	// surface can reach cmux, and specifically that socketControlMode is
	// not the default "cmuxOnly" that would reject the LaunchAgent sink.
	if sinkCfg != nil {
		checks = append(checks, checkCmuxDelivery(sinkCfg.Cmux, "cmux delivery"))
	} else {
		checks = append(checks, Check{
			Name:     "cmux delivery",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 10c. cmux local loop (source side) -- liveness of the always-on loop:
	// is the launch agent loaded, is cmux reachable, and is the socket mode
	// applied (not still cmuxOnly, which means a restart is pending).
	if srcCfg != nil {
		checks = append(checks, checkCmuxLocalLoop(srcCfg.Cmux))
		// 10d. cmux session health -- delivery is not authentication. Empirically
		// verify that browser-bound-session hosts (github.com) actually
		// authenticate in the cmux browser. Self-skips fast when cmux is not
		// running, so it adds cost only when there is a live browser to probe.
		sessionHealth := d.CmuxSessionHealth
		if sessionHealth == nil {
			sessionHealth = checkCmuxSessionHealth
		}
		checks = append(checks, sessionHealth(srcCfg.Cmux))
	} else {
		checks = append(checks, Check{
			Name:     "cmux local loop",
			Severity: SeveritySkipped,
			Detail:   "sink-only install",
		})
		checks = append(checks, Check{
			Name:     "cmux session health",
			Severity: SeveritySkipped,
			Detail:   "sink-only install",
		})
	}

	// 11. Secrets bus (v0.13). Reports how many CLIs are registered,
	// total key count, sealed-vs-plaintext mode, sync freshness.
	// Reads from the secrets root on whichever machine is running
	// doctor (both source and sink populate the same path; source
	// writes via `agentcookie secret`, sink writes via U4's writer).
	checks = append(checks, checkSecretsBus())

	// 12. Secret coverage. Flags CLIs whose synced secret store does not
	// provide the auth env var the CLI reads (e.g. store has OAUTH_BEARER
	// but the CLI reads TESLA_AUTH_TOKEN). WARN, recoverable via alias.
	checks = append(checks, checkSecretCoverage())

	// 13. Binary install. Flags multiple diverging agentcookie binaries so
	// the on-PATH copy and the daemon's copy don't silently differ.
	binCheck, binNamedDaemons := binaryInstallReport()
	checks = append(checks, binCheck)

	// 13a. Daemon binary path. Warns if the daemon's configured binary
	// differs from the binary running doctor. This catches the common
	// install-time mistake where a LaunchAgent plist points at ~/bin/agentcookie
	// while the user runs doctor from ~/go/bin/agentcookie, causing confusion.
	daemonCheck, mismatchedDaemons := checkDaemonBinaryPath(srcCfg, sinkCfg)
	checks = append(checks, deferDaemonBinaryPath(daemonCheck, binNamedDaemons, mismatchedDaemons))

	// 13b. Login Items. Whether the LaunchAgents show as "agentcookie" in
	// System Settings, and whether a wrapped job can still start. WARN at
	// worst: the installer treats a FAIL as "run the wizard".
	if d.LoginItems != nil {
		checks = append(checks, d.LoginItems())
	}

	// 13c. Chrome profile keep-alive. WARN at worst, for the same reason.
	if d.ProfileKeepalive != nil {
		checks = append(checks, d.ProfileKeepalive())
	}

	// 13d. Claude in Chrome accounts. WARN at worst: a profile whose
	// extension and claude.ai login are different accounts.
	if d.ClaudeAccounts != nil {
		checks = append(checks, d.ClaudeAccounts(sinkCfg))
	}

	// 14. Cookie delivery (v0.13 universal cookie delivery) -- sink role
	// only. Tells the operator whether ANY unmodified cookie CLI works on
	// this box (universal) vs only agentcookie-aware tools (degraded).
	if sinkCfg != nil {
		checks = append(checks, checkCookieDelivery(sinkCfg))
	} else {
		checks = append(checks, Check{
			Name:     "Cookie delivery",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		})
	}

	// 15. Chrome stores -- lists discovered Chrome profile stores and
	// skip reasons. Informational (INFO/OK), never FAIL.
	// Include config's CDP.ProfileDir if set.
	checks = append(checks, checkChromeStores(sinkCfg))

	exit := 0
	for _, c := range checks {
		if c.Severity == SeverityFail {
			exit = 1
			break
		}
	}

	return DoctorReport{
		Version:  Version,
		ExitCode: exit,
		Checks:   checks,
	}
}

// checkSecretCoverage flags CLIs whose synced secret store does not provide
// the auth env var the CLI reads (the Tesla case: store has OAUTH_BEARER but
// the CLI reads TESLA_AUTH_TOKEN). WARN, not FAIL: it is a real but
// recoverable misconfiguration the operator fixes with `secret alias`.
func checkSecretCoverage() Check {
	home, _ := os.UserHomeDir()
	reg, _ := secretsbus.Discover(secretsbus.DiscoveryConfig{HomeDir: home})
	if reg == nil || len(reg.Projects) == 0 {
		return Check{Name: "Secret coverage", Severity: SeverityOK, Detail: "no secrets-bus CLIs registered"}
	}
	var mismatches []string
	for name, rp := range reg.Projects {
		if status, _ := secretCoverage(name, declaredKeysOf(rp)); status == "MISMATCH" {
			mismatches = append(mismatches, name)
		}
	}
	if len(mismatches) == 0 {
		return Check{Name: "Secret coverage", Severity: SeverityOK, Detail: "synced secrets match the auth env var each CLI reads"}
	}
	sort.Strings(mismatches)
	return Check{
		Name:        "Secret coverage",
		Severity:    SeverityWarn,
		Detail:      fmt.Sprintf("%d CLI(s) have synced secrets under a name they do not read: %s", len(mismatches), strings.Join(mismatches, ", ")),
		Remediation: "run `agentcookie discover` for the detail, then `agentcookie secret alias <cli> <declared-env-var> <synced-key>`",
	}
}

// binaryInstallReport catches the footgun where multiple agentcookie binaries
// exist on the machine (e.g. ~/go/bin/agentcookie on PATH while the
// daemon runs ~/bin/agentcookie). When they differ, the binary a user invokes
// for status/doctor may not be the one the daemon runs, producing misleading
// output. WARN, never FAIL.
// It also reports which daemon copies its WARN named, so the Daemon binary
// path check can avoid a second warning for the same cause.
func binaryInstallReport() (Check, map[string]bool) {
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, "go", "bin", "agentcookie"),
		filepath.Join(home, "bin", "agentcookie"),
		filepath.Join(home, ".local", "bin", "agentcookie"),
		"/usr/local/bin/agentcookie",
		"/opt/homebrew/bin/agentcookie",
	}
	if p, err := exec.LookPath("agentcookie"); err == nil {
		candidates = append(candidates, p)
	}
	self, _ := os.Executable()
	daemons := launchAgentBinaries()
	for p := range daemons {
		candidates = append(candidates, p)
	}
	return binaryInstallEval(candidates, daemons, filepath.SplitList(os.Getenv("PATH")), self)
}

// launchAgentBinaries maps the agentcookie binary each installed LaunchAgent
// runs (resolved through symlinks) to the roles that run it. It reads the
// real program from the plist, not the agentcookie.app launcher in front of
// it. Empty on Linux, which has no LaunchAgents.
func launchAgentBinaries() map[string][]string {
	out := map[string][]string{}
	if !doctorOnMacOS() {
		return out
	}
	for _, role := range managedRoles {
		if p := extractLaunchAgentBinaryPath(launchd.Spec{Role: role}); p != "" {
			out[p] = append(out[p], string(role))
		}
	}
	return out
}

// binaryInstallCheckFrom is the testable core of binaryInstallReport over an
// explicit candidate list (so tests don't depend on the host's real PATH).
func binaryInstallCheckFrom(candidates []string) Check {
	return binaryInstallCheckWith(candidates, nil, nil, "")
}

// binaryInstallCheckWith also takes the binaries LaunchAgents run (path to
// roles), the PATH directories and the path of the running doctor. With them
// the WARN marks the daemon's copy and asks the user to choose which build to
// keep; without them the remediation stays generic. Doctor never recommends
// deleting a copy, since it cannot know which build the user wants. A doctor
// binary that is not an installed copy is compared but never listed as one.
func binaryInstallCheckWith(candidates []string, daemons map[string][]string, pathDirs []string, self string) Check {
	c, _ := binaryInstallEval(candidates, daemons, pathDirs, self)
	return c
}

// binaryInstallEval is the core of binaryInstallCheckWith; the map reports
// the set of daemon binaries a WARN named (nil when it did not warn).
func binaryInstallEval(candidates []string, daemons map[string][]string, pathDirs []string, self string) (Check, map[string]bool) {
	type binInfo struct {
		path string
		size int64
		mod  time.Time
	}
	seen := map[string]binInfo{}
	add := func(c string) string {
		rp, err := filepath.EvalSymlinks(c)
		if err != nil {
			return ""
		}
		if _, ok := seen[rp]; ok {
			return rp
		}
		fi, err := os.Stat(rp)
		if err != nil || fi.IsDir() {
			return ""
		}
		seen[rp] = binInfo{path: rp, size: fi.Size(), mod: fi.ModTime()}
		return rp
	}
	for _, c := range candidates {
		add(c)
	}
	// The doctor's own binary joins the comparison but is "not installed" when
	// it is neither a candidate nor a daemon binary (e.g. a scratch build).
	selfNotInstalled := ""
	if self != "" {
		if rp, err := filepath.EvalSymlinks(self); err == nil {
			_, installed := seen[rp]
			if _, isDaemon := daemons[rp]; !installed && !isDaemon && add(rp) != "" {
				selfNotInstalled = rp
			}
		}
	}

	if len(seen) <= 1 {
		return Check{Name: "Binary install", Severity: SeverityOK, Detail: "single agentcookie binary on this machine"}, nil
	}

	infos := make([]binInfo, 0, len(seen))
	for _, v := range seen {
		infos = append(infos, v)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].path < infos[j].path })
	differ := false
	for i := 1; i < len(infos); i++ {
		if infos[i].size != infos[0].size || !infos[i].mod.Equal(infos[0].mod) {
			differ = true
			break
		}
	}
	paths := make([]string, 0, len(infos))
	hasOther := false
	namedDaemons := map[string]bool{}
	for _, in := range infos {
		label := in.path
		if roles := daemons[in.path]; len(roles) > 0 {
			label += " (runs the " + strings.Join(roles, ", ") + " daemon)"
			namedDaemons[in.path] = true
		} else if in.path == selfNotInstalled {
			label += " (this doctor's own binary, not installed)"
		} else {
			hasOther = true
			label += " (modified " + in.mod.Format("2006-01-02 15:04") + ")"
		}
		paths = append(paths, label)
	}
	if !differ {
		return Check{Name: "Binary install", Severity: SeverityOK, Detail: fmt.Sprintf("%d identical agentcookie binaries (%s)", len(infos), strings.Join(paths, ", "))}, nil
	}
	// The copy on PATH: the first PATH entry whose agentcookie resolves.
	pathCopy := ""
	if onPath := agentcookiesOnPath(pathDirs); len(onPath) > 0 {
		pathCopy = onPath[0]
	}
	remediation := "choose which build to keep, then install it to a single location (re-run `agentcookie wizard install` from that binary without --force, or re-run install-beta.sh from that release; only generate a fresh pairing code on the source if you also need to re-pair) so status/doctor reflect the running daemon"
	if hasOther && len(namedDaemons) > 0 {
		running := slices.Sorted(maps.Keys(namedDaemons))
		remediation = fmt.Sprintf("the daemon runs %s; choose which build to keep, then either keep the daemon's build or switch the daemon by re-running `agentcookie wizard install` from your chosen binary without --force (or re-run install-beta.sh from that release); only generate a fresh pairing code on the source if you also need to re-pair", strings.Join(running, ", "))
		if dir := daemonDirOffPath(namedDaemons, pathDirs); dir != "" {
			remediation = fmt.Sprintf("the daemon's directory is not on PATH: export PATH=\"%s:$PATH\" (add it to your shell profile), then %s", dir, remediation)
		}
	} else if selfNotInstalled != "" {
		installed := pathCopy
		if len(namedDaemons) > 0 {
			installed = slices.Sorted(maps.Keys(namedDaemons))[0]
		}
		if installed != "" {
			installed = " (" + installed + ")"
		}
		remediation = fmt.Sprintf("this doctor is a build that is not installed; run the installed agentcookie%s for an accurate report, or reinstall from this build", installed)
	}
	detail := fmt.Sprintf("%d agentcookie binaries differ: %s", len(infos), strings.Join(paths, ", "))
	if pathCopy != "" && len(namedDaemons) > 0 && !namedDaemons[pathCopy] {
		detail = fmt.Sprintf("%d agentcookie binaries differ; the one on PATH may not be the one your daemon runs: %s", len(infos), strings.Join(paths, ", "))
	}
	return Check{
		Name:        "Binary install",
		Severity:    SeverityWarn,
		Detail:      detail,
		Remediation: remediation,
	}, namedDaemons
}

// daemonDirOffPath returns the directory of the first verified daemon binary
// that no executable `agentcookie` on pathDirs resolves to, or "". Comparing
// resolved binaries, not directory strings, keeps a Homebrew-style symlink on
// PATH (whose target lives in a Cellar directory) from being reported as
// missing. A nil pathDirs (PATH unknown) reports nothing.
func daemonDirOffPath(namedDaemons map[string]bool, pathDirs []string) string {
	if pathDirs == nil {
		return ""
	}
	onPath := agentcookiesOnPath(pathDirs)
	for _, p := range slices.Sorted(maps.Keys(namedDaemons)) {
		if !slices.Contains(onPath, p) {
			return filepath.Dir(p)
		}
	}
	return ""
}

// agentcookiesOnPath returns the symlink-resolved executable agentcookie
// binary in each of pathDirs that has one, in PATH order. Directories and
// non-executable files named "agentcookie" are ignored.
func agentcookiesOnPath(pathDirs []string) []string {
	var out []string
	for _, d := range pathDirs {
		if d == "" {
			continue
		}
		rp, err := filepath.EvalSymlinks(filepath.Join(d, "agentcookie"))
		if err != nil {
			continue
		}
		fi, err := os.Stat(rp)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		out = append(out, rp)
	}
	return out
}

// checkDaemonBinaryPath warns if the daemon's configured binary differs from
// the binary running this doctor invocation. This catches install-time mistakes
// where a LaunchAgent plist points at ~/bin/agentcookie while the operator
// invokes doctor from ~/go/bin/agentcookie.
// It also returns the symlink-resolved binary paths of the daemons it flags.
func checkDaemonBinaryPath(srcCfg *config.SourceConfig, sinkCfg *config.SinkConfig) (Check, []string) {
	self, err := os.Executable()
	if err != nil {
		return Check{
			Name:     "Daemon binary path",
			Severity: SeveritySkipped,
			Detail:   "could not determine this binary's path",
		}, nil
	}
	self, _ = filepath.EvalSymlinks(self)

	// m.path is already symlink-resolved by extractLaunchAgentBinaryPath, the
	// same key Binary install uses for daemon copies.
	var mismatches, resolved []string
	for _, m := range daemonMismatches(srcCfg, sinkCfg, self) {
		mismatches = append(mismatches, m.role+" daemon: "+m.path)
		resolved = append(resolved, m.path)
	}

	if len(mismatches) == 0 {
		return Check{
			Name:     "Daemon binary path",
			Severity: SeverityOK,
			Detail:   fmt.Sprintf("daemon binary matches this invocation (%s)", self),
		}, nil
	}

	return Check{
		Name:        "Daemon binary path",
		Severity:    SeverityWarn,
		Detail:      fmt.Sprintf("this doctor runs from %s but daemon(s) configured to use: %s", self, strings.Join(mismatches, ", ")),
		Remediation: "re-run `agentcookie wizard install` from the binary you want the daemon to use, or reinstall to a single location",
	}, resolved
}

type daemonMismatch struct{ role, path string }

// daemonMismatches lists the configured daemons whose binary is not self.
func daemonMismatches(srcCfg *config.SourceConfig, sinkCfg *config.SinkConfig, self string) []daemonMismatch {
	var out []daemonMismatch
	if config.IsLinux() { // Linux doesn't use LaunchAgents.
		return out
	}
	if srcCfg != nil {
		if p := extractLaunchAgentBinaryPath(launchd.Spec{Role: launchd.RoleSource}); p != "" && p != self {
			out = append(out, daemonMismatch{"source", p})
		}
	}
	if sinkCfg != nil {
		if p := extractLaunchAgentBinaryPath(launchd.Spec{Role: launchd.RoleSink}); p != "" && p != self {
			out = append(out, daemonMismatch{"sink", p})
		}
	}
	return out
}

// deferDaemonBinaryPath turns a Daemon binary path WARN into INFO when Binary
// install already named every daemon copy the WARN is about, so one cause gives
// one warning. A mismatched daemon Binary install did not name keeps its WARN.
func deferDaemonBinaryPath(c Check, named map[string]bool, mismatched []string) Check {
	if c.Severity != SeverityWarn || len(mismatched) == 0 {
		return c
	}
	for _, p := range mismatched {
		if !named[p] {
			return c
		}
	}
	c.Severity = SeverityInfo
	c.Detail = "same cause as Binary install above: " + c.Detail
	c.Remediation = ""
	return c
}

// extractLaunchAgentBinaryPath reads the plist file for the given spec and
// returns the agentcookie binary it runs: the first element of
// ProgramArguments, or the second when the first is the agentcookie.app
// launcher.
func extractLaunchAgentBinaryPath(spec launchd.Spec) string {
	plistPath, err := spec.Path()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(plistPath)
	if err != nil {
		return ""
	}
	_, binPath := plistProgram(data)
	if binPath == "" {
		return ""
	}
	// Resolve symlinks for comparison.
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		return resolved
	}
	return binPath
}

// --- individual checks ---

// checkBinarySignatureWith parses the output of `codesign -d -r-`. The
// production caller passes probeBinarySignature; tests inject a string.
// Severity is OK when the designated requirement names Team ID
// NM8VT393AR; WARN otherwise (ad-hoc local build or no codesign). The
// check never FAILs because a friend running a freshly-built dev binary
// should not be blocked.
func checkBinarySignatureWith(probe func() (string, error)) Check {
	out, err := probe()
	if err != nil {
		return Check{
			Name:        "Binary signature",
			Severity:    SeverityWarn,
			Detail:      "codesign unavailable (" + err.Error() + ")",
			Remediation: "install Xcode command-line tools if you want signature verification",
		}
	}
	if strings.Contains(out, "NM8VT393AR") {
		return Check{
			Name:     "Binary signature",
			Severity: SeverityOK,
			Detail:   "Developer ID Application (NM8VT393AR)",
		}
	}
	return Check{
		Name:        "Binary signature",
		Severity:    SeverityWarn,
		Detail:      "ad-hoc signed (local build); not a release binary",
		Remediation: "fine for development; install the notarized release binary for production",
	}
}

// probeBinarySignature shells out to `codesign -d -r- <self>` and
// returns the combined output. macOS prints the designated requirement
// (and Team ID for signed binaries) on stderr; we capture both so the
// caller can string-match the Team ID.
func probeBinarySignature() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	cmd := exec.Command("/usr/bin/codesign", "-d", "-r-", exe)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// checkTailscaleWith calls the injected RequireTailnetIP-equivalent
// and turns the structured error into a remediation pointing at
// `tailscale up`. The tsclient package already produces a detailed
// inner error message; doctor surfaces the first line and pins the
// remediation to the most common fix.
func checkTailscaleWith(probe func() (string, error)) Check {
	ip, err := probe()
	if err != nil {
		return Check{
			Name:        "Tailscale",
			Severity:    SeverityFail,
			Detail:      err.Error(),
			Remediation: "run `tailscale up` and re-run; see docs/quickstart.md",
		}
	}
	return Check{
		Name:     "Tailscale",
		Severity: SeverityOK,
		Detail:   ip + " reachable on local tailnet interface",
	}
}

// checkConfig is the test-facing wrapper that drops the parsed configs
// (the integration test only cares about Severity).
func checkConfig(configDir string) Check {
	c, _, _ := checkConfigLoaded(configDir)
	return c
}

// checkConfigLoaded is the real check. Returns the Check plus the
// parsed configs so downstream checks (keystore, listener, state) can
// branch on role without re-loading.
//
// Exactly one of source.yaml or sink.yaml is required; both may be
// present on a single-machine local-dev install. Neither = FAIL.
// Parse errors are surfaced as FAIL with the file path embedded so
// the user knows which file to look at.
func checkConfigLoaded(configDir string) (Check, *config.SourceConfig, *config.SinkConfig) {
	srcPath := filepath.Join(configDir, "source.yaml")
	sinkPath := filepath.Join(configDir, "sink.yaml")

	srcExists := fileExists(srcPath)
	sinkExists := fileExists(sinkPath)

	if !srcExists && !sinkExists {
		return Check{
			Name:        "Config",
			Severity:    SeverityFail,
			Detail:      "neither source.yaml nor sink.yaml present in " + configDir,
			Remediation: "run `agentcookie wizard install --as source` (laptop) or `--as sink` (Mac mini)",
		}, nil, nil
	}

	var (
		srcCfg  *config.SourceConfig
		sinkCfg *config.SinkConfig
		parts   []string
		errs    []string
	)
	if srcExists {
		s, err := config.LoadSource(configDir)
		if err != nil {
			errs = append(errs, "source.yaml: "+err.Error())
		} else {
			srcCfg = s
			parts = append(parts, "source.yaml")
		}
	}
	if sinkExists {
		s, err := config.LoadSink(configDir)
		if err != nil {
			errs = append(errs, "sink.yaml: "+err.Error())
		} else {
			sinkCfg = s
			parts = append(parts, "sink.yaml")
		}
	}

	if len(errs) > 0 {
		return Check{
			Name:        "Config",
			Severity:    SeverityFail,
			Detail:      strings.Join(errs, "; "),
			Remediation: "fix the YAML or re-run `agentcookie wizard install`",
		}, srcCfg, sinkCfg
	}

	return Check{
		Name:     "Config",
		Severity: SeverityOK,
		Detail:   strings.Join(parts, " + ") + " present, parses OK",
	}, srcCfg, sinkCfg
}

func checkCookiePolicy(configDir string) Check {
	bl, err := config.LoadBlocklist(configDir)
	if err != nil {
		return Check{
			Name:        "Cookie policy",
			Severity:    SeverityFail,
			Detail:      "blocklist.yaml: " + err.Error(),
			Remediation: "fix blocklist.yaml or remove it to return to sync-all",
		}
	}
	summary := bl.CookiePolicySummary()
	switch {
	case bl.PolicyMode() == config.CookiePolicyAllowlist && len(bl.Domains) == 0:
		return Check{
			Name:        "Cookie policy",
			Severity:    SeverityWarn,
			Detail:      "cookie policy: allowlist (0 patterns; no cookie hosts will sync)",
			Remediation: "add allowed domains to blocklist.yaml or set policy: blocklist",
		}
	case summary == "sync-all":
		return Check{
			Name:     "Cookie policy",
			Severity: SeverityInfo,
			Detail:   "cookie policy: sync-all (no blocklist patterns configured)",
		}
	default:
		return Check{
			Name:     "Cookie policy",
			Severity: SeverityOK,
			Detail:   fmt.Sprintf("cookie policy: %s (%d patterns)", summary, len(bl.Domains)),
		}
	}
}

var errSourceAdapterNoEncryptedCookies = errors.New("no encrypted cookies found")

// checkSourceAdapter validates the browser-specific source surfaces: Cookies
// SQLite path, Safe Storage keychain entry, and a one-cookie decrypt smoke.
func checkSourceAdapter(
	srcCfg *config.SourceConfig,
	cookiesExists func(path string) error,
	passwordFor func(chrome.Browser) (string, error),
	decryptSmoke func(path string, key []byte) error,
	srcState *state.SourceState,
) Check {
	if srcCfg == nil {
		return Check{
			Name:     "Source adapter",
			Severity: SeveritySkipped,
			Detail:   "sink-only install",
		}
	}
	if cookiesExists == nil {
		cookiesExists = func(path string) error {
			_, err := os.Stat(path)
			return err
		}
	}
	if passwordFor == nil {
		passwordFor = chrome.SafeStoragePasswordFor
	}
	if decryptSmoke == nil {
		decryptSmoke = sourceAdapterDecryptSmoke
	}

	if gecko.IsBrowser(srcCfg.Browser.Name) {
		return checkGeckoSourceAdapter(srcCfg, cookiesExists, srcState)
	}
	b, err := chrome.LookupBrowser(srcCfg.Browser.Name)
	if err != nil {
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      err.Error(),
			Remediation: "set source.yaml browser.name to one of: " + strings.Join(config.SupportedBrowserNames(), ", "),
		}
	}
	if err := cookiesExists(srcCfg.Chrome.DBPath); err != nil {
		if isTCCDenial(err) {
			return permissionDeniedCheck(srcCfg.Chrome.DBPath, srcState)
		}
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - cookies SQLite missing at %s", b.Name, srcCfg.Chrome.DBPath),
			Remediation: "open the configured browser/profile once, or set chrome.db_path to the correct Cookies file",
		}
	}
	pw, err := passwordFor(b)
	if err != nil {
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - Safe Storage keychain entry unreadable: %v", b.Name, err),
			Remediation: fmt.Sprintf("confirm the %q Keychain item exists and grant agentcookie access", b.KeychainService),
		}
	}
	key, err := chrome.DeriveAESKey(pw)
	if err != nil {
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - derive cookie key failed: %v", b.Name, err),
			Remediation: "confirm the Safe Storage keychain value is readable",
		}
	}
	if err := decryptSmoke(srcCfg.Chrome.DBPath, key); err != nil {
		if isTCCDenial(err) {
			return permissionDeniedCheck(srcCfg.Chrome.DBPath, srcState)
		}
		if errors.Is(err, errSourceAdapterNoEncryptedCookies) {
			return Check{
				Name:        "Source adapter",
				Severity:    SeverityWarn,
				Detail:      fmt.Sprintf("adapter: %s - decryption: no encrypted cookies available to test", b.Name),
				Remediation: "log into at least one site in the configured browser/profile, then re-run doctor",
			}
		}
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - decryption: unsupported on this build", b.Name),
			Remediation: fmt.Sprintf("verify %s uses Chromium v10 cookie encryption and the configured Cookies path/keychain entry are correct (cause: %v)", b.Name, err),
		}
	}
	return Check{
		Name:     "Source adapter",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("adapter: %s - cookies: present, keychain: readable, decryption: ok", b.Name),
	}
}

func checkGeckoSourceAdapter(srcCfg *config.SourceConfig, cookiesExists func(path string) error, srcState *state.SourceState) Check {
	name := strings.ToLower(strings.TrimSpace(srcCfg.Browser.Name))
	path := srcCfg.Chrome.DBPath
	if err := cookiesExists(path); err != nil {
		if isTCCDenial(err) {
			return permissionDeniedCheck(path, srcState)
		}
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - cookies.sqlite missing at %s", name, path),
			Remediation: fmt.Sprintf("open %s once with the configured profile, or set browser.profile to the profile that holds your logins", name),
		}
	}
	cookies, err := gecko.ReadCookies(path, time.Now())
	if err != nil {
		if isGeckoProfileTCCDenial(err, path) {
			return permissionDeniedCheck(path, srcState)
		}
		return Check{
			Name:        "Source adapter",
			Severity:    SeverityFail,
			Detail:      fmt.Sprintf("adapter: %s - read %s failed: %v", name, path, err),
			Remediation: "re-run doctor; if it keeps failing, check the file is a Firefox-family cookies.sqlite",
		}
	}
	return Check{
		Name:     "Source adapter",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("adapter: %s - profile: %s, read %d cookies (no Keychain needed)", name, filepath.Dir(path), len(cookies)),
	}
}

// doctorOnMacOS reports whether macOS privacy (TCC) rules apply. A seam so
// tests can exercise both platforms.
var doctorOnMacOS = func() bool { return !config.IsLinux() }

// isTCCDenial reports whether err is a permission denial that macOS raises
// when the terminal running doctor lacks access to a browser profile folder.
func isTCCDenial(err error) bool {
	return doctorOnMacOS() && errors.Is(err, fs.ErrPermission)
}

// isGeckoProfileTCCDenial reports whether err from gecko.ReadCookies is a
// permission denial on the source browser profile itself rather than a
// permission failure creating or writing the temporary snapshot directory.
func isGeckoProfileTCCDenial(err error, profilePath string) bool {
	if !isTCCDenial(err) {
		return false
	}
	pe, ok := errors.AsType[*os.PathError](err)
	if !ok {
		return false
	}
	clean := filepath.Clean(profilePath)
	errPath := filepath.Clean(pe.Path)
	return errPath == clean || errPath == clean+"-wal" || errPath == filepath.Dir(clean)
}

// permissionDeniedCheck reports the Source adapter line for a permission
// denial (macOS privacy rules or a sandbox) on path. The daemon runs as a
// signed app with its own grant, so a terminal that is denied is INFO while
// the daemon's state shows a recent non-future push with no active failures
// (including a daemon that recovered with a push newer than its last error),
// and WARN otherwise. Never FAIL.
func permissionDeniedCheck(path string, st *state.SourceState) Check {
	remediation := "optional: on macOS, grant this terminal Full Disk Access in System Settings > Privacy & Security; inside a sandbox, run doctor outside it"
	if st != nil && !st.LastPush.IsZero() {
		rawAge := time.Since(st.LastPush)
		recovered := st.TotalFailures == 0 || (!st.LastErrorAt.IsZero() && st.LastPush.After(st.LastErrorAt))
		if rawAge >= 0 && rawAge <= 24*time.Hour && recovered && failingSinkLabels(st) == "" {
			return Check{
				Name:        "Source adapter",
				Severity:    SeverityInfo,
				Detail:      fmt.Sprintf("the OS denied this process (macOS privacy rules or a sandbox) from reading %s; the daemon pushed %s ago", path, rawAge.Round(time.Second)),
				Remediation: remediation,
			}
		}
	}
	return Check{
		Name:        "Source adapter",
		Severity:    SeverityWarn,
		Detail:      fmt.Sprintf("the OS denied this process (macOS privacy rules or a sandbox) from reading %s, and the daemon has no recent successful push to show it works", path),
		Remediation: remediation + "; and check `agentcookie status` for the daemon's own error",
	}
}

func sourceAdapterDecryptSmoke(path string, key []byte) error {
	// SQLite's open error does not unwrap to the errno behind it, so open the
	// file first: a macOS privacy denial then surfaces as fs.ErrPermission.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	f.Close()
	result, err := chrome.ProbeCookiesFile(path, key, 1)
	if err != nil {
		return err
	}
	if result.RowsChecked == 0 {
		return errSourceAdapterNoEncryptedCookies
	}
	return nil
}

// checkKeystore validates that every configured peer hostname has a
// key file at ~/.config/agentcookie/keys/<peer>.json with mode 0600.
// Missing or wrong-mode = FAIL; no peers configured = SKIPPED (config
// check already FAILed in that case, so doctor doesn't double-bill).
func checkKeystore(configDir string, peers []string) Check {
	if len(peers) == 0 {
		return Check{
			Name:     "Keystore",
			Severity: SeveritySkipped,
			Detail:   "no peer hostname configured",
		}
	}
	var problems []string
	for _, peer := range peers {
		path, err := keystore.Path(configDir, peer)
		if err != nil {
			problems = append(problems, peer+": "+err.Error())
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				problems = append(problems, "missing key for peer "+peer)
			} else {
				problems = append(problems, peer+": "+err.Error())
			}
			continue
		}
		// On macOS the underlying mode bits include the type; mask to
		// permission bits before comparing. 0600 is the only acceptable
		// mode -- the keystore.Save path writes it explicitly.
		if mode := fi.Mode().Perm(); mode != 0o600 {
			problems = append(problems, fmt.Sprintf("%s has mode %#o (want 0600)", peer, mode))
		}
	}
	if len(problems) > 0 {
		return Check{
			Name:        "Keystore",
			Severity:    SeverityFail,
			Detail:      strings.Join(problems, "; "),
			Remediation: "run `agentcookie pair` to (re-)derive the peer key",
		}
	}
	return Check{
		Name:     "Keystore",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("peer key for %s present (mode 0600)", strings.Join(peers, ", ")),
	}
}

// checkSinkListener tries to bind the configured address ourselves.
// If the bind succeeds, the configured sink port is NOT in use --
// which means the LaunchAgent is not running, regardless of what
// any state file says. The competing-bind probe is the operational
// truth.
//
// Note: this only proves *something* is listening on that port; it
// does not prove it's the agentcookie sink. The combination of (port
// bound) + (recent sink-state.json) is what tells us the sink is the
// listener; check #6 covers the second half.
func checkSinkListener(addr string) Check {
	if addr == "" {
		return Check{
			Name:        "Sink listener",
			Severity:    SeverityFail,
			Detail:      "no listen address configured",
			Remediation: "re-run `agentcookie wizard install --as sink`",
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		// We were able to bind -- nothing else is listening.
		_ = ln.Close()
		return Check{
			Name:        "Sink listener",
			Severity:    SeverityFail,
			Detail:      "nothing bound on " + addr,
			Remediation: "launchctl bootstrap gui/$UID ~/Library/LaunchAgents/dev.agentcookie.sink.plist",
		}
	}
	return Check{
		Name:     "Sink listener",
		Severity: SeverityOK,
		Detail:   "bound on " + addr,
	}
}

// checkSinkStateFrom branches on the age of LastWrite. Missing state
// file (nil + nil err) is FAIL because a configured sink with no state
// has never run. Read error is also FAIL. Age >24h is WARN so an idle
// weekend doesn't break exit-zero on a sink that's otherwise healthy.
func checkSinkStateFrom(st *state.SinkState, err error) Check {
	if err != nil {
		return Check{
			Name:        "Sink state",
			Severity:    SeverityFail,
			Detail:      "read sink-state.json: " + err.Error(),
			Remediation: "check ~/.agentcookie/ permissions",
		}
	}
	if st == nil {
		return Check{
			Name:        "Sink state",
			Severity:    SeverityFail,
			Detail:      "sink-state.json missing; sink has never accepted a write",
			Remediation: "run `agentcookie source --once` on the MacBook to push the first batch",
		}
	}
	age := time.Since(st.LastWrite).Round(time.Second)
	if st.LastWrite.IsZero() || age > 24*time.Hour {
		return Check{
			Name:        "Sink state",
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("last write %s ago (>24h)", age),
			Remediation: "run `agentcookie source --once` on the source side",
		}
	}
	mode := st.LastWriteMode
	if mode == "" {
		mode = "unknown"
	}
	return Check{
		Name:     "Sink state",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("last write %s ago, mode=%s, %d rejected", age, mode, st.TotalRejects),
	}
}

// checkSourceStateFrom mirrors checkSinkStateFrom for the source role.
// >24h since last push OR total_failures > 0 = WARN; missing file = FAIL.
func checkSourceStateFrom(st *state.SourceState, err error) Check {
	if err != nil {
		return Check{
			Name:        "Source state",
			Severity:    SeverityFail,
			Detail:      "read source-state.json: " + err.Error(),
			Remediation: "check ~/.agentcookie/ permissions",
		}
	}
	if st == nil {
		return Check{
			Name:        "Source state",
			Severity:    SeverityFail,
			Detail:      "source-state.json missing; the source daemon has never pushed",
			Remediation: "run `agentcookie source --once` to do the first push",
		}
	}
	age := time.Since(st.LastPush).Round(time.Second)
	if st.LastPush.IsZero() || age > 24*time.Hour {
		return Check{
			Name:        "Source state",
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("last push %s ago (>24h)", age),
			Remediation: "run `agentcookie source --once` to manually trigger a push",
		}
	}
	// Per-sink records carry over across restarts while the top-level
	// totals start from zero, so a sink whose last push failed must warn
	// even when this run has not recorded a failure yet.
	failing := failingSinkLabels(st)
	if st.TotalFailures > 0 || failing != "" {
		detail := fmt.Sprintf("last push %s ago", age)
		if st.TotalFailures > 0 {
			detail += fmt.Sprintf(", %d total failures", st.TotalFailures)
		}
		if failing != "" {
			detail += fmt.Sprintf(" (failing sink(s): %s)", failing)
		}
		return Check{
			Name:        "Source state",
			Severity:    SeverityWarn,
			Detail:      detail,
			Remediation: "inspect `agentcookie status` for the most recent error",
		}
	}
	detail := fmt.Sprintf("last push %s ago, 0 failures", age)
	if n := len(st.Sinks); n > 1 {
		detail += fmt.Sprintf(", %d sinks all healthy", n)
	}
	return Check{
		Name:     "Source state",
		Severity: SeverityOK,
		Detail:   detail,
	}
}

// failingSinkLabels lists the peer/URL of each fan-out sink whose most
// recent push failed, for the per-sink detail on the source-state WARN.
func failingSinkLabels(st *state.SourceState) string {
	var labels []string
	for _, s := range st.Sinks {
		if s.TotalFailures > 0 && s.LastError != "" {
			label := s.URL
			if s.Peer != "" {
				label = s.Peer
			}
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, ", ")
}

// checkDBSCFrom is informational: it surfaces how many cookies the last push
// flagged as Device Bound Session Credentials (DBSC) suspects -- cookies bound
// to this Mac that likely will not work on the sink. Zero suspects (or no
// state yet) is OK; any suspects are a WARN so the user understands why those
// sessions may not carry over.
func checkDBSCFrom(st *state.SourceState) Check {
	if st == nil || (st.LastDBSCWarned == 0 && st.LastDBSCSkipped == 0) {
		return Check{
			Name:     "DBSC",
			Severity: SeverityOK,
			Detail:   "no device-bound (DBSC) cookies flagged in the last push",
		}
	}
	detail := fmt.Sprintf("last push flagged %d shipped-with-warning, %d skipped DBSC-suspect cookie(s)", st.LastDBSCWarned, st.LastDBSCSkipped)
	if len(st.LastDBSCSample) > 0 {
		detail += ": " + st.LastDBSCSample[0]
	}
	return Check{
		Name:        "DBSC",
		Severity:    SeverityWarn,
		Detail:      detail,
		Remediation: "these cookies are device-bound and may not work on the sink; for Google sessions, sign the sink's Chrome into the same account (see README: DBSC)",
	}
}

// checkSecretsBusFrom is informational: it shows whether the last push skipped
// the secrets bus (--skip-secrets / AGENTCOOKIE_SKIP_SECRETS) or how many CLIs'
// secrets it carried, so an owner can confirm a cookie-only source without
// reading an envelope. It never warns. Named apart from checkSecretsBus, which
// reports what is on disk rather than what the last push sent.
func checkSecretsBusFrom(st *state.SourceState) Check {
	c := Check{Name: "Secrets push", Severity: SeverityOK}
	switch {
	case st == nil:
		c.Detail = "no source push recorded yet"
	case st.LastSecretsSkipped:
		c.Detail = "skipped (--skip-secrets or AGENTCOOKIE_SKIP_SECRETS)"
	default:
		c.Detail = fmt.Sprintf("shipping %d cli(s)", st.LastSecretsCLIs)
	}
	return c
}

// checkSealingWith is informational. It reports whether the
// agentcookie-master Keychain item is present; when the item is missing,
// Doctor reports Sealing as disabled, but never WARN/FAIL on either state.
func checkSealingWith(masterKeyExists func() bool) Check {
	if masterKeyExists() {
		return Check{
			Name:     "Sealing",
			Severity: SeverityOK,
			Detail:   "enabled (agentcookie-master Keychain item present)",
		}
	}
	return Check{
		Name:     "Sealing",
		Severity: SeverityOK,
		Detail:   "disabled (agentcookie-master Keychain item not present)",
	}
}

// checkAdapterCoverage (v0.12.0-beta.3) reports which cookie host_keys
// in the sidecar have NO matching adapter. The sidecar itself always
// covers sidecar-aware PP CLIs (anything linking pkg/sidecar), so a
// gap here is only meaningful for kooky-only readers. WARN, not FAIL.
//
// Implementation: read the sidecar's unique host_keys, match each
// against the host patterns of every registered adapter. Hosts with
// zero adapter matches are reported, capped at top 3 by frequency so
// the output stays short.
func checkAdapterCoverage(_ *config.SinkConfig) Check {
	sidecarPath := chromepaths.SidecarCookiesDB()
	uniqueHosts, err := chrome.SidecarUniqueHostKeys(sidecarPath)
	if err != nil {
		// No sidecar yet means no syncs have hit this sink. Skip; the
		// sink-state check already reports "no writes yet" as FAIL.
		return Check{
			Name:     "Adapter coverage",
			Severity: SeveritySkipped,
			Detail:   "no sidecar yet (no syncs received); rerun after first sync",
		}
	}
	if len(uniqueHosts) == 0 {
		return Check{
			Name:     "Adapter coverage",
			Severity: SeverityOK,
			Detail:   "sidecar empty; nothing to cover",
		}
	}
	adapters := sinkpush.All()
	var uncovered []string
	for _, h := range uniqueHosts {
		if !hostMatchesAnyAdapter(h, adapters) {
			uncovered = append(uncovered, h)
		}
	}
	if len(uncovered) == 0 {
		return Check{
			Name:     "Adapter coverage",
			Severity: SeverityOK,
			Detail:   fmt.Sprintf("all %d host_keys in sidecar covered by an adapter", len(uniqueHosts)),
		}
	}
	preview := uncovered
	if len(preview) > 3 {
		preview = preview[:3]
	}
	return Check{
		Name:        "Adapter coverage",
		Severity:    SeverityWarn,
		Detail:      fmt.Sprintf("%d of %d host_keys in sidecar have no adapter: %s", len(uncovered), len(uniqueHosts), strings.Join(preview, ", ")),
		Remediation: "kooky-only PP CLIs reading these hosts will fall back to Chrome's encrypted store; sidecar-aware PP CLIs (linking pkg/sidecar) are unaffected. See docs/quickstart-beta.md for the sidecar env-var integration path.",
	}
}

// hostMatchesAnyAdapter returns true if hostKey matches at least one
// of any adapter's CookieHostPatterns, using the same SQLite-LIKE
// matcher the writer path uses so doctor and push never disagree.
// Wildcard-only patterns ("%") are ignored: they carry no domain, so
// they say nothing about whether this host is covered.
func hostMatchesAnyAdapter(hostKey string, adapters []sinkpush.Adapter) bool {
	for _, a := range adapters {
		for _, p := range a.CookieHostPatterns() {
			if strings.Trim(p, "%") == "" {
				continue
			}
			if sinkpush.HostMatchesAnyPattern(hostKey, []string{p}) {
				return true
			}
		}
	}
	return false
}

// checkCDPInjector (v0.12.0-beta.3) verifies the CDP-injection mode is
// usable: cdp.profile_dir exists and is writable, AND Chrome.app is
// installed on this Mac. WARN when configured but unusable; SKIPPED
// when cdp.enabled is false.
// checkCmuxDelivery reports whether an opt-in cmux cookie-delivery path
// can actually reach cmux. Used for both the sink surface and the
// source-side local loop (`cmux-sync`); the label distinguishes them.
// The headline failure it catches: a non-cmux-child caller (the sink
// LaunchAgent, or a launchd-run local loop) is rejected by cmux's
// default socketControlMode "cmuxOnly", so cookies silently never land.
// WARN (not FAIL) and always non-fatal.
func checkCmuxDelivery(cmux config.CmuxRef, label string) Check {
	return checkCmuxDeliveryWith(cmux, label, probeCmuxAccessMode)
}

func checkCmuxDeliveryWith(cmux config.CmuxRef, label string, probe func(binary string) (string, error)) Check {
	if !cmux.Enabled {
		return Check{
			Name:     label,
			Severity: SeveritySkipped,
			Detail:   "cmux.enabled is false",
		}
	}
	binary := sinkpush.ResolveCmuxBinary(cmux.CmuxPath)
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		return Check{
			Name:        label,
			Severity:    SeverityWarn,
			Detail:      "cmux.enabled but the cmux CLI was not found at " + binary,
			Remediation: "install cmux (https://cmux.com), or set cmux.cmux_path in your config to the CLI location",
		}
	}
	mode, err := probe(binary)
	if err != nil {
		return Check{
			Name:        label,
			Severity:    SeverityWarn,
			Detail:      "cmux is installed but its control socket did not answer (is cmux running?): " + err.Error(),
			Remediation: "start cmux; if it is already running, its socketControlMode may be blocking a non-cmux-child caller -- set automation.socketControlMode to allowAll (or password) in ~/.config/cmux/cmux.json and fully restart cmux",
		}
	}
	if mode == "cmuxOnly" {
		return Check{
			Name:        label,
			Severity:    SeverityWarn,
			Detail:      "cmux socketControlMode is \"cmuxOnly\", which rejects a non-cmux-child caller (a LaunchAgent or launchd-run loop); cookies will not be delivered unless the caller runs inside cmux",
			Remediation: "run from inside cmux, OR set automation.socketControlMode to allowAll (or password) in ~/.config/cmux/cmux.json and FULLY restart cmux -- the mode is read only at app launch; `cmux reload-config` does not apply it",
		}
	}
	return Check{
		Name:     label,
		Severity: SeverityOK,
		Detail:   "cmux installed, socketControlMode=" + mode + "; cookies can be injected",
	}
}

// checkCmuxLocalLoop reports the liveness of the always-on local loop
// (the `cmux-sync` launch agent), distinguishing "not enabled" from
// "enabled but needs a cmux restart" from "live". The loop is considered
// set up if the launch agent is loaded OR source.yaml opted in via
// cmux.enabled.
func checkCmuxLocalLoop(cmux config.CmuxRef) Check {
	return checkCmuxLocalLoopWith(cmux, launchd.IsInstalled, probeCmuxAccessMode)
}

func checkCmuxLocalLoopWith(cmux config.CmuxRef, agentInstalled func(launchd.Spec) bool, probe func(string) (string, error)) Check {
	const name = "cmux local loop"
	agentUp := agentInstalled(launchd.Spec{Role: launchd.RoleCmuxSync})
	binary := sinkpush.ResolveCmuxBinary(cmux.CmuxPath)
	info, statErr := os.Stat(binary)
	cmuxPresent := statErr == nil && !info.IsDir()

	if !agentUp && !cmux.Enabled {
		if !cmuxPresent {
			return Check{Name: name, Severity: SeveritySkipped, Detail: "not set up (cmux not installed)"}
		}
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      "cmux is installed but the local loop is not enabled",
			Remediation: "run `agentcookie cmux-sync enable`, then restart cmux once",
		}
	}
	if !cmuxPresent {
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      "local loop enabled but the cmux CLI was not found at " + binary,
			Remediation: "install cmux (https://cmux.com) or set cmux.cmux_path",
		}
	}
	mode, err := probe(binary)
	if err != nil {
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      "cmux installed but its control socket did not answer (is cmux running?): " + err.Error(),
			Remediation: "start cmux; if it is already running, restart it once to apply socketControlMode",
		}
	}
	if mode == "cmuxOnly" {
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      "loop set up but socketControlMode is still \"cmuxOnly\" -- the change has not taken effect yet",
			Remediation: "RESTART cmux once (socketControlMode is read only at app launch; `cmux reload-config` does not apply it)",
		}
	}
	if !agentUp {
		// Reached here via cmux.Enabled in config, but the launch agent that
		// actually runs the loop is not loaded -- so nothing is syncing. Not
		// OK (Greptile finding: avoid a false-positive "live").
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      "cmux.enabled is set but the cmux-sync launch agent is not running; the loop is not active",
			Remediation: "run `agentcookie cmux-sync enable` to install and start the agent",
		}
	}
	return Check{
		Name:     name,
		Severity: SeverityOK,
		Detail:   "launch agent loaded; socketControlMode=" + mode + "; loop active",
	}
}

// probeCmuxAccessMode runs `cmux capabilities` and returns the server's
// access_mode (the effective socketControlMode). It reflects the running
// cmux's configured mode regardless of the caller.
func probeCmuxAccessMode(binary string) (string, error) {
	out, err := exec.Command(binary, "capabilities").Output()
	if err != nil {
		detail := ""
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			detail = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("%w (%s)", err, detail)
	}
	var caps struct {
		AccessMode string `json:"access_mode"`
	}
	if err := json.Unmarshal(out, &caps); err != nil {
		return "", fmt.Errorf("parse capabilities: %w", err)
	}
	return caps.AccessMode, nil
}

// checkCmuxSessionHealth verifies, empirically, that delivered sessions for
// browser-bound-session hosts (e.g. github.com) actually authenticate in the
// cmux browser. Delivery is not authentication: GitHub binds the session to the
// origin browser and rejects a transplanted one, so a "healthy" push can still
// leave the cmux browser logged out. OK means authenticated; WARN means
// delivered-but-not-authenticated (with the native-login fix); skipped means
// cmux is not running or the probe was inconclusive (never a FAIL -- a flaky
// probe must not fail doctor).
func checkCmuxSessionHealth(cmux config.CmuxRef) Check {
	verify := func(specs []sinkpush.VerifySpec) []sinkpush.VerifyResult {
		return sinkpush.NewCmux(cmux.CmuxPath, nil).Verify(specs)
	}
	return checkCmuxSessionHealthWith(cmux, probeCmuxAccessMode, verify)
}

func checkCmuxSessionHealthWith(
	cmux config.CmuxRef,
	probe func(string) (string, error),
	verify func([]sinkpush.VerifySpec) []sinkpush.VerifyResult,
) Check {
	const name = "cmux session health"
	binary := sinkpush.ResolveCmuxBinary(cmux.CmuxPath)
	info, statErr := os.Stat(binary)
	if statErr != nil || info.IsDir() {
		return Check{Name: name, Severity: SeveritySkipped, Detail: "cmux not installed"}
	}
	if _, err := probe(binary); err != nil {
		return Check{Name: name, Severity: SeveritySkipped, Detail: "cmux not running; cannot check session health"}
	}
	specs := sinkpush.BuiltinVerifySpecs()
	if len(specs) == 0 {
		return Check{Name: name, Severity: SeveritySkipped, Detail: "no browser-bound-session hosts to check"}
	}

	results := verify(specs)
	var notAuthed []string
	authed := 0
	unknown := 0
	for _, r := range results {
		switch r.State {
		case sinkpush.AuthNo:
			notAuthed = append(notAuthed, r.Host)
		case sinkpush.AuthYes:
			authed++
		default:
			unknown++
		}
	}
	if len(notAuthed) > 0 {
		return Check{
			Name:        name,
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("%s: cookies delivered but the session did NOT authenticate in the cmux browser", strings.Join(notAuthed, ", ")),
			Remediation: "if it persists, log in to the site once inside the cmux browser, or use the gh CLI for git and PR work",
		}
	}
	if authed > 0 && unknown == 0 {
		return Check{Name: name, Severity: SeverityOK, Detail: fmt.Sprintf("%d browser-bound-session host(s) authenticated", authed)}
	}
	return Check{Name: name, Severity: SeveritySkipped, Detail: "session-health probe was inconclusive (page did not load or cmux did not answer)"}
}

func checkCDPInjector(sinkCfg *config.SinkConfig) Check {
	if !sinkCfg.CDP.Enabled {
		return Check{
			Name:     "CDP injector",
			Severity: SeveritySkipped,
			Detail:   "cdp.enabled is false (legacy mode or --no-cdp)",
		}
	}
	profileDir := sinkCfg.CDP.ProfileDir
	if profileDir == "" {
		profileDir = "~/.agentcookie/chrome-profile"
	}
	expanded := profileDir
	if len(expanded) > 0 && expanded[0] == '~' {
		if home, herr := os.UserHomeDir(); herr == nil {
			expanded = filepath.Join(home, expanded[1:])
		}
	}
	if _, err := os.Stat(expanded); err != nil {
		return Check{
			Name:        "CDP injector",
			Severity:    SeverityWarn,
			Detail:      "profile_dir does not exist: " + profileDir,
			Remediation: "re-run `agentcookie wizard install --as sink` to create the directory, or `mkdir -p " + profileDir + "`",
		}
	}
	for _, p := range []string{"/Applications/Google Chrome.app", filepath.Join(os.Getenv("HOME"), "Applications", "Google Chrome.app")} {
		if _, err := os.Stat(p); err == nil {
			return Check{
				Name:     "CDP injector",
				Severity: SeverityOK,
				Detail:   "profile_dir=" + profileDir + " is the synced/logged-in profile (your default Chrome profile is intentionally not written), Chrome=" + p,
			}
		}
	}
	return Check{
		Name:        "CDP injector",
		Severity:    SeverityWarn,
		Detail:      "Chrome.app not found in /Applications or ~/Applications; CDP injection will fail at sync time",
		Remediation: "install Google Chrome from https://www.google.com/chrome/, or pass --no-cdp at wizard install to disable CDP injection",
	}
}

// checkLiveCDPEndpoint verifies the Linux sink's live CDP injection endpoint
// is reachable. When live_cdp.enabled is true, this is the primary injection
// path: the sink attaches to an already-running Chrome via CDP. If the
// configured endpoint is not reachable, probes common debug ports to help
// the operator set live_cdp.endpoint correctly.
func checkLiveCDPEndpoint(sinkCfg *config.SinkConfig) Check {
	return checkLiveCDPEndpointWith(sinkCfg, probeCDPEndpoint)
}

// checkLiveCDPEndpointWith is the testable core over an injected probe.
func checkLiveCDPEndpointWith(sinkCfg *config.SinkConfig, probe func(endpoint string) error) Check {
	if !sinkCfg.LiveCDP.Enabled {
		return Check{
			Name:     "Live CDP endpoint",
			Severity: SeveritySkipped,
			Detail:   "live_cdp.enabled is false",
		}
	}

	endpoint := liveCDPEndpointFor(sinkCfg)

	if err := probe(endpoint); err == nil {
		return Check{
			Name:     "Live CDP endpoint",
			Severity: SeverityOK,
			Detail:   fmt.Sprintf("live CDP endpoint %s is reachable", endpoint),
		}
	}

	// Configured endpoint not reachable. Probe common debug ports to help.
	commonPorts := []string{
		"http://127.0.0.1:9222",
		"http://127.0.0.1:9223",
		"http://127.0.0.1:9224",
		"http://127.0.0.1:9228",
		"http://127.0.0.1:9229",
		"http://127.0.0.1:9400",
	}
	var reachable []string
	for _, ep := range commonPorts {
		if ep == endpoint {
			continue
		}
		if probe(ep) == nil {
			reachable = append(reachable, ep)
		}
	}

	if len(reachable) > 0 {
		return Check{
			Name:        "Live CDP endpoint",
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("configured endpoint %s is not reachable, but found Chrome at: %s", endpoint, strings.Join(reachable, ", ")),
			Remediation: fmt.Sprintf("set live_cdp.endpoint in sink.yaml to one of the reachable ports (e.g. %s)", reachable[0]),
		}
	}

	return Check{
		Name:        "Live CDP endpoint",
		Severity:    SeverityFail,
		Detail:      fmt.Sprintf("live_cdp.enabled but endpoint %s is not reachable; no Chrome with --remote-debugging-port found on common ports", endpoint),
		Remediation: "start Chrome with --remote-debugging-port=9223 (or 9222/9228), then re-run doctor; or set live_cdp.endpoint to the actual port in sink.yaml",
	}
}

// probeCDPEndpoint checks if the CDP endpoint responds to /json/version.
func probeCDPEndpoint(endpoint string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(endpoint + "/json/version")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// checkCookieDelivery (v0.13 universal cookie delivery) reports whether
// ANY unmodified cookie CLI works on this sink, or only agentcookie-aware
// tools. Universal delivery requires two facts to both hold:
//
//	a. The real Default Chrome profile is written (skip_chrome_sqlite=false),
//	   so a cookie CLI reading Chrome's default profile sees synced sessions.
//	b. The Chrome Safe Storage key is readable by any local process (a
//	   non-zero key length with no error from KeybaseKeychainProbe), so an
//	   unmodified CLI can decrypt those cookies.
//
// sinkCfg.Delivery is the recorded intent ("universal" | "degraded"); it
// phrases the message, but the live probe is the source of truth. The
// exported check wires the real KeybaseKeychainProbe; checkCookieDeliveryWith
// is the testable core over an injected probe.
func checkCookieDelivery(sinkCfg *config.SinkConfig) Check {
	return checkCookieDeliveryWith(sinkCfg,
		func() (int, error) { return chrome.KeybaseKeychainProbe(3 * time.Second) },
		chrome.CountSafeStorageItems,
	)
}

// oneePasswordGrantRemediation is the canonical one-password grant instruction.
// It is the SSH-safe inline partition path (one login-password entry on the
// terminal, no GUI SecurityAgent click) — NOT the obsolete `--any-app` recreate,
// which the live macOS 15.x verification (2026-05-31) proved unnecessary for the
// signed daemon: the partition with teamid:<team> grants the daemon read and the
// apple-tool: entry grants security-CLI tools (yt-dlp, gallery-dl).
const onePasswordGrantRemediation = "grant access over SSH with one login-password entry: `agentcookie wizard set-keychain-access` (non-interactive: AGENTCOOKIE_LOGIN_PASSWORD=… agentcookie wizard set-keychain-access)"

// checkCookieDeliveryWith is the testable core of checkCookieDelivery over an
// injected keychain probe and item counter (so tests don't depend on the host
// Keychain). A probe returning n>0 with no error means the Chrome Safe Storage
// key is readable. countItems reports how many Chrome Safe Storage keychain
// items exist; >1 is the install-time duplicate-item race.
func checkCookieDeliveryWith(sinkCfg *config.SinkConfig, probe func() (int, error), countItems func() (int, error)) Check {
	if sinkCfg == nil {
		return Check{
			Name:     "Cookie delivery",
			Severity: SeveritySkipped,
			Detail:   "source-only install",
		}
	}

	realProfile := !sinkCfg.SkipChromeSQLite

	// Degraded by configuration: the sink intentionally skips Chrome's real
	// SQLite/Default profile. Only agentcookie-aware tools (sidecar/adapter
	// readers) see synced cookies. INFO, not a failure -- this is a valid
	// supported mode (headless / SSH-only Mac minis).
	if !realProfile {
		return Check{
			Name:        "Cookie delivery",
			Severity:    SeverityInfo,
			Detail:      "degraded: writes a separate profile; only agentcookie-aware tools work",
			Remediation: "set delivery universal (skip_chrome_sqlite=false), then " + onePasswordGrantRemediation,
		}
	}

	keyLen, err := probe()
	keyReadable := err == nil && keyLen > 0

	// Duplicate-item race takes priority over a clean OK/partial verdict: even
	// when the key reads now, more than one Chrome Safe Storage item means a
	// later reader can hit the ungranted duplicate. It is also detectable over
	// a locked SSH session (dump-keychain reads metadata without unlocking), so
	// it is the most actionable signal we can surface there.
	if n, cerr := countItems(); cerr == nil && n > 1 {
		return Check{
			Name:        "Cookie delivery",
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("race: %d Chrome Safe Storage keychain items exist; the install-time Chrome-relaunch race left duplicates, so a cookie reader may hit a different item than the one granted access", n),
			Remediation: "converge to one item and re-grant: `agentcookie wizard set-keychain-access` (quiesces Chrome, collapses duplicates value-preserved, re-sets the partition)",
		}
	}

	if keyReadable {
		detail := "universal: real Default profile written and Chrome Safe Storage readable; any unmodified cookie CLI works here"
		if sinkCfg.Delivery == "universal" {
			detail = "universal (delivery=universal): real Default profile written and Chrome Safe Storage readable; any unmodified cookie CLI works here"
		}
		return Check{
			Name:     "Cookie delivery",
			Severity: SeverityOK,
			Detail:   detail,
		}
	}

	// Real profile written but the probe could not read the key. Distinguish a
	// LOCKED login keychain (expected over SSH; the GUI-session daemon and a
	// logged-in desktop read it fine) from a genuinely ungranted key. The
	// locked case is a false negative, not a failure, so it is INFO with no
	// destructive remediation.
	if chrome.IsKeychainLocked(err) {
		return Check{
			Name:        "Cookie delivery",
			Severity:    SeverityInfo,
			Detail:      "universal config; the Chrome Safe Storage key can't be verified from this session because the login keychain is locked (expected over SSH). The sink daemon reads it in its unlocked GUI session, and a logged-in Mac is unlocked too",
			Remediation: "if an unmodified cookie CLI on this box can't decrypt, unlock first (`security unlock-keychain`) or run it from the GUI session; the grant itself is one-password via `agentcookie wizard set-keychain-access`",
		}
	}

	// Genuinely not readable (not locked, single item): the one-password grant
	// has not run on this box. An unmodified CLI sees the cookies but can't
	// decrypt them.
	return Check{
		Name:        "Cookie delivery",
		Severity:    SeverityWarn,
		Detail:      "partial: real Default profile written but the Chrome Safe Storage key has not been granted to cookie readers; unmodified cookie CLIs can't decrypt synced cookies",
		Remediation: onePasswordGrantRemediation,
	}
}

// checkChromeStores lists discovered Chrome profile stores and skip reasons.
// This is the v0.8 feature that finds Chrome user-data-dirs beyond the
// Default profile, including agent Chromes that have Cookies but no Local
// State. Never FAIL; OK when stores found, INFO when stores skipped or on
// Linux (no decrypt), SKIPPED when no Chrome detected.
// sinkCfg (nil on a source-only box) supplies the configured CDP profile
// dir, which is passed to DiscoverForConfig.
func checkChromeStores(sinkCfg *config.SinkConfig) Check {
	profileDir := ""
	if sinkCfg != nil {
		profileDir = sinkCfg.CDP.ProfileDir
	}
	result := chromepaths.DiscoverForConfig(profileDir)

	if len(result.Stores) == 0 && len(result.Skipped) == 0 {
		return Check{
			Name:     "Chrome stores",
			Severity: SeveritySkipped,
			Detail:   "no Chrome profile directories detected",
		}
	}

	// On Linux, we can discover stores but can't decrypt them.
	if runtime.GOOS == "linux" {
		var storeNames []string
		for _, s := range result.Stores {
			label := s.Browser + "/" + s.Profile
			if s.IsDefault {
				label += " (default)"
			}
			storeNames = append(storeNames, label)
		}
		if len(storeNames) > 3 {
			storeNames = append(storeNames[:3], fmt.Sprintf("+%d more", len(result.Stores)-3))
		}

		detail := fmt.Sprintf("%d profile(s) found, decrypt not supported on Linux (sidecar-only)", len(result.Stores))
		if len(storeNames) > 0 {
			detail = fmt.Sprintf("%d profile(s) found: %s; decrypt not supported on Linux (sidecar-only)",
				len(result.Stores), strings.Join(storeNames, ", "))
		}

		return Check{
			Name:     "Chrome stores",
			Severity: SeverityInfo,
			Detail:   detail,
		}
	}

	// skip_chrome_sqlite: list the stores but never read Safe Storage
	// (#137), so readability is not checked.
	if !safeStorageReadAllowed(sinkCfg) {
		labels := make([]string, 0, len(result.Stores))
		for _, s := range result.Stores {
			label := s.Browser + "/" + s.Profile
			if s.IsDefault {
				label += " (default)"
			}
			labels = append(labels, label)
		}
		if len(labels) > 5 {
			labels = append(labels[:5], fmt.Sprintf("+%d more", len(result.Stores)-5))
		}
		detail := fmt.Sprintf("%d store(s) found", len(result.Stores))
		if len(labels) > 0 {
			detail += ": " + strings.Join(labels, ", ")
		}
		return Check{
			Name:     "Chrome stores",
			Severity: SeverityInfo,
			Detail:   detail + "; readability not checked because skip_chrome_sqlite is set (agentcookie never reads Chrome Safe Storage in this mode)",
		}
	}

	// Darwin: list stores and note which are readable.
	var readable, unreadable []string
	for _, s := range result.Stores {
		label := s.Browser + "/" + s.Profile
		if s.IsDefault {
			label += " (default)"
		}
		// Try to get the decrypt key for this browser.
		if _, err := chrome.LookupBrowser(s.Browser); err != nil {
			unreadable = append(unreadable, label+": unsupported browser")
			continue
		}
		if _, err := getChromeDecryptKey(s.Browser); err != nil {
			if chrome.IsKeychainLocked(err) {
				unreadable = append(unreadable, label+": keychain locked")
			} else {
				unreadable = append(unreadable, label+": keychain access denied")
			}
			continue
		}
		readable = append(readable, label)
	}

	// Add skipped stores.
	for _, s := range result.Skipped {
		label := s.Profile
		if s.Root != "" {
			label = filepath.Base(s.Root) + "/" + s.Profile
		}
		unreadable = append(unreadable, label+": "+s.Reason)
	}

	// Truncate long lists.
	if len(readable) > 5 {
		readable = append(readable[:5], fmt.Sprintf("+%d more", len(result.Stores)-5))
	}
	if len(unreadable) > 3 {
		unreadable = append(unreadable[:3], fmt.Sprintf("+%d more", len(result.Skipped)+len(result.Stores)-len(readable)-3))
	}

	var parts []string
	if len(readable) > 0 {
		parts = append(parts, fmt.Sprintf("readable: %s", strings.Join(readable, ", ")))
	}
	if len(unreadable) > 0 {
		parts = append(parts, fmt.Sprintf("skipped: %s", strings.Join(unreadable, ", ")))
	}

	if len(readable) == 0 && len(unreadable) > 0 {
		return Check{
			Name:        "Chrome stores",
			Severity:    SeverityWarn,
			Detail:      fmt.Sprintf("0 readable store(s); %s", strings.Join(parts, "; ")),
			Remediation: "grant agentcookie access to Chrome Safe Storage keychain, or use the sidecar",
		}
	}

	return Check{
		Name:     "Chrome stores",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("%d readable store(s); %s", len(readable), strings.Join(parts, "; ")),
	}
}

// --- output ---

// printHuman renders the report to w in the human-readable shape
// documented in U5's plan. Severity labels are uppercase to read at a
// glance; remediation hangs below each non-OK line.
func printHuman(w *os.File, r DoctorReport) {
	fmt.Fprintf(w, "agentcookie doctor %s\n", r.Version)
	var fails, warns int
	for _, c := range r.Checks {
		fmt.Fprintf(w, "  %s %s: %s\n", severityTag(c.Severity), c.Name, c.Detail)
		if c.Remediation != "" && (c.Severity == SeverityFail || c.Severity == SeverityWarn) {
			fmt.Fprintf(w, "         Remediation: %s\n", c.Remediation)
		}
		switch c.Severity {
		case SeverityFail:
			fails++
		case SeverityWarn:
			warns++
		}
	}
	switch {
	case fails > 0:
		fmt.Fprintf(w, "%d FAIL, %d WARN -- see remediations above\n", fails, warns)
	case warns > 0:
		fmt.Fprintf(w, "%d WARN (informational); install otherwise green\n", warns)
	default:
		fmt.Fprintln(w, "all green")
	}
}

// severityTag returns the bracketed label used in human output.
// Centralized so the tag set is one edit away from changing.
func severityTag(s Severity) string {
	switch s {
	case SeverityOK:
		return "[OK]  "
	case SeverityWarn:
		return "[WARN]"
	case SeverityFail:
		return "[FAIL]"
	case SeverityInfo:
		return "[INFO]"
	case SeveritySkipped:
		return "[--]  "
	default:
		return "[??]  "
	}
}

// (fileExists lives in wizard.go and is reused here.)

// checkSecretsBus (v0.13) reports the state of the agentcookie secrets
// bus: how many CLIs are registered, how many keys total, whether
// sealing is in effect (sealed twins present), and how recently any
// file in the tree was touched.
//
// Reports SKIPPED when the secrets root doesn't exist (most installs
// today; the bus is opt-in). OK when populated and reasonably fresh.
// WARN when sealed twins exist but the master key is missing (the
// inverse warning of "sealing requested but master key absent" we
// surface at write time, so a reader hitting a sealed file later knows
// what they're looking at).
func checkSecretsBus() Check {
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".agentcookie", "secrets")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return Check{
				Name:     "Secrets bus",
				Severity: SeveritySkipped,
				Detail:   "no secrets bus configured (~/.agentcookie/secrets/ is empty or absent)",
			}
		}
		return Check{
			Name:        "Secrets bus",
			Severity:    SeverityFail,
			Detail:      "read secrets root: " + err.Error(),
			Remediation: "check ~/.agentcookie/secrets/ permissions",
		}
	}

	var (
		cliCount   int
		keyCount   int
		sealedCLIs int
		newestMod  time.Time
	)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cliDir := filepath.Join(root, e.Name())
		envPath := filepath.Join(cliDir, "secrets.env")
		sealedPath := filepath.Join(cliDir, "secrets.env.sealed")
		envInfo, envErr := os.Stat(envPath)
		sealedInfo, sealedErr := os.Stat(sealedPath)
		if envErr != nil && sealedErr != nil {
			continue
		}
		cliCount++
		if sealedErr == nil {
			sealedCLIs++
			if sealedInfo.ModTime().After(newestMod) {
				newestMod = sealedInfo.ModTime()
			}
		}
		if envErr == nil {
			if data, readErr := os.ReadFile(envPath); readErr == nil {
				keyCount += countEnvKeys(data)
			}
			if envInfo.ModTime().After(newestMod) {
				newestMod = envInfo.ModTime()
			}
		}
	}
	if cliCount == 0 {
		return Check{
			Name:     "Secrets bus",
			Severity: SeveritySkipped,
			Detail:   "secrets root exists but contains no CLIs yet",
		}
	}

	mode := "plaintext"
	if sealedCLIs == cliCount {
		mode = "sealed"
	} else if sealedCLIs > 0 {
		mode = fmt.Sprintf("mixed (%d sealed / %d plaintext)", sealedCLIs, cliCount-sealedCLIs)
	}
	freshness := "never"
	if !newestMod.IsZero() {
		freshness = time.Since(newestMod).Round(time.Second).String() + " ago"
	}
	return Check{
		Name:     "Secrets bus",
		Severity: SeverityOK,
		Detail:   fmt.Sprintf("%d cli(s), %d key(s), mode=%s, newest %s", cliCount, keyCount, mode, freshness),
	}
}

// countEnvKeys counts non-comment non-blank lines containing '='.
// Cheap proxy for the key count without parsing every value.
func countEnvKeys(data []byte) int {
	n := 0
	for _, line := range bytesSplitLines(data) {
		trim := bytesTrimSpace(line)
		if len(trim) == 0 || trim[0] == '#' {
			continue
		}
		if slices.Contains(trim, '=') {
			n++
		}
	}
	return n
}

func bytesSplitLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			out = append(out, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

func bytesTrimSpace(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	j := len(b)
	for j > i && (b[j-1] == ' ' || b[j-1] == '\t' || b[j-1] == '\r') {
		j--
	}
	return b[i:j]
}
