// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/session"
	"github.com/spf13/cobra"
)

// gateSchemaVersion identifies the `ocr gate` result document.
const gateSchemaVersion = "ocr.gate-result/v1"

// Gate exit codes are frozen by S7 and belong to this verb alone. `review` keeps
// the process-wide 0/1 contract (S6); the only path from a gate code to the
// process status is gateExitError below.
const (
	gateExitPass        = 0
	gateExitFindings    = 10
	gateExitUnusable    = 11
	gateExitMismatch    = 12
	gateExitEnvironment = 13
)

// Gate result values reported in the JSON document.
const (
	gateResultPass       = "pass"
	gateResultBlocked    = "blocked"
	gateResultUnverified = "unverified"
	gateResultInvalid    = "invalid"
	gateResultError      = "error"
)

const (
	gateDefaultThreshold = "high"
	gateDefaultMaxAge    = "168h"
	gateDefaultFormat    = "text"
	gateDefaultTo        = "HEAD"
	gateFormatJSON       = "json"
	gateFormatText       = "text"
	gateUnknownSeverity  = "high"
)

// gateSeverityRank orders the documented severity vocabulary. A finding with no
// severity, or one outside it, ranks as high, so a receipt cannot drop below the
// threshold by misspelling or omitting the severity.
var gateSeverityRank = map[string]int{
	"critical": 4,
	"high":     3,
	"medium":   2,
	"low":      1,
}

type gateOptions struct {
	receiptPath     string
	repoDir         string
	to              string
	maxAge          string
	failOn          string
	allowUnverified bool
	format          string
}

// gateReport is the `ocr.gate-result/v1` document. base, head, exact_range and
// source_artifact_sha256 are the receipt's attested values, reported verbatim:
// the gate never recomputes them, because source_artifact_sha256 hashes the
// post-selection diff set and depends on inputs the receipt does not record.
type gateReport struct {
	Schema               string             `json:"schema"`
	Result               string             `json:"result"`
	ReceiptPath          string             `json:"receipt_path"`
	Base                 string             `json:"base"`
	Head                 string             `json:"head"`
	ExactRange           string             `json:"exact_range"`
	SourceArtifactSHA256 string             `json:"source_artifact_sha256"`
	Threshold            string             `json:"threshold"`
	MaxAge               string             `json:"max_age"`
	Findings             []model.LlmComment `json:"findings"`
	Reason               string             `json:"reason"`
}

// gateDecision is one validated outcome: the frozen exit code plus the result
// name and reason the report carries.
type gateDecision struct {
	code   int
	result string
	reason string
}

// gateExitError carries a frozen exit code out of cobra without giving every
// other command a new process contract. It started with the gate codes and also
// carries the hook family's usage and environment codes.
type gateExitError struct {
	code   int
	reason string
}

func (e *gateExitError) Error() string { return e.reason }

func (e *gateExitError) ExitCode() int { return e.code }

var gateOpts gateOptions

var gateCmd = &cobra.Command{
	Use:   "gate",
	Short: "Verify a review receipt against the candidate being delivered",
	Long: `Verify that an ocr.review-receipt/v1 receipt binds to the candidate being
delivered. File presence is never a pass: the receipt must be signed by the local
gate key, its verdict must be complete, its head must equal the commit --to
resolves to, its base must be an ancestor of that commit, and it must be fresh.

source_artifact_sha256 and exact_range travel as attested metadata. They are
reported, never recomputed: source_artifact_sha256 hashes the post-selection diff
set and depends on inputs the receipt does not record. The HMAC is what proves
the tool produced the receipt; no gate can prove the reviewer looked at
everything.

Findings at or above --fail-on block. A finding with no severity, or one outside
critical, high, medium, low, counts as high.`,
	Example: `  # Gate the candidate HEAD against the receipt a review wrote
  ocr gate --receipt .ocr/review.receipt.json

  # Fail only on critical findings, and report machine-readable
  ocr gate --receipt review.receipt.json --fail-on critical --format json

  # Warn instead of blocking on a missing or mismatched receipt
  ocr gate --receipt review.receipt.json --allow-unverified`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGate(gateOpts, os.Stdout, os.Stderr, time.Now)
	},
}

func init() {
	gateCmd.Flags().StringVar(&gateOpts.receiptPath, "receipt", "",
		"path to the ocr.review-receipt/v1 receipt to verify")
	gateCmd.Flags().StringVar(&gateOpts.repoDir, "repo", "",
		"root directory of the git repository (default: current dir)")
	gateCmd.Flags().StringVar(&gateOpts.to, "to", gateDefaultTo,
		"commit or ref being delivered; the receipt head must equal its resolved commit")
	gateCmd.Flags().StringVar(&gateOpts.maxAge, "max-age", gateDefaultMaxAge,
		"maximum receipt age as a Go duration, checked against the receipt timestamp (0 disables)")
	gateCmd.Flags().StringVar(&gateOpts.failOn, "fail-on", gateDefaultThreshold,
		"lowest severity that blocks: critical, high, medium, or low")
	gateCmd.Flags().BoolVar(&gateOpts.allowUnverified, "allow-unverified", false,
		"exit 0 with a warning instead of 11 or 12; findings at or above --fail-on still block")
	gateCmd.Flags().StringVar(&gateOpts.format, "format", gateDefaultFormat, "output format: text or json")
	gateCmd.RegisterFlagCompletionFunc("fail-on", completeEnum("critical", "high", "medium", "low"))
	gateCmd.RegisterFlagCompletionFunc("format", completeEnum("text", "json"))
}

// runGate validates the receipt, reports the outcome, and returns the frozen exit
// code as an error. --allow-unverified converts only 11 and 12, and the converted
// outcome is reported as unverified so a bypass is never mistaken for a pass.
func runGate(opts gateOptions, stdout, stderr io.Writer, now func() time.Time) error {
	report, decision := evaluateGate(opts, now)
	if opts.allowUnverified && (decision.code == gateExitUnusable || decision.code == gateExitMismatch) {
		fmt.Fprintf(stderr, "warning: gate result unverified (exit %d becomes 0 because of --allow-unverified): %s\n",
			decision.code, decision.reason)
		decision.code = gateExitPass
		decision.result = gateResultUnverified
	}

	report.Result = decision.result
	report.Reason = decision.reason
	if err := writeGateReport(stdout, opts.format, report); err != nil {
		return &gateExitError{code: gateExitEnvironment, reason: fmt.Sprintf("write gate result: %v", err)}
	}
	if decision.code == gateExitPass {
		return nil
	}
	return &gateExitError{code: decision.code, reason: decision.reason}
}

// evaluateGate applies the frozen validation order: unusable approval (11),
// binding and freshness (12), environment (13), and only then the severity
// threshold (10). Every decision reports the facts known when it was made.
func evaluateGate(opts gateOptions, now func() time.Time) (gateReport, gateDecision) {
	report := gateReport{
		Schema:      gateSchemaVersion,
		ReceiptPath: opts.receiptPath,
		Threshold:   opts.failOn,
		MaxAge:      opts.maxAge,
		Findings:    []model.LlmComment{},
	}

	if opts.format != gateFormatJSON && opts.format != gateFormatText {
		return report, gateDecisionFor(gateExitEnvironment,
			fmt.Sprintf("--format %q is not one of %s, %s", opts.format, gateFormatText, gateFormatJSON))
	}
	thresholdRank, known := gateSeverityRank[opts.failOn]
	if !known {
		return report, gateDecisionFor(gateExitEnvironment,
			fmt.Sprintf("--fail-on %q is not one of critical, high, medium, low", opts.failOn))
	}
	window, err := time.ParseDuration(opts.maxAge)
	if err != nil {
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("--max-age %q is not a duration: %v", opts.maxAge, err))
	}
	if window < 0 {
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("--max-age %q is negative", opts.maxAge))
	}

	if opts.receiptPath == "" {
		return report, gateDecisionFor(gateExitUnusable, "no receipt was supplied")
	}
	data, err := os.ReadFile(opts.receiptPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return report, gateDecisionFor(gateExitUnusable, fmt.Sprintf("no receipt at %s", opts.receiptPath))
		}
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("read receipt %s: %v", opts.receiptPath, err))
	}
	var receipt session.Receipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return report, gateDecisionFor(gateExitMismatch,
			fmt.Sprintf("receipt %s is not valid JSON: %v", opts.receiptPath, err))
	}
	report.Base = receipt.ResolvedBase
	report.Head = receipt.ResolvedHead
	report.ExactRange = receipt.ExactRange
	report.SourceArtifactSHA256 = receipt.SourceArtifactSHA256
	if receipt.Verdict != string(session.StateComplete) {
		return report, gateDecisionFor(gateExitUnusable,
			fmt.Sprintf("receipt verdict %q is not complete", receipt.Verdict))
	}

	// Verification never creates the key: a key this process invents could not
	// have signed the receipt under test, and seeding OCR_HOME here would make the
	// next run's failure look like a mismatch instead of a missing key.
	keyPath, err := session.GateKeyPath()
	if err != nil {
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("unusable gate key: %v", err))
	}
	key, err := session.LoadGateKey()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return report, gateDecisionFor(gateExitMismatch,
				fmt.Sprintf("no gate key at %s: the receipt signature cannot be verified", keyPath))
		}
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("unusable gate key %s: %v", keyPath, err))
	}
	if err := receipt.Verify(key); err != nil {
		return report, gateDecisionFor(gateExitMismatch, fmt.Sprintf("receipt signature does not verify: %v", err))
	}

	repoDir, err := absInputDir(opts.repoDir)
	if err != nil {
		return report, gateDecisionFor(gateExitEnvironment, err.Error())
	}
	isGit, probeErr := probeGitDir(repoDir)
	if probeErr != nil {
		return report, gateDecisionFor(gateExitEnvironment, probeErr.Error())
	}
	if !isGit {
		return report, gateDecisionFor(gateExitEnvironment, fmt.Sprintf("%s is not a git repository", repoDir))
	}

	to := opts.to
	candidate, err := gateResolveCommit(repoDir, to)
	if err != nil {
		return report, gateDecisionFor(gateExitEnvironment, err.Error())
	}
	if receipt.ResolvedHead != candidate {
		return report, gateDecisionFor(gateExitMismatch,
			fmt.Sprintf("receipt head %s does not match the candidate %s resolved from %q", receipt.ResolvedHead, candidate, to))
	}
	// A commit review of a root commit legitimately has no base, and then there is
	// no ancestry to check.
	if receipt.ResolvedBase != "" {
		ancestor, err := gateIsAncestor(repoDir, receipt.ResolvedBase, candidate)
		if err != nil {
			return report, gateDecisionFor(gateExitEnvironment, err.Error())
		}
		if !ancestor {
			return report, gateDecisionFor(gateExitMismatch,
				fmt.Sprintf("receipt base %s is not an ancestor of %s", receipt.ResolvedBase, candidate))
		}
	}

	stamp, err := time.Parse(time.RFC3339, receipt.Timestamp)
	if err != nil {
		return report, gateDecisionFor(gateExitMismatch,
			fmt.Sprintf("receipt timestamp %q is not an RFC3339 time", receipt.Timestamp))
	}
	at := now().UTC()
	if stamp.After(at) {
		return report, gateDecisionFor(gateExitMismatch, fmt.Sprintf("receipt timestamp %s is in the future", receipt.Timestamp))
	}
	if window > 0 {
		if age := at.Sub(stamp); age > window {
			return report, gateDecisionFor(gateExitMismatch,
				fmt.Sprintf("receipt is older than --max-age %s (age %s)", window, age.Round(time.Second)))
		}
	}

	blocking := make([]model.LlmComment, 0, len(receipt.Findings))
	for _, finding := range receipt.Findings {
		if gateSeverityRankOf(finding.Severity) >= thresholdRank {
			blocking = append(blocking, finding)
		}
	}
	if len(blocking) > 0 {
		report.Findings = blocking
		return report, gateDecisionFor(gateExitFindings, gateBlockingReason(len(blocking), opts.failOn))
	}
	return report, gateDecisionFor(gateExitPass,
		fmt.Sprintf("receipt verified for %s; no finding at or above %s", candidate, opts.failOn))
}

// gateDecisionFor derives the reported result from the frozen exit code, so the
// two can never disagree.
func gateDecisionFor(code int, reason string) gateDecision {
	result := gateResultError
	switch code {
	case gateExitPass:
		result = gateResultPass
	case gateExitFindings:
		result = gateResultBlocked
	case gateExitUnusable:
		result = gateResultUnverified
	case gateExitMismatch:
		result = gateResultInvalid
	}
	return gateDecision{code: code, result: result, reason: reason}
}

// gateSeverityRankOf ranks one finding's severity. The documented vocabulary is
// matched exactly: anything else, including an empty value, counts as high.
func gateSeverityRankOf(severity string) int {
	if rank, ok := gateSeverityRank[severity]; ok {
		return rank
	}
	return gateSeverityRank[gateUnknownSeverity]
}

func gateBlockingReason(count int, threshold string) string {
	if count == 1 {
		return "1 finding at or above " + threshold
	}
	return fmt.Sprintf("%d findings at or above %s", count, threshold)
}

// gateResolveCommit resolves the candidate ref to a commit. --to comes from the
// user rather than from the signed receipt, so it gets the same ref-option
// rejection as review (#112).
func gateResolveCommit(repoDir, ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("--to value %q is not a valid git ref: refs must not start with '-'", ref)
	}
	out, err := runGitCmdStdout(repoDir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("cannot resolve --to %q in %s", ref, repoDir)
	}
	return strings.TrimSpace(string(out)), nil
}

// gateIsAncestor reports whether ancestor is reachable from descendant. git
// answers "not an ancestor" with exit 1, so only that status is a false answer;
// any other failure is an environment error the gate must not read as a pass.
func gateIsAncestor(repoDir, ancestor, descendant string) (bool, error) {
	out, err := runGitCmd(repoDir, "merge-base", "--is-ancestor", "--end-of-options", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		detail = err.Error()
	}
	return false, fmt.Errorf("cannot test whether %s is an ancestor of %s: %s", ancestor, descendant, detail)
}

func writeGateReport(out io.Writer, format string, report gateReport) error {
	if format == gateFormatJSON {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		_, err = out.Write(data)
		return err
	}
	return writeGateText(out, report)
}

// writeGateText reports the same facts as the JSON document in prose.
func writeGateText(out io.Writer, report gateReport) error {
	var b strings.Builder
	row := func(label, value string) {
		fmt.Fprintf(&b, "%-24s%s\n", label+":", value)
	}
	row("result", report.Result)
	row("receipt", report.ReceiptPath)
	row("base", gateOrNone(report.Base))
	row("head", gateOrNone(report.Head))
	row("exact_range", gateOrNone(report.ExactRange))
	row("source_artifact_sha256", gateOrNone(report.SourceArtifactSHA256))
	row("threshold", report.Threshold)
	row("max_age", report.MaxAge)
	row("reason", report.Reason)
	if len(report.Findings) > 0 {
		fmt.Fprintf(&b, "findings at or above %s:\n", report.Threshold)
		for _, finding := range report.Findings {
			fmt.Fprintf(&b, "  %s:%d-%d [%s] %s\n",
				finding.Path, finding.StartLine, finding.EndLine, gateSeverityLabel(finding.Severity), finding.Content)
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func gateOrNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

// gateSeverityLabel shows the severity the gate applied, which is high for a
// finding that carries no documented severity.
func gateSeverityLabel(severity string) string {
	if _, ok := gateSeverityRank[severity]; ok {
		return severity
	}
	return gateUnknownSeverity
}
