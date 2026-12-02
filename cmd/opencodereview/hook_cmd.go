// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// The hook family is repository-scoped: it writes only inside the selected
// repository's hooks directory, so core.hooksPath and the global git config are
// never part of its state.
const (
	hookGatePrePush  = "pre-push"
	hookExitUsage    = 2
	hookMarkerLine   = "# ocr-managed-hook: gate pre-push"
	hookBackupSuffix = ".ocr-backup"
	hookScriptMode   = 0o755
)

type hookInstallOptions struct {
	gate        string
	repoDir     string
	receiptPath string
	force       bool
}

type hookUninstallOptions struct {
	gate    string
	repoDir string
}

var hookInstallOpts hookInstallOptions

var hookUninstallOpts hookUninstallOptions

var hookCmd = &cobra.Command{
	Use:   "hook",
	Short: "Install or remove the ocr gate hook in this repository",
	Long: `Install or remove the ocr gate hook in this repository.

The pre-push hook runs ` + "`ocr gate`" + ` against the candidate being pushed, so a
delivery cannot bypass the recorded review. It is not a wrapper: the hook
carries the repository path and the receipt path resolved when it was installed,
and it fails with the gate's own exit code when the gate cannot run.

Only the repository named by --repo (the current directory by default) is
touched. core.hooksPath and the global git config are never modified.

Gate precedence: when RDD (gentle-shell) is enabled, the RDD publication gate
wins and the OCR hook must not be installed.`,
}

var hookInstallCmd = &cobra.Command{
	Use:   "install --gate pre-push [--repo <dir>] [--receipt <path>] [--force]",
	Short: "Write the ocr gate pre-push hook into a repository",
	Long: `Write the ocr gate pre-push hook into the selected repository.

The receipt path is resolved and stored at install time, so the hook always runs
ocr gate against the receipt this install was given. Pass the path that
` + "`ocr review --receipt <path>`" + ` wrote; without --receipt the install fails,
because a hook with no receipt could only ever fail the delivery.

An existing hook that ocr did not write is preserved: the install refuses unless
--force is given, and then the original is kept next to it as pre-push.ocr-backup
(once: a later forced install does not overwrite that copy). Installing over an
ocr hook replaces it without error.

Gate precedence: when RDD (gentle-shell) is enabled, the RDD publication gate
wins and the OCR hook must not be installed.`,
	Example: `  # After a review wrote a receipt, gate every push to this repository
  ocr hook install --gate pre-push --receipt .ocr/review.receipt.json

  # Replace a hook the team installed by hand, keeping a backup
  ocr hook install --gate pre-push --receipt review.receipt.json --force`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		binary, err := os.Executable()
		if err != nil {
			return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("cannot locate the ocr executable: %v", err)}
		}
		return runHookInstall(hookInstallOpts, binary, os.Stdout)
	},
}

var hookUninstallCmd = &cobra.Command{
	Use:   "uninstall --gate pre-push [--repo <dir>]",
	Short: "Remove the ocr gate pre-push hook from a repository",
	Long: `Remove the ocr gate pre-push hook from the selected repository.

Only a hook that carries the ocr marker is removed; a hook somebody else wrote
is refused, so this never deletes work it did not create. Uninstalling in a
repository that has no hook at all succeeds and changes nothing.`,
	Example: `  ocr hook uninstall --gate pre-push
  ocr hook uninstall --gate pre-push --repo ../other-repo`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHookUninstall(hookUninstallOpts, os.Stdout)
	},
}

func init() {
	hookInstallCmd.Flags().StringVar(&hookInstallOpts.gate, "gate", "",
		"gate the hook enforces; only pre-push is supported")
	hookInstallCmd.Flags().StringVar(&hookInstallOpts.repoDir, "repo", "",
		"root directory of the git repository (default: current dir)")
	hookInstallCmd.Flags().StringVar(&hookInstallOpts.receiptPath, "receipt", "",
		"path to the ocr.review-receipt/v1 receipt the hook gates, resolved at install time")
	hookInstallCmd.Flags().BoolVar(&hookInstallOpts.force, "force", false,
		"replace a hook ocr did not write, keeping a .ocr-backup copy once")
	hookInstallCmd.RegisterFlagCompletionFunc("gate", completeEnum(hookGatePrePush))

	hookUninstallCmd.Flags().StringVar(&hookUninstallOpts.gate, "gate", "",
		"gate to remove; only pre-push is supported")
	hookUninstallCmd.Flags().StringVar(&hookUninstallOpts.repoDir, "repo", "",
		"root directory of the git repository (default: current dir)")
	hookUninstallCmd.RegisterFlagCompletionFunc("gate", completeEnum(hookGatePrePush))

	hookCmd.AddCommand(hookInstallCmd)
	hookCmd.AddCommand(hookUninstallCmd)
}

// runHookInstall writes the hook, refusing to touch a foreign one unless forced.
// The binary path is captured here, not resolved by the hook at run time, so a
// push never depends on the PATH the pushing process happens to have.
func runHookInstall(opts hookInstallOptions, ocrBinary string, out io.Writer) error {
	if err := validateHookGate("hook install", opts.gate); err != nil {
		return err
	}
	if opts.receiptPath == "" {
		return &gateExitError{code: gateExitEnvironment,
			reason: "hook install needs --receipt: run `ocr review --receipt <path>` first, then install the hook with that receipt path"}
	}
	receiptPath, err := filepath.Abs(opts.receiptPath)
	if err != nil {
		return &gateExitError{code: gateExitEnvironment,
			reason: fmt.Sprintf("resolve --receipt %q: %v", opts.receiptPath, err)}
	}
	repoRoot, hooksDir, err := resolveHookRepo(opts.repoDir)
	if err != nil {
		return err
	}

	hookPath := filepath.Join(hooksDir, hookGatePrePush)
	if err := hookRefuseSymlink("hooks directory", hooksDir); err != nil {
		return err
	}
	if err := hookRefuseSymlink("hook file", hookPath); err != nil {
		return err
	}
	existing, readErr := os.ReadFile(hookPath)
	switch {
	case readErr == nil:
		if !hookIsOCR(existing) {
			if !opts.force {
				return hookUsageError(fmt.Sprintf(
					"%s already exists and was not installed by ocr; re-run with --force to replace it (the original is kept at %s)",
					hookPath, hookPath+hookBackupSuffix))
			}
			if err := backupHook(hookPath, hookPath+hookBackupSuffix, existing); err != nil {
				return err
			}
		}
	case errors.Is(readErr, fs.ErrNotExist):
	default:
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("read %s: %v", hookPath, readErr)}
	}

	script := hookScript(ocrBinary, repoRoot, receiptPath)
	if err := os.WriteFile(hookPath, []byte(script), hookScriptMode); err != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("write %s: %v", hookPath, err)}
	}
	// WriteFile keeps the mode of a file that already exists, so an OCR hook that
	// lost its executable bit would stay unrunnable without this.
	if err := os.Chmod(hookPath, hookScriptMode); err != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("make %s executable: %v", hookPath, err)}
	}
	fmt.Fprintf(out, "installed %s\n", hookPath)
	return nil
}

// hookRefuseSymlink keeps the installer inside the repository. Resolving either
// the hooks directory or the hook file through a link would read, overwrite, or
// chmod a target the operator did not select, so a link is refused outright
// rather than followed.
func hookRefuseSymlink(label, path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("inspect %s %s: %v", label, path, err)}
	case info.Mode()&os.ModeSymlink != 0:
		return &gateExitError{code: gateExitEnvironment,
			reason: fmt.Sprintf("refusing to install the %s hook: the %s %s is a symlink, which can point outside the repository; remove the link and re-run the install",
				hookGatePrePush, label, path)}
	}
	return nil
}

// runHookUninstall removes only a hook that carries the installer's marker.
func runHookUninstall(opts hookUninstallOptions, out io.Writer) error {
	if err := validateHookGate("hook uninstall", opts.gate); err != nil {
		return err
	}
	_, hooksDir, err := resolveHookRepo(opts.repoDir)
	if err != nil {
		return err
	}

	hookPath := filepath.Join(hooksDir, hookGatePrePush)
	data, readErr := os.ReadFile(hookPath)
	if errors.Is(readErr, fs.ErrNotExist) {
		fmt.Fprintf(out, "no ocr pre-push hook at %s\n", hookPath)
		return nil
	}
	if readErr != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("read %s: %v", hookPath, readErr)}
	}
	if !hookIsOCR(data) {
		return hookUsageError(fmt.Sprintf(
			"refusing to remove %s: it does not carry the ocr marker %q", hookPath, hookMarkerLine))
	}
	if err := os.Remove(hookPath); err != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("remove %s: %v", hookPath, err)}
	}
	fmt.Fprintf(out, "removed %s\n", hookPath)
	return nil
}

// validateHookGate keeps the accepted --gate values to the one hook this slice
// ships. An unknown value is a usage error, never a silently ignored flag.
func validateHookGate(command, gate string) error {
	if gate == hookGatePrePush {
		return nil
	}
	if gate == "" {
		return hookUsageError(fmt.Sprintf("%s requires --gate %s; no other hook is supported", command, hookGatePrePush))
	}
	return hookUsageError(fmt.Sprintf("--gate %q is not supported: %s is the only hook ocr installs", gate, hookGatePrePush))
}

func hookUsageError(reason string) error {
	return &gateExitError{code: hookExitUsage, reason: reason}
}

// resolveHookRepo returns the repository root and its hooks directory. git
// answers with the hooks path, so a worktree or a subdirectory resolves to the
// same file the repository's own git would run.
func resolveHookRepo(repoDir string) (string, string, error) {
	absPath, err := absInputDir(repoDir)
	if err != nil {
		return "", "", &gateExitError{code: gateExitEnvironment, reason: err.Error()}
	}
	isGit, probeErr := probeGitDir(absPath)
	if probeErr != nil {
		return "", "", &gateExitError{code: gateExitEnvironment, reason: probeErr.Error()}
	}
	if !isGit {
		return "", "", &gateExitError{code: gateExitEnvironment,
			reason: fmt.Sprintf("%s is not a git repository", absPath)}
	}
	root, err := anchorToGitTopLevel(absPath)
	if err != nil {
		return "", "", &gateExitError{code: gateExitEnvironment, reason: err.Error()}
	}
	out, err := runGitCmdStdout(root, "rev-parse", "--git-path", "hooks")
	hooksDir := strings.TrimSpace(string(out))
	if err != nil || hooksDir == "" {
		detail := "git reported no hooks directory"
		if err != nil {
			detail = err.Error()
		}
		return "", "", &gateExitError{code: gateExitEnvironment,
			reason: fmt.Sprintf("resolve the hooks directory of %s: %s", root, detail)}
	}
	if !filepath.IsAbs(hooksDir) {
		hooksDir = filepath.Join(root, hooksDir)
	}
	return root, filepath.Clean(hooksDir), nil
}

// hookScript renders the hook. Every path is captured at install time and single
// quoted, so the script runs the same gate from any current directory.
func hookScript(ocrBinary, repoRoot, receiptPath string) string {
	return fmt.Sprintf(`#!/bin/sh
%s
# Installed by `+"`ocr hook install --gate pre-push`"+`; remove it with
# `+"`ocr hook uninstall --gate pre-push`"+`.
OCR_BIN=%s
OCR_REPO=%s
OCR_RECEIPT=%s

if [ ! -x "$OCR_BIN" ]; then
	echo "ocr gate is unavailable at $OCR_BIN" >&2
	exit %d
fi

exec "$OCR_BIN" gate --receipt "$OCR_RECEIPT" --repo "$OCR_REPO"
`, hookMarkerLine, shellQuote(ocrBinary), shellQuote(repoRoot), shellQuote(receiptPath), gateExitEnvironment)
}

// shellQuote single quotes a value for sh, escaping any quote it already holds.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// hookIsOCR matches the marker as a whole line, so a foreign hook that merely
// mentions the marker in its own text is still treated as foreign.
func hookIsOCR(data []byte) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == hookMarkerLine {
			return true
		}
	}
	return false
}

// backupHook keeps the first foreign hook it sees. A second forced install
// replaces the hook again but leaves the original copy in place.
func backupHook(source, backup string, data []byte) error {
	switch _, err := os.Stat(backup); {
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("inspect %s: %v", backup, err)}
	}
	if err := os.WriteFile(backup, data, hookScriptMode); err != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("back up %s: %v", source, err)}
	}
	return nil
}
