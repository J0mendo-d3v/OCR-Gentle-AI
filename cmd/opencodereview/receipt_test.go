// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/open-code-review/internal/session"
)

// TestReviewReceiptForFrozenCandidates covers the two receiptable input modes:
// both freeze their endpoints to resolved SHAs before the review runs.
func TestReviewReceiptForFrozenCandidates(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"range", []string{"--from", "HEAD~1", "--to", "HEAD"}},
		{"commit", []string{"--commit", "HEAD"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			startFakeLLM(t, newFakeLLM())
			repo := retryTestRepo(t)
			retryTestGit(t, repo, "remote", "add", "origin", "https://example.test/acme/repo.git")
			ocrHome := t.TempDir()
			t.Setenv("OCR_HOME", ocrHome)
			receiptPath := filepath.Join(t.TempDir(), "review.receipt.json")

			args := append([]string{
				"--repo", repo,
				"--format", "json",
				"--audience", "agent",
				"--receipt", receiptPath,
			}, tc.args...)
			var runErr error
			out := captureStdout(t, func() {
				runErr = runReview(args)
			})
			if runErr != nil {
				t.Fatalf("review failed: %v", runErr)
			}

			var payload jsonOutput
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("unmarshal review json: %v\n%s", err, out)
			}
			if payload.SchemaVersion != reviewSchemaVersion {
				t.Errorf("schema_version = %q, want %q", payload.SchemaVersion, reviewSchemaVersion)
			}
			if payload.Replayable == nil || !*payload.Replayable {
				t.Errorf("replayable = %v, want true for a frozen %s candidate", payload.Replayable, tc.name)
			}
			manifest := payload.Manifest
			if manifest == nil {
				t.Fatalf("review json has no run manifest: %s", out)
			}
			if got := manifest.Input.Mode; got != tc.name {
				t.Errorf("manifest input mode = %q, want %q", got, tc.name)
			}

			head := gitSHA(t, repo, "HEAD")
			base := gitSHA(t, repo, "HEAD~1")

			data, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatalf("read receipt: %v", err)
			}
			var receipt session.Receipt
			if err := json.Unmarshal(data, &receipt); err != nil {
				t.Fatalf("unmarshal receipt: %v\n%s", err, data)
			}
			var document map[string]json.RawMessage
			if err := json.Unmarshal(data, &document); err != nil {
				t.Fatalf("unmarshal receipt document: %v\n%s", err, data)
			}
			if _, ok := document["findings"]; !ok {
				t.Errorf("receipt document has no findings field: %s", data)
			}
			if receipt.Findings == nil {
				t.Error("receipt findings decoded to null, want the findings array")
			}
			if receipt.FindingsSHA256 != session.FindingsSHA256(receipt.Findings) {
				t.Errorf("findings_sha256 = %q, want the digest of the embedded findings %q",
					receipt.FindingsSHA256, session.FindingsSHA256(receipt.Findings))
			}
			if receipt.SchemaVersion != session.ReceiptSchemaVersion {
				t.Errorf("receipt schema_version = %q, want %q", receipt.SchemaVersion, session.ReceiptSchemaVersion)
			}
			if receipt.Repository.IdentitySHA256 == "" || receipt.Repository.IdentitySHA256 != manifest.Repository.IdentitySHA256 {
				t.Errorf("repository identity = %q, want manifest value %q", receipt.Repository.IdentitySHA256, manifest.Repository.IdentitySHA256)
			}
			if receipt.ResolvedBase != base || receipt.ResolvedHead != head {
				t.Errorf("receipt endpoints = %q..%q, want %q..%q", receipt.ResolvedBase, receipt.ResolvedHead, base, head)
			}
			if receipt.ExactRange != base+".."+head {
				t.Errorf("exact_range = %q, want %q", receipt.ExactRange, base+".."+head)
			}
			if receipt.SourceArtifactSHA256 != manifest.Input.SourceArtifactSHA256 {
				t.Errorf("source_artifact_sha256 = %q, want manifest value %q", receipt.SourceArtifactSHA256, manifest.Input.SourceArtifactSHA256)
			}
			if receipt.RuleConfigSHA256 != manifest.Execution.RuleConfigSHA256 {
				t.Errorf("rule_config_sha256 = %q, want manifest value %q", receipt.RuleConfigSHA256, manifest.Execution.RuleConfigSHA256)
			}
			if receipt.Provider != manifest.Execution.Provider || receipt.Model != manifest.Execution.Model {
				t.Errorf("provider/model = %q/%q, want %q/%q",
					receipt.Provider, receipt.Model, manifest.Execution.Provider, manifest.Execution.Model)
			}
			if receipt.Verdict != string(manifest.TerminalState) {
				t.Errorf("verdict = %q, want %q", receipt.Verdict, manifest.TerminalState)
			}
			if receipt.FindingsSHA256 != session.FindingsSHA256(payload.Comments) {
				t.Errorf("findings_sha256 = %q, want digest of the published findings %q",
					receipt.FindingsSHA256, session.FindingsSHA256(payload.Comments))
			}
			if receipt.PromptInputSHA256 == "" {
				t.Error("receipt is missing prompt_input_sha256")
			}
			stamp, err := time.Parse(time.RFC3339, receipt.Timestamp)
			if err != nil {
				t.Fatalf("timestamp %q is not RFC3339: %v", receipt.Timestamp, err)
			}
			if age := time.Since(stamp); age < 0 || age > 10*time.Minute {
				t.Errorf("timestamp = %q, age = %s, want a fresh run timestamp", receipt.Timestamp, age)
			}
			if receipt.HMACSHA256 == "" {
				t.Error("receipt is missing hmac_sha256")
			}

			key, err := session.LoadOrCreateGateKey()
			if err != nil {
				t.Fatalf("LoadOrCreateGateKey: %v", err)
			}
			if err := receipt.Verify(key); err != nil {
				t.Errorf("receipt signature does not verify: %v", err)
			}
			keyPath := filepath.Join(ocrHome, session.GateKeyFile)
			info, err := os.Stat(keyPath)
			if err != nil {
				t.Fatalf("stat gate key: %v", err)
			}
			if got := info.Mode().Perm(); got != wantPrivateFileMode() {
				t.Errorf("gate key mode = %o, want 600", got)
			}
		})
	}
}

func TestWorkspaceReviewWritesNoReceiptAndReportsNotReplayable(t *testing.T) {
	startFakeLLM(t, newFakeLLM())
	repo := retryTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package p\n\nfunc a() int { return 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ocrHome := t.TempDir()
	t.Setenv("OCR_HOME", ocrHome)
	receiptPath := filepath.Join(t.TempDir(), "review.receipt.json")

	var runErr error
	out := captureStdout(t, func() {
		runErr = runReview([]string{
			"--repo", repo,
			"--format", "json",
			"--audience", "agent",
			"--receipt", receiptPath,
		})
	})
	if runErr != nil {
		t.Fatalf("workspace review failed: %v", runErr)
	}

	var payload jsonOutput
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("unmarshal review json: %v\n%s", err, out)
	}
	if payload.Replayable == nil || *payload.Replayable {
		t.Errorf("replayable = %v, want false for a workspace review", payload.Replayable)
	}
	if payload.Manifest == nil || payload.Manifest.Input.Mode != session.InputModeWorkspace {
		t.Errorf("manifest = %+v, want workspace input mode", payload.Manifest)
	}
	if _, err := os.Stat(receiptPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace review wrote a receipt at %s (stat err = %v)", receiptPath, err)
	}
	if _, err := os.Stat(filepath.Join(ocrHome, session.GateKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace review created the gate key (stat err = %v)", err)
	}
}

func TestReviewWithoutReceiptFlagStaysInert(t *testing.T) {
	startFakeLLM(t, newFakeLLM())
	repo := retryTestRepo(t)
	ocrHome := t.TempDir()
	t.Setenv("OCR_HOME", ocrHome)

	var runErr error
	out := captureStdout(t, func() {
		runErr = runReview([]string{
			"--repo", repo,
			"--from", "HEAD~1",
			"--to", "HEAD",
			"--format", "json",
			"--audience", "agent",
		})
	})
	if runErr != nil {
		t.Fatalf("review failed: %v", runErr)
	}
	var payload jsonOutput
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("unmarshal review json: %v\n%s", err, out)
	}
	if payload.Replayable == nil || !*payload.Replayable {
		t.Errorf("replayable = %v, want true for a frozen range candidate", payload.Replayable)
	}
	if _, err := os.Stat(filepath.Join(ocrHome, session.GateKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("review without --receipt created the gate key (stat err = %v)", err)
	}
}

// wantPrivateFileMode is the permission Go reports for a file written with
// 0600 on this platform. Windows has no POSIX bits and reports every writable
// file as 0666, so the Unix-only expectation is asserted on Unix only.
func wantPrivateFileMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o666
	}
	return 0o600
}

// TestReviewReceiptWriteFailurePublishesNoReview covers S6: the attestation is
// written and read back before any output, so an unwritable receipt path fails
// the run instead of leaving stdout with a review that has no attestation.
func TestReviewReceiptWriteFailurePublishesNoReview(t *testing.T) {
	startFakeLLM(t, newFakeLLM())
	repo := retryTestRepo(t)
	t.Setenv("OCR_HOME", t.TempDir())
	// A directory is a destination every platform refuses to rename a file onto.
	unwritable := t.TempDir()

	var runErr error
	out := captureStdout(t, func() {
		runErr = runReview([]string{
			"--repo", repo,
			"--from", "HEAD~1",
			"--to", "HEAD",
			"--format", "json",
			"--audience", "agent",
			"--receipt", unwritable,
		})
	})
	if runErr == nil {
		t.Fatal("review succeeded although the receipt could not be written")
	}
	if !strings.Contains(runErr.Error(), unwritable) {
		t.Errorf("error = %v, want it to name the receipt path %s", runErr, unwritable)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("stdout published a review that has no attestation: %s", out)
	}
	if entries, err := os.ReadDir(unwritable); err == nil && len(entries) != 0 {
		t.Errorf("failed receipt write left %d entries in %s", len(entries), unwritable)
	}
}

func gitSHA(t *testing.T, repo, rev string) string {
	t.Helper()
	out, err := runGitCmdStdout(repo, "rev-parse", rev)
	if err != nil {
		t.Fatalf("git rev-parse %s: %v", rev, err)
	}
	return strings.TrimSpace(string(out))
}

func TestWriteReviewReceiptBranches(t *testing.T) {
	t.Run("workspace without manifest stays inert", func(t *testing.T) {
		if err := writeReviewReceipt(reviewOptions{receiptPath: filepath.Join(t.TempDir(), "receipt.json")}, nil, nil); err != nil {
			t.Fatalf("workspace receipt request returned an error: %v", err)
		}
	})

	t.Run("frozen mode without manifest fails", func(t *testing.T) {
		opts := reviewOptions{receiptPath: filepath.Join(t.TempDir(), "receipt.json"), commit: "HEAD"}
		if err := writeReviewReceipt(opts, nil, nil); err == nil {
			t.Fatal("writeReviewReceipt succeeded without a run manifest")
		}
	})

	t.Run("manifest mode mismatch fails", func(t *testing.T) {
		manifest := receiptTestManifest(session.InputModeRange)
		opts := reviewOptions{receiptPath: filepath.Join(t.TempDir(), "receipt.json"), commit: "HEAD"}
		if err := writeReviewReceipt(opts, &manifest, nil); err == nil {
			t.Fatal("writeReviewReceipt accepted a manifest from another input mode")
		}
	})

	t.Run("incomplete manifest fails", func(t *testing.T) {
		manifest := receiptTestManifest(session.InputModeRange)
		manifest.Input.ResolvedHead = ""
		opts := reviewOptions{receiptPath: filepath.Join(t.TempDir(), "receipt.json"), from: "HEAD~1", to: "HEAD"}
		if err := writeReviewReceipt(opts, &manifest, nil); err == nil {
			t.Fatal("writeReviewReceipt accepted an incomplete manifest")
		}
	})

	t.Run("write failure is returned", func(t *testing.T) {
		t.Setenv("OCR_HOME", t.TempDir())
		manifest := receiptTestManifest(session.InputModeRange)
		opts := reviewOptions{receiptPath: t.TempDir(), from: "HEAD~1", to: "HEAD"}
		if err := writeReviewReceipt(opts, &manifest, nil); err == nil {
			t.Fatal("writeReviewReceipt succeeded when the receipt path is a directory")
		}
	})

	t.Run("key creation failure is returned", func(t *testing.T) {
		t.Setenv("OCR_HOME", "relative/path")
		manifest := receiptTestManifest(session.InputModeRange)
		opts := reviewOptions{receiptPath: filepath.Join(t.TempDir(), "receipt.json"), from: "HEAD~1", to: "HEAD"}
		if err := writeReviewReceipt(opts, &manifest, nil); err == nil {
			t.Fatal("writeReviewReceipt succeeded without a usable OCR_HOME")
		}
	})
}

func TestReviewReceiptRejectedWithPreview(t *testing.T) {
	if _, err := parseReviewFlags([]string{"--preview", "--receipt", "receipt.json"}); err == nil {
		t.Fatal("--receipt and --preview were accepted together")
	}
}

func receiptTestManifest(mode string) session.RunManifest {
	return session.RunManifest{
		SchemaVersion: session.ManifestSchemaVersion,
		RunID:         "run-receipt",
		Operation:     session.OperationReview,
		TerminalState: session.StateComplete,
		Repository:    session.ManifestRepository{IdentitySHA256: "repository-sha"},
		Input: session.ManifestInput{
			Mode:                 mode,
			ResolvedBase:         "base-sha",
			ResolvedHead:         "head-sha",
			ExactRange:           "base-sha..head-sha",
			SourceArtifactSHA256: "artifact-sha",
		},
		Execution: session.ManifestExecution{
			Provider:         "anthropic",
			Model:            "claude-test",
			RuleConfigSHA256: "rules-sha",
		},
	}
}
