// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

// hookTestBinary is the absolute executable path every install case pretends
// `ocr` lives at, so the script bytes are deterministic instead of depending on
// where the test binary happens to sit.
const hookTestBinary = "/usr/local/bin/ocr"

// hookForeignBody is a hook somebody else installed. The installer must not
// touch it without --force.
const hookForeignBody = "#!/bin/sh\necho team hook\n"

// hookTestRepo builds a repository with a working .git directory. Installing a
// hook needs nothing else: no commit and no branch.
func hookTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	hookTestGit(t, repo, "init", "-q", "-b", "main")
	return repo
}

// hookTestGit runs git with an English locale, as the test contract requires.
func hookTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func hookPathOf(repo string) string {
	return filepath.Join(repo, ".git", "hooks", hookGatePrePush)
}

func hookNewReceipt(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "review.receipt.json")
}

func hookInstallOptsFor(repo, receipt string) hookInstallOptions {
	return hookInstallOptions{gate: hookGatePrePush, repoDir: repo, receiptPath: receipt}
}

func hookWriteForeign(t *testing.T, repo string) string {
	t.Helper()
	path := hookPathOf(repo)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(hookForeignBody), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func hookRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// hookExpectedScript is the frozen pre-push script spelled out here instead of
// rendered by the production helper, so the bytes are genuinely pinned: a
// changed line, quote, or exit code fails this test.
func hookExpectedScript(binary, repo, receipt string) string {
	return "#!/bin/sh\n" +
		hookMarkerLine + "\n" +
		"# Installed by `ocr hook install --gate pre-push`; remove it with\n" +
		"# `ocr hook uninstall --gate pre-push`.\n" +
		"OCR_BIN='" + binary + "'\n" +
		"OCR_REPO='" + repo + "'\n" +
		"OCR_RECEIPT='" + receipt + "'\n" +
		"\n" +
		"if [ ! -x \"$OCR_BIN\" ]; then\n" +
		"\techo \"ocr gate is unavailable at $OCR_BIN\" >&2\n" +
		"\texit 13\n" +
		"fi\n" +
		"\n" +
		"exec \"$OCR_BIN\" gate --receipt \"$OCR_RECEIPT\" --repo \"$OCR_REPO\"\n"
}

// TestHookInstallWritesExecutableScript pins the whole script, the executable
// bit, and the repository resolution: --repo, the default current directory, and
// a subdirectory of the repository all write the repository's own hook.
func TestHookInstallWritesExecutableScript(t *testing.T) {
	tests := []struct {
		name string
		opts func(t *testing.T, repo string) hookInstallOptions
	}{
		{
			name: "explicit repository",
			opts: func(t *testing.T, repo string) hookInstallOptions {
				return hookInstallOptsFor(repo, hookNewReceipt(t))
			},
		},
		{
			name: "default repository is the current directory",
			opts: func(t *testing.T, repo string) hookInstallOptions {
				t.Chdir(repo)
				return hookInstallOptions{gate: hookGatePrePush, receiptPath: hookNewReceipt(t)}
			},
		},
		{
			name: "subdirectory resolves to the repository",
			opts: func(t *testing.T, repo string) hookInstallOptions {
				sub := filepath.Join(repo, "src")
				if err := os.Mkdir(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				return hookInstallOptsFor(sub, hookNewReceipt(t))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := hookTestRepo(t)
			opts := tt.opts(t, repo)
			var out bytes.Buffer
			if err := runHookInstall(opts, hookTestBinary, &out); err != nil {
				t.Fatalf("install: %v", err)
			}

			receipt, err := filepath.Abs(opts.receiptPath)
			if err != nil {
				t.Fatal(err)
			}
			hookPath := hookPathOf(repo)
			if got, want := hookRead(t, hookPath), hookExpectedScript(hookTestBinary, repo, receipt); got != want {
				t.Errorf("hook script = %q, want %q", got, want)
			}

			info, err := os.Stat(hookPath)
			if err != nil {
				t.Fatal(err)
			}
			if !info.Mode().IsRegular() {
				t.Errorf("hook mode = %v, want a regular file", info.Mode())
			}
			if got := info.Mode().Perm(); got != 0o755 {
				t.Errorf("hook permissions = %o, want 755", got)
			}
			if !strings.Contains(out.String(), hookPath) {
				t.Errorf("install output %q does not name %s", out.String(), hookPath)
			}
		})
	}
}

// TestHookInstallReplacesAnOCRHook covers idempotency: a second install over the
// installer's own hook succeeds, refreshes the stored receipt, and leaves no
// backup behind.
func TestHookInstallReplacesAnOCRHook(t *testing.T) {
	repo := hookTestRepo(t)
	first := hookNewReceipt(t)
	second := hookNewReceipt(t)

	if err := runHookInstall(hookInstallOptsFor(repo, first), hookTestBinary, &bytes.Buffer{}); err != nil {
		t.Fatalf("first install: %v", err)
	}
	// A reinstall must restore the executable bit as well as the script: writing
	// over an existing file keeps its mode.
	if err := os.Chmod(hookPathOf(repo), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runHookInstall(hookInstallOptsFor(repo, second), hookTestBinary, &bytes.Buffer{}); err != nil {
		t.Fatalf("reinstall over an ocr hook: %v", err)
	}

	if got, want := hookRead(t, hookPathOf(repo)), hookExpectedScript(hookTestBinary, repo, second); got != want {
		t.Errorf("reinstalled script = %q, want %q", got, want)
	}
	if info, err := os.Stat(hookPathOf(repo)); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("reinstalled hook permissions = %o, want 755", got)
	}
	if _, err := os.Stat(hookPathOf(repo) + hookBackupSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reinstalling an ocr hook created a backup (stat err = %v)", err)
	}
}

// TestHookInstallRefusesForeignHook covers the refusal: a hook the installer did
// not write stays untouched, no backup is made, and the operator is told how to
// proceed.
func TestHookInstallRefusesForeignHook(t *testing.T) {
	repo := hookTestRepo(t)
	hookPath := hookWriteForeign(t, repo)

	err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
	if code := gateExitCode(t, err); code != hookExitUsage {
		t.Fatalf("exit code = %d, want %d (err = %v)", code, hookExitUsage, err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("refusal %q does not mention --force", err)
	}
	if got := hookRead(t, hookPath); got != hookForeignBody {
		t.Errorf("foreign hook was modified: %q", got)
	}
	if _, statErr := os.Stat(hookPath + hookBackupSuffix); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("refused install created a backup (stat err = %v)", statErr)
	}
}

// TestHookInstallForceKeepsTheFirstBackup covers --force: the foreign hook is
// replaced, its contents are kept next to it, and a later forced install does not
// clobber that first copy.
func TestHookInstallForceKeepsTheFirstBackup(t *testing.T) {
	repo := hookTestRepo(t)
	hookPath := hookWriteForeign(t, repo)
	opts := hookInstallOptsFor(repo, hookNewReceipt(t))
	opts.force = true

	if err := runHookInstall(opts, hookTestBinary, &bytes.Buffer{}); err != nil {
		t.Fatalf("forced install: %v", err)
	}
	receipt, err := filepath.Abs(opts.receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hookRead(t, hookPath), hookExpectedScript(hookTestBinary, repo, receipt); got != want {
		t.Errorf("forced script = %q, want %q", got, want)
	}
	backup := hookPath + hookBackupSuffix
	if got := hookRead(t, backup); got != hookForeignBody {
		t.Errorf("backup = %q, want %q", got, hookForeignBody)
	}

	// A second foreign hook installed by the team must not overwrite the copy of
	// the first one: --force keeps a backup once, not a history of them.
	secondForeign := "#!/bin/sh\necho second team hook\n"
	if writeErr := os.WriteFile(hookPath, []byte(secondForeign), 0o755); writeErr != nil {
		t.Fatal(writeErr)
	}
	if err := runHookInstall(opts, hookTestBinary, &bytes.Buffer{}); err != nil {
		t.Fatalf("second forced install: %v", err)
	}
	if got := hookRead(t, backup); got != hookForeignBody {
		t.Errorf("backup was overwritten by a later forced install: %q", got)
	}
}

// TestHookInstallRequiresReceipt covers the missing-receipt contract: the
// operator is sent to `ocr review --receipt`, nothing is written, and the exit
// code is the gate's environment code.
func TestHookInstallRequiresReceipt(t *testing.T) {
	repo := hookTestRepo(t)
	err := runHookInstall(hookInstallOptions{gate: hookGatePrePush, repoDir: repo}, hookTestBinary, &bytes.Buffer{})
	if code := gateExitCode(t, err); code != gateExitEnvironment {
		t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
	}
	if !strings.Contains(err.Error(), "ocr review --receipt") {
		t.Errorf("error %q does not tell the operator to run ocr review --receipt", err)
	}
	if _, statErr := os.Stat(hookPathOf(repo)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("install without a receipt still wrote a hook (stat err = %v)", statErr)
	}
}

// TestHookRepositoryErrors covers a --repo that git cannot use: the hook family
// is repository-scoped, so there is nothing to install and the failure is an
// environment error rather than a silent success.
func TestHookRepositoryErrors(t *testing.T) {
	notRepo := t.TempDir()
	err := runHookInstall(hookInstallOptsFor(notRepo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
	if code := gateExitCode(t, err); code != gateExitEnvironment {
		t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("error %q does not name the repository problem", err)
	}

	missing := filepath.Join(notRepo, "absent")
	if err := runHookUninstall(hookUninstallOptions{gate: hookGatePrePush, repoDir: missing}, &bytes.Buffer{}); gateExitCode(t, err) != gateExitEnvironment {
		t.Errorf("uninstall in a missing directory did not report an environment error: %v", err)
	}
}

// TestHookGateFlagOnlyAcceptsPrePush covers the frozen --gate surface: pre-push
// is the only accepted value, and anything else, including an empty value, is a
// usage error for both subcommands.
func TestHookGateFlagOnlyAcceptsPrePush(t *testing.T) {
	tests := []struct {
		gate string
		want int
	}{
		{gate: "", want: hookExitUsage},
		{gate: "pre-commit", want: hookExitUsage},
		{gate: "PRE-PUSH", want: hookExitUsage},
		{gate: " pre-push", want: hookExitUsage},
		{gate: hookGatePrePush, want: 0},
	}

	for _, tt := range tests {
		t.Run("gate "+tt.gate, func(t *testing.T) {
			repo := hookTestRepo(t)
			opts := hookInstallOptsFor(repo, hookNewReceipt(t))
			opts.gate = tt.gate
			if code := gateExitCode(t, runHookInstall(opts, hookTestBinary, &bytes.Buffer{})); code != tt.want {
				t.Fatalf("install --gate %q exit code = %d, want %d", tt.gate, code, tt.want)
			}

			uninstall := hookUninstallOptions{gate: tt.gate, repoDir: repo}
			if code := gateExitCode(t, runHookUninstall(uninstall, &bytes.Buffer{})); code != tt.want {
				t.Fatalf("uninstall --gate %q exit code = %d, want %d", tt.gate, code, tt.want)
			}
		})
	}
}

// TestHookUninstall covers the three uninstall outcomes: remove the installer's
// hook, leave a missing hook alone, and refuse a hook somebody else wrote.
func TestHookUninstall(t *testing.T) {
	tests := []struct {
		name       string
		prepare    func(t *testing.T, repo string) string
		want       int
		wantExists bool
		wantNote   string
	}{
		{
			name: "removes an ocr hook",
			prepare: func(t *testing.T, repo string) string {
				if err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{}); err != nil {
					t.Fatalf("install: %v", err)
				}
				return hookPathOf(repo)
			},
			want:       0,
			wantExists: false,
			wantNote:   "removed",
		},
		{
			name: "missing hook is a no-op",
			prepare: func(t *testing.T, repo string) string {
				return hookPathOf(repo)
			},
			want:       0,
			wantExists: false,
			wantNote:   "no ocr pre-push hook",
		},
		{
			name: "refuses a foreign hook",
			prepare: func(t *testing.T, repo string) string {
				return hookWriteForeign(t, repo)
			},
			want:       hookExitUsage,
			wantExists: true,
			wantNote:   "refusing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := hookTestRepo(t)
			hookPath := tt.prepare(t, repo)

			var out bytes.Buffer
			err := runHookUninstall(hookUninstallOptions{gate: hookGatePrePush, repoDir: repo}, &out)
			if code := gateExitCode(t, err); code != tt.want {
				t.Fatalf("exit code = %d, want %d (err = %v)", code, tt.want, err)
			}
			if !strings.Contains(out.String(), tt.wantNote) && (err == nil || !strings.Contains(err.Error(), tt.wantNote)) {
				t.Errorf("outcome %q / %v does not mention %q", out.String(), err, tt.wantNote)
			}

			_, statErr := os.Stat(hookPath)
			if tt.wantExists && statErr != nil {
				t.Errorf("hook was removed although uninstall must keep it: %v", statErr)
			}
			if !tt.wantExists && !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("hook still exists after uninstall (stat err = %v)", statErr)
			}
		})
	}
}

// TestHookScriptRunsGateFromAnyDirectory executes the installed script, so the
// shebang, the absolute paths captured at install time, the argument order, and
// the propagating exit code are all observed rather than assumed.
func TestHookScriptRunsGateFromAnyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a POSIX sh script")
	}

	tests := []struct {
		name string
		dir  func(t *testing.T, repo string) string
	}{
		{name: "from outside the repository", dir: func(t *testing.T, repo string) string { return t.TempDir() }},
		{name: "from the repository root", dir: func(t *testing.T, repo string) string { return repo }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := hookTestRepo(t)
			bin := filepath.Join(t.TempDir(), "ocr")
			fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OCR_TEST_ARGS\"\nexit 10\n"
			if err := os.WriteFile(bin, []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			receipt := hookNewReceipt(t)
			if err := runHookInstall(hookInstallOptsFor(repo, receipt), bin, &bytes.Buffer{}); err != nil {
				t.Fatalf("install: %v", err)
			}

			argsFile := filepath.Join(t.TempDir(), "args.txt")
			cmd := exec.Command(hookPathOf(repo))
			cmd.Dir = tt.dir(t, repo)
			cmd.Env = append(os.Environ(), "OCR_TEST_ARGS="+argsFile)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != gateExitFindings {
				t.Fatalf("hook exit = %v, want the gate's %d (stderr: %s)", err, gateExitFindings, stderr.String())
			}
			wantArgs := strings.Join([]string{"gate", "--receipt", receipt, "--repo", repo}, "\n") + "\n"
			if got := hookRead(t, argsFile); got != wantArgs {
				t.Errorf("gate arguments = %q, want %q", got, wantArgs)
			}
		})
	}
}

// TestHookScriptFailsClosedWhenGateIsUnavailable covers the other half of the
// contract: a missing binary is an environment failure (13), never a pass that
// would let the delivery skip the gate.
func TestHookScriptFailsClosedWhenGateIsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a POSIX sh script")
	}

	repo := hookTestRepo(t)
	missing := filepath.Join(t.TempDir(), "missing-ocr")
	if err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), missing, &bytes.Buffer{}); err != nil {
		t.Fatalf("install: %v", err)
	}

	cmd := exec.Command(hookPathOf(repo))
	cmd.Dir = t.TempDir()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != gateExitEnvironment {
		t.Fatalf("hook exit = %v, want %d (stderr: %s)", err, gateExitEnvironment, stderr.String())
	}
	if !strings.Contains(stderr.String(), "unavailable") {
		t.Errorf("hook stderr %q does not explain the missing gate", stderr.String())
	}
}

// TestHookCommandFreezesFlagSurface pins the exact flags S8 froze, so a new or
// renamed flag is a failing test rather than a silent surface change.
func TestHookCommandFreezesFlagSurface(t *testing.T) {
	install := map[string]string{}
	hookInstallCmd.Flags().VisitAll(func(flag *pflag.Flag) { install[flag.Name] = flag.DefValue })
	wantInstall := map[string]string{
		"gate":    "",
		"repo":    "",
		"receipt": "",
		"force":   "false",
	}
	if len(install) != len(wantInstall) {
		t.Errorf("hook install flags = %v, want exactly %v", install, wantInstall)
	}
	for name, def := range wantInstall {
		if install[name] != def {
			t.Errorf("hook install --%s default = %q, want %q", name, install[name], def)
		}
	}
	for name := range install {
		if _, ok := wantInstall[name]; !ok {
			t.Errorf("unexpected hook install flag --%s", name)
		}
	}

	uninstall := map[string]string{}
	hookUninstallCmd.Flags().VisitAll(func(flag *pflag.Flag) { uninstall[flag.Name] = flag.DefValue })
	wantUninstall := map[string]string{"gate": "", "repo": ""}
	if len(uninstall) != len(wantUninstall) {
		t.Errorf("hook uninstall flags = %v, want exactly %v", uninstall, wantUninstall)
	}
	for name, def := range wantUninstall {
		if uninstall[name] != def {
			t.Errorf("hook uninstall --%s default = %q, want %q", name, uninstall[name], def)
		}
	}
	for name := range uninstall {
		if _, ok := wantUninstall[name]; !ok {
			t.Errorf("unexpected hook uninstall flag --%s", name)
		}
	}

	for _, path := range [][]string{{"hook"}, {"hook", "install"}, {"hook", "uninstall"}} {
		if _, _, err := rootCmd.Find(path); err != nil {
			t.Errorf("ocr %s is not registered on the root command: %v", strings.Join(path, " "), err)
		}
	}
}

// TestHookHelpStatesGatePrecedence covers the documentation side of S8: when RDD
// is enabled its publication gate wins, so the OCR hook must not be installed.
func TestHookHelpStatesGatePrecedence(t *testing.T) {
	help := hookCmd.Long + "\n" + hookInstallCmd.Long
	for _, want := range []string{"RDD", "must not be installed"} {
		if !strings.Contains(help, want) {
			t.Errorf("hook help does not state %q", want)
		}
	}
	if !strings.Contains(hookInstallCmd.Use, "--gate") {
		t.Errorf("hook install usage %q does not show --gate", hookInstallCmd.Use)
	}
}

// TestHookProcessExitCodes proves the usage (2) and environment (13) codes reach
// the process status, which unit tests of processExitCode alone cannot show, and
// that a real `ocr hook install` writes a hook.
func TestHookProcessExitCodes(t *testing.T) {
	if os.Getenv("OCR_TEST_HOOK_EXIT") == "1" {
		rootCmd.SetArgs(os.Args[3:])
		os.Exit(run())
	}

	repo := hookTestRepo(t)
	foreignRepo := t.TempDir()
	hookTestGit(t, foreignRepo, "init", "-q", "-b", "main")
	hookWriteForeign(t, foreignRepo)
	installRepo := hookTestRepo(t)
	receipt := hookNewReceipt(t)

	tests := []struct {
		name string
		args []string
		want int
	}{
		{"unsupported gate", []string{"hook", "install", "--gate", "pre-commit", "--repo", repo}, hookExitUsage},
		{"missing gate", []string{"hook", "install", "--repo", repo}, hookExitUsage},
		{"missing receipt", []string{"hook", "install", "--gate", "pre-push", "--repo", repo}, gateExitEnvironment},
		{"uninstall missing hook", []string{"hook", "uninstall", "--gate", "pre-push", "--repo", repo}, 0},
		{"uninstall foreign hook", []string{"hook", "uninstall", "--gate", "pre-push", "--repo", foreignRepo}, hookExitUsage},
		{"install", []string{"hook", "install", "--gate", "pre-push", "--repo", installRepo, "--receipt", receipt}, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHookProcessExitCodes$", "--")
			cmd.Args = append(cmd.Args, tt.args...)
			cmd.Env = append(os.Environ(), "OCR_TEST_HOOK_EXIT=1", "OCR_HOME="+t.TempDir(),
				"OCR_NO_UPDATE=1", "OCR_ENABLE_TELEMETRY=0")
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil {
				t.Fatalf("hook subprocess did not run: %v\n%s", err, output)
			}
			if got := cmd.ProcessState.ExitCode(); got != tt.want {
				t.Fatalf("exit code = %d, want %d; output:\n%s", got, tt.want, output)
			}
			if tt.want != 0 {
				return
			}
			if _, statErr := os.Stat(filepath.Join(installRepo, ".git", "hooks", hookGatePrePush)); statErr != nil && tt.name == "install" {
				t.Errorf("install subprocess wrote no hook: %v", statErr)
			}
		})
	}
}

// TestHookInstallInBareRepository covers the one repository shape that has no
// work tree, and therefore no hooks directory a push would run.
func TestHookInstallInBareRepository(t *testing.T) {
	repo := t.TempDir()
	hookTestGit(t, repo, "init", "--bare", "-q")

	err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
	if code := gateExitCode(t, err); code != gateExitEnvironment {
		t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
	}
	if !strings.Contains(err.Error(), "without a work tree") {
		t.Errorf("error %q does not explain the bare repository", err)
	}
}

// TestHookFileErrors covers the filesystem refusals: a pre-push that is not a
// readable file, a hooks directory that cannot be written, and a hook that cannot
// be removed. Each fails closed as an environment error instead of claiming a
// hook exists or is gone.
func TestHookFileErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not enforced the same way on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("permission failures are not observable as root")
	}

	t.Run("install refuses a pre-push it cannot read", func(t *testing.T) {
		repo := hookTestRepo(t)
		if err := os.Mkdir(hookPathOf(repo), 0o755); err != nil {
			t.Fatal(err)
		}
		err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "read") {
			t.Errorf("error %q does not name the read failure", err)
		}
	})

	t.Run("uninstall refuses a pre-push it cannot read", func(t *testing.T) {
		repo := hookTestRepo(t)
		if err := os.Mkdir(hookPathOf(repo), 0o755); err != nil {
			t.Fatal(err)
		}
		err := runHookUninstall(hookUninstallOptions{gate: hookGatePrePush, repoDir: repo}, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "read") {
			t.Errorf("error %q does not name the read failure", err)
		}
	})

	t.Run("install reports an unwritable hooks directory", func(t *testing.T) {
		repo := hookTestRepo(t)
		hookLockHooksDir(t, repo)
		err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "write") {
			t.Errorf("error %q does not name the write failure", err)
		}
	})

	t.Run("forced install reports an unwritable backup", func(t *testing.T) {
		repo := hookTestRepo(t)
		hookWriteForeign(t, repo)
		hookLockHooksDir(t, repo)
		opts := hookInstallOptsFor(repo, hookNewReceipt(t))
		opts.force = true
		err := runHookInstall(opts, hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "back up") {
			t.Errorf("error %q does not name the backup failure", err)
		}
	})

	t.Run("uninstall reports an unwritable hooks directory", func(t *testing.T) {
		repo := hookTestRepo(t)
		if err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{}); err != nil {
			t.Fatalf("install: %v", err)
		}
		hookLockHooksDir(t, repo)
		err := runHookUninstall(hookUninstallOptions{gate: hookGatePrePush, repoDir: repo}, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "remove") {
			t.Errorf("error %q does not name the remove failure", err)
		}
	})
}

// TestHookInstallRefusesSymlinks covers the repository-scoped boundary: a hook
// file or hooks directory that is a symlink leads wherever it points, so the
// install must refuse instead of reading, writing, or chmod-ing a target outside
// the selected repository.
func TestHookInstallRefusesSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege Windows does not grant by default")
	}

	t.Run("hook file is a symlink to a file outside the repository", func(t *testing.T) {
		repo := hookTestRepo(t)
		outside := filepath.Join(t.TempDir(), "target")
		// The target already holds an ocr-managed hook, so only the link itself can
		// explain a refusal: a plain install would replace such a file.
		settled := hookExpectedScript(hookTestBinary, repo, "settled.receipt.json")
		if err := os.WriteFile(outside, []byte(settled), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(hookPathOf(repo)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, hookPathOf(repo)); err != nil {
			t.Fatal(err)
		}

		err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "symlink") {
			t.Errorf("error %q does not name the symlink", err)
		}
		if got := hookRead(t, outside); got != settled {
			t.Errorf("install followed the symlink and rewrote its target: %q", got)
		}
	})

	t.Run("hook file is a dangling symlink", func(t *testing.T) {
		repo := hookTestRepo(t)
		outside := filepath.Join(t.TempDir(), "missing-target")
		if err := os.MkdirAll(filepath.Dir(hookPathOf(repo)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, hookPathOf(repo)); err != nil {
			t.Fatal(err)
		}

		err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "symlink") {
			t.Errorf("error %q does not name the symlink", err)
		}
		if _, statErr := os.Lstat(outside); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("install created %s through the dangling symlink", outside)
		}
	})

	t.Run("hooks directory is a symlink outside the repository", func(t *testing.T) {
		repo := hookTestRepo(t)
		hooksDir := filepath.Join(repo, ".git", "hooks")
		outsideDir := t.TempDir()
		if err := os.RemoveAll(hooksDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, hooksDir); err != nil {
			t.Fatal(err)
		}

		err := runHookInstall(hookInstallOptsFor(repo, hookNewReceipt(t)), hookTestBinary, &bytes.Buffer{})
		if code := gateExitCode(t, err); code != gateExitEnvironment {
			t.Fatalf("exit code = %d, want %d (err = %v)", code, gateExitEnvironment, err)
		}
		if !strings.Contains(err.Error(), "symlink") {
			t.Errorf("error %q does not name the symlink", err)
		}
		if _, statErr := os.Lstat(filepath.Join(outsideDir, hookGatePrePush)); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("install wrote the hook outside the repository")
		}
	})
}

// hookLockHooksDir makes .git/hooks read-only for the rest of the test, then
// restores it so the temporary repository can be cleaned up.
func hookLockHooksDir(t *testing.T, repo string) {
	t.Helper()
	dir := filepath.Join(repo, ".git", "hooks")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}
