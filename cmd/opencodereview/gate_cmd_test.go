// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/session"
	"github.com/spf13/pflag"
)

// gateTestNow is the injected clock every gate case starts from. Freshness is
// exercised by moving the receipt timestamp, never by sleeping.
var gateTestNow = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// gateJSON mirrors the ocr.gate-result/v1 document the gate must emit. Declaring
// it here keeps the production struct from drifting away from the frozen
// contract silently: a renamed or missing field fails the decode assertion.
type gateJSON struct {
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

// gateReceiptSpec is the signed receipt a case starts from: every fact the gate
// checks, plus the reported metadata it must never recompute.
type gateReceiptSpec struct {
	mode       string
	verdict    session.TerminalState
	findings   []model.LlmComment
	base       string
	head       string
	exactRange string
	artifact   string
	at         time.Time
}

// gateFixture is one temporary repository plus a signed receipt in a temporary
// OCR_HOME, so no case shares state with another.
type gateFixture struct {
	repo        string
	base        string
	head        string
	receiptPath string
	at          time.Time
	opts        gateOptions
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	t.Setenv("OCR_HOME", t.TempDir())
	repo := gateTestRepo(t)
	f := &gateFixture{
		repo:        repo,
		base:        gitSHA(t, repo, "HEAD~1"),
		head:        gitSHA(t, repo, "HEAD"),
		receiptPath: filepath.Join(t.TempDir(), "review.receipt.json"),
		at:          gateTestNow,
	}
	f.write(t, f.spec())
	f.opts = gateOptions{
		receiptPath: f.receiptPath,
		repoDir:     repo,
		to:          gateDefaultTo,
		maxAge:      gateDefaultMaxAge,
		failOn:      gateDefaultThreshold,
		format:      gateFormatJSON,
	}
	return f
}

// gateTestRepo builds a two-commit repository: base is HEAD~1 and head is HEAD.
func gateTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	retryTestGit(t, repo, "init", "-q", "-b", "main")
	gateWriteFile(t, filepath.Join(repo, "a.go"), "package p\n\nfunc a() int { return 1 }\n")
	retryTestGit(t, repo, "add", "a.go")
	retryTestGit(t, repo, "commit", "-q", "-m", "base")
	gateWriteFile(t, filepath.Join(repo, "a.go"), "package p\n\nfunc a() int { return 2 }\n")
	retryTestGit(t, repo, "add", "a.go")
	retryTestGit(t, repo, "commit", "-q", "-m", "change")
	return repo
}

func gateWriteFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *gateFixture) spec() gateReceiptSpec {
	return gateReceiptSpec{
		mode:       session.InputModeRange,
		verdict:    session.StateComplete,
		base:       f.base,
		head:       f.head,
		exactRange: f.base + ".." + f.head,
		artifact:   "artifact-sha",
		at:         f.at,
	}
}

// rewrite re-signs the receipt after mutate changes one attested fact, so every
// case reads a document signed by the key its own OCR_HOME holds.
func (f *gateFixture) rewrite(t *testing.T, mutate func(*gateReceiptSpec)) *session.Receipt {
	t.Helper()
	spec := f.spec()
	mutate(&spec)
	return f.write(t, spec)
}

func (f *gateFixture) write(t *testing.T, spec gateReceiptSpec) *session.Receipt {
	t.Helper()
	manifest := &session.RunManifest{
		SchemaVersion: session.ManifestSchemaVersion,
		RunID:         "run-gate",
		Operation:     session.OperationReview,
		TerminalState: spec.verdict,
		Repository:    session.ManifestRepository{IdentitySHA256: "repository-sha"},
		Input: session.ManifestInput{
			Mode:                 spec.mode,
			ResolvedBase:         spec.base,
			ResolvedHead:         spec.head,
			ExactRange:           spec.exactRange,
			SourceArtifactSHA256: spec.artifact,
		},
		Execution: session.ManifestExecution{
			Provider:         "anthropic",
			Model:            "claude-test",
			RuleConfigSHA256: "rules-sha",
		},
	}
	receipt, err := session.NewReceipt(manifest, spec.findings, "gate background", spec.at)
	if err != nil {
		t.Fatalf("NewReceipt: %v", err)
	}
	key, err := session.LoadOrCreateGateKey()
	if err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	if err := receipt.Sign(key); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := session.WriteReceiptFile(f.receiptPath, &receipt); err != nil {
		t.Fatalf("WriteReceiptFile: %v", err)
	}
	return &receipt
}

// reSign edits the written document after the fact and signs it again, so a case
// can attest a value NewReceipt always formats itself.
func (f *gateFixture) reSign(t *testing.T, mutate func(*session.Receipt)) {
	t.Helper()
	receipt, err := session.LoadReceiptFile(f.receiptPath)
	if err != nil {
		t.Fatalf("LoadReceiptFile: %v", err)
	}
	mutate(receipt)
	key, err := session.LoadGateKey()
	if err != nil {
		t.Fatalf("LoadGateKey: %v", err)
	}
	if err := receipt.Sign(key); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := session.WriteReceiptFile(f.receiptPath, receipt); err != nil {
		t.Fatalf("WriteReceiptFile: %v", err)
	}
}

func gateFinding(severity, content string) model.LlmComment {
	return model.LlmComment{
		Path:      "a.go",
		Content:   content,
		StartLine: 1,
		EndLine:   2,
		Category:  "bug",
		Severity:  severity,
	}
}

// runGateCase runs the gate with the injected clock and reports its exit code.
func runGateCase(t *testing.T, opts gateOptions, now time.Time) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := runGate(opts, &out, &errOut, func() time.Time { return now })
	return out.String(), errOut.String(), gateExitCode(t, err)
}

func gateExitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var coded interface{ ExitCode() int }
	if !errors.As(err, &coded) {
		t.Fatalf("gate error %v carries no exit code", err)
	}
	return coded.ExitCode()
}

// TestGateExitCodes covers every frozen exit code and every validation stage:
// 11 for no usable approval, 12 for a receipt that does not bind to the
// candidate, 13 for an environment or configuration error, 10 for a finding at
// or above the threshold, and 0 otherwise.
func TestGateExitCodes(t *testing.T) {
	tests := []struct {
		name         string
		prepare      func(t *testing.T, f *gateFixture)
		wantCode     int
		wantResult   string
		wantReason   string
		wantFindings int
		wantWarning  bool
		wantText     bool
	}{
		{
			name:       "pass",
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above",
		},
		{
			name: "finding below the threshold does not block",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("medium", "tidy up")}
				})
			},
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above",
		},
		{
			name: "critical finding blocks",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantReason:   "1 finding at or above high",
			wantFindings: 1,
		},
		{
			name: "high finding blocks at the default threshold",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("high", "leaked handle")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantReason:   "1 finding at or above high",
			wantFindings: 1,
		},
		{
			name: "fail-on low blocks a low finding",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.failOn = "low"
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("low", "naming")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantReason:   "1 finding at or above low",
			wantFindings: 1,
		},
		{
			name: "fail-on critical ignores a medium finding",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.failOn = "critical"
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("medium", "tidy up")}
				})
			},
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above critical",
		},
		{
			name: "fail-on critical blocks a critical finding",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.failOn = "critical"
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantReason:   "1 finding at or above critical",
			wantFindings: 1,
		},
		{
			name: "missing severity counts as high",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("", "unlabelled finding")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantFindings: 1,
		},
		{
			name: "undocumented severity counts as high",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("blocker", "invented vocabulary")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantFindings: 1,
		},
		{
			name: "no receipt flag is no usable approval",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.receiptPath = ""
			},
			wantCode:   gateExitUnusable,
			wantResult: gateResultUnverified,
			wantReason: "no receipt was supplied",
		},
		{
			name: "missing receipt file is no usable approval",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.receiptPath = filepath.Join(t.TempDir(), "absent.json")
			},
			wantCode:   gateExitUnusable,
			wantResult: gateResultUnverified,
			wantReason: "no receipt at",
		},
		{
			name: "partial verdict is no usable approval",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) { s.verdict = session.StatePartial })
			},
			wantCode:   gateExitUnusable,
			wantResult: gateResultUnverified,
			wantReason: "not complete",
		},
		{
			name: "failed verdict is no usable approval",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.verdict = session.StateFailed
					s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
				})
			},
			wantCode:   gateExitUnusable,
			wantResult: gateResultUnverified,
			wantReason: "not complete",
		},
		{
			name: "head mismatch does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) { s.head = f.base })
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "does not match",
		},
		{
			name: "base that is not an ancestor does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				orphan := gateOrphanCommit(t, f.repo)
				f.rewrite(t, func(s *gateReceiptSpec) { s.base = orphan })
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "not an ancestor",
		},
		{
			name: "findings edited after signing do not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				receipt := f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
				})
				if len(receipt.Findings) != 1 {
					t.Fatalf("signed receipt findings = %+v, want the reviewed finding", receipt.Findings)
				}
				receipt.Findings[0].Severity = "low"
				if err := session.WriteReceiptFile(f.receiptPath, receipt); err != nil {
					t.Fatalf("rewrite receipt: %v", err)
				}
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "signature",
		},
		{
			name: "unparsable receipt does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				gateWriteFile(t, f.receiptPath, "{")
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "not valid JSON",
		},
		{
			name: "receipt dated in the future does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) { s.at = gateTestNow.Add(time.Hour) })
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "future",
		},
		{
			name: "receipt older than max-age does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) { s.at = gateTestNow.Add(-169 * time.Hour) })
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "older than",
		},
		{
			name: "max-age zero disables freshness",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.maxAge = "0"
				f.rewrite(t, func(s *gateReceiptSpec) { s.at = gateTestNow.Add(-100000 * time.Hour) })
			},
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above",
		},
		{
			name: "receipt inside max-age binds",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) { s.at = gateTestNow.Add(-100 * time.Hour) })
			},
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above",
		},
		{
			name: "unreadable receipt is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("permission-based read failure is not observable here")
				}
				if err := os.Chmod(f.receiptPath, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(f.receiptPath, 0o600) })
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "read receipt",
		},
		{
			name: "unusable gate key is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				keyPath := gateKeyPath(t)
				if err := os.Remove(keyPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(keyPath, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "gate key",
		},
		{
			name: "missing gate key leaves the receipt unverifiable",
			prepare: func(t *testing.T, f *gateFixture) {
				if err := os.Remove(gateKeyPath(t)); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "no gate key",
		},
		{
			name: "repo that is not a git repository is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.repoDir = t.TempDir()
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "not a git repository",
		},
		{
			name: "unsupported fail-on is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.failOn = "blocker"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "--fail-on",
		},
		{
			name: "unsupported format is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.format = "yaml"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "--format",
			wantText:   true,
		},
		{
			name: "invalid max-age is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.maxAge = "soon"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "--max-age",
		},
		{
			name: "to that does not resolve is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.to = "no-such-ref"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "--to",
		},
		{
			name: "base that git cannot resolve is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.base = strings.Repeat("0", 40)
				})
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "cannot test whether",
		},
		{
			name: "negative max-age is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.maxAge = "-1h"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "is negative",
		},
		{
			name: "repo that does not exist is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.repoDir = filepath.Join(t.TempDir(), "absent")
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "stat",
		},
		{
			name: "broken git metadata is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				broken := t.TempDir()
				gateWriteFile(t, filepath.Join(broken, ".git"), "garbage\n")
				f.opts.repoDir = broken
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "cannot determine whether",
		},
		{
			name: "to that looks like a flag is a configuration error",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.to = "-x"
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "must not start with",
		},
		{
			name: "unusable OCR_HOME is an environment error",
			prepare: func(t *testing.T, f *gateFixture) {
				t.Setenv("OCR_HOME", "relative/path")
			},
			wantCode:   gateExitEnvironment,
			wantResult: gateResultError,
			wantReason: "gate key",
		},
		{
			name: "receipt timestamp that is not RFC3339 does not bind",
			prepare: func(t *testing.T, f *gateFixture) {
				f.reSign(t, func(r *session.Receipt) { r.Timestamp = "yesterday" })
			},
			wantCode:   gateExitMismatch,
			wantResult: gateResultInvalid,
			wantReason: "RFC3339",
		},
		{
			name: "allow-unverified converts a missing receipt",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.allowUnverified = true
				f.opts.receiptPath = filepath.Join(t.TempDir(), "absent.json")
			},
			wantCode:    0,
			wantResult:  gateResultUnverified,
			wantReason:  "no receipt at",
			wantWarning: true,
		},
		{
			name: "allow-unverified converts a head mismatch",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.allowUnverified = true
				f.rewrite(t, func(s *gateReceiptSpec) { s.head = f.base })
			},
			wantCode:    0,
			wantResult:  gateResultUnverified,
			wantReason:  "does not match",
			wantWarning: true,
		},
		{
			name: "allow-unverified never bypasses a blocking finding",
			prepare: func(t *testing.T, f *gateFixture) {
				f.opts.allowUnverified = true
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
				})
			},
			wantCode:     gateExitFindings,
			wantResult:   gateResultBlocked,
			wantReason:   "1 finding at or above high",
			wantFindings: 1,
		},
		{
			name: "commit receipt without a base binds",
			prepare: func(t *testing.T, f *gateFixture) {
				f.rewrite(t, func(s *gateReceiptSpec) {
					s.mode = session.InputModeCommit
					s.base = ""
					s.exactRange = ""
				})
			},
			wantCode:   0,
			wantResult: gateResultPass,
			wantReason: "no finding at or above",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newGateFixture(t)
			if tt.prepare != nil {
				tt.prepare(t, f)
			}
			stdout, stderr, code := runGateCase(t, f.opts, gateTestNow)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, tt.wantCode, stdout, stderr)
			}
			if tt.wantWarning {
				if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, "unverified") {
					t.Errorf("stderr = %q, want an unverified warning from --allow-unverified", stderr)
				}
			} else if strings.Contains(stderr, "warning:") {
				t.Errorf("stderr = %q, want no warning without a converted result", stderr)
			}
			if tt.wantText {
				if !strings.Contains(stdout, tt.wantResult) {
					t.Errorf("text report does not name result %q:\n%s", tt.wantResult, stdout)
				}
				return
			}
			var doc gateJSON
			if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
				t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout)
			}
			if doc.Schema != gateSchemaVersion {
				t.Errorf("schema = %q, want %q", doc.Schema, gateSchemaVersion)
			}
			if doc.Result != tt.wantResult {
				t.Errorf("result = %q, want %q", doc.Result, tt.wantResult)
			}
			if !strings.Contains(doc.Reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to contain %q", doc.Reason, tt.wantReason)
			}
			if len(doc.Findings) != tt.wantFindings {
				t.Errorf("findings = %+v, want %d at or above the threshold", doc.Findings, tt.wantFindings)
			}
			if doc.ReceiptPath != f.opts.receiptPath {
				t.Errorf("receipt_path = %q, want %q", doc.ReceiptPath, f.opts.receiptPath)
			}
			if doc.Threshold != f.opts.failOn {
				t.Errorf("threshold = %q, want %q", doc.Threshold, f.opts.failOn)
			}
			if doc.MaxAge != f.opts.maxAge {
				t.Errorf("max_age = %q, want %q", doc.MaxAge, f.opts.maxAge)
			}
		})
	}
}

// gateKeyPath resolves the key of the fixture's OCR_HOME.
func gateKeyPath(t *testing.T) string {
	t.Helper()
	path, err := session.GateKeyPath()
	if err != nil {
		t.Fatalf("GateKeyPath: %v", err)
	}
	return path
}

// gateOrphanCommit adds a root commit unrelated to main, so its SHA is provably
// not an ancestor of HEAD.
func gateOrphanCommit(t *testing.T, repo string) string {
	t.Helper()
	retryTestGit(t, repo, "checkout", "-q", "--orphan", "side")
	gateWriteFile(t, filepath.Join(repo, "side.go"), "package p\n\nfunc side() int { return 1 }\n")
	retryTestGit(t, repo, "add", "side.go")
	retryTestGit(t, repo, "commit", "-q", "-m", "side")
	orphan := gitSHA(t, repo, "HEAD")
	gateRestoreMain(t, repo)
	return orphan
}

func gateRestoreMain(t *testing.T, repo string) {
	t.Helper()
	retryTestGit(t, repo, "checkout", "-q", "main")
}

// TestGateJSONSchema pins the exact document shape, including that a clean run
// reports an empty findings array rather than null.
func TestGateJSONSchema(t *testing.T) {
	f := newGateFixture(t)
	stdout, _, code := runGateCase(t, f.opts, gateTestNow)
	if code != gateExitPass {
		t.Fatalf("exit code = %d, want %d", code, gateExitPass)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		t.Fatalf("unmarshal gate json: %v\n%s", err, stdout)
	}
	want := []string{
		"schema", "result", "receipt_path", "base", "head", "exact_range",
		"source_artifact_sha256", "threshold", "max_age", "findings", "reason",
	}
	if len(raw) != len(want) {
		t.Errorf("gate document keys = %v, want exactly %v", raw, want)
	}
	for _, key := range want {
		if _, ok := raw[key]; !ok {
			t.Errorf("gate document is missing key %q", key)
		}
	}
	if got := string(raw["findings"]); got != "[]" {
		t.Errorf("findings = %s, want an empty array", got)
	}
	var schema struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(stdout), &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Schema != gateSchemaVersion {
		t.Errorf("schema = %q, want %q", schema.Schema, gateSchemaVersion)
	}
}

// TestGateReportsAttestedMetadataVerbatim pins S7's rule that
// source_artifact_sha256 and exact_range travel as attested metadata: the gate
// reports what the receipt says and never compares it with local state.
func TestGateReportsAttestedMetadataVerbatim(t *testing.T) {
	f := newGateFixture(t)
	f.rewrite(t, func(s *gateReceiptSpec) {
		s.exactRange = "not a real range at all"
		s.artifact = "0000000000000000000000000000000000000000000000000000000000000000"
	})
	stdout, _, code := runGateCase(t, f.opts, gateTestNow)
	if code != gateExitPass {
		t.Fatalf("exit code = %d, want %d: unattested metadata must not be compared\n%s", code, gateExitPass, stdout)
	}
	var doc gateJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal gate json: %v\n%s", err, stdout)
	}
	if doc.Base != f.base || doc.Head != f.head {
		t.Errorf("base/head = %q/%q, want the attested %q/%q", doc.Base, doc.Head, f.base, f.head)
	}
	if doc.ExactRange != "not a real range at all" {
		t.Errorf("exact_range = %q, want the attested value reported verbatim", doc.ExactRange)
	}
	if doc.SourceArtifactSHA256 != "0000000000000000000000000000000000000000000000000000000000000000" {
		t.Errorf("source_artifact_sha256 = %q, want the attested value reported verbatim", doc.SourceArtifactSHA256)
	}
}

// TestGateReportsOnlyFindingsAtOrAboveThreshold pins the findings filter: the
// document carries the blocking subset in receipt order, never the whole set.
func TestGateReportsOnlyFindingsAtOrAboveThreshold(t *testing.T) {
	f := newGateFixture(t)
	f.opts.failOn = "medium"
	f.rewrite(t, func(s *gateReceiptSpec) {
		s.findings = []model.LlmComment{
			gateFinding("critical", "unsafe dereference"),
			gateFinding("low", "naming"),
			gateFinding("medium", "leaked handle"),
		}
	})
	stdout, _, code := runGateCase(t, f.opts, gateTestNow)
	if code != gateExitFindings {
		t.Fatalf("exit code = %d, want %d\n%s", code, gateExitFindings, stdout)
	}
	var doc gateJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal gate json: %v\n%s", err, stdout)
	}
	if len(doc.Findings) != 2 {
		t.Fatalf("findings = %+v, want the two at or above medium", doc.Findings)
	}
	if doc.Findings[0].Content != "unsafe dereference" || doc.Findings[1].Content != "leaked handle" {
		t.Errorf("findings = %+v, want the blocking subset in receipt order", doc.Findings)
	}
}

// TestGateTextFormatReportsTheSameFacts covers the default format: prose that
// carries the same facts the JSON document reports.
func TestGateTextFormatReportsTheSameFacts(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		f := newGateFixture(t)
		f.opts.format = gateFormatText
		stdout, stderr, code := runGateCase(t, f.opts, gateTestNow)
		if code != gateExitPass {
			t.Fatalf("exit code = %d, want %d\n%s\n%s", code, gateExitPass, stdout, stderr)
		}
		for _, want := range []string{
			gateResultPass, f.receiptPath, f.base, f.head, f.base + ".." + f.head,
			"artifact-sha", gateDefaultThreshold, gateDefaultMaxAge, "verified",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("text report is missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("blocked", func(t *testing.T) {
		f := newGateFixture(t)
		f.opts.format = gateFormatText
		f.rewrite(t, func(s *gateReceiptSpec) {
			s.findings = []model.LlmComment{gateFinding("critical", "unsafe dereference")}
		})
		stdout, _, code := runGateCase(t, f.opts, gateTestNow)
		if code != gateExitFindings {
			t.Fatalf("exit code = %d, want %d\n%s", code, gateExitFindings, stdout)
		}
		for _, want := range []string{gateResultBlocked, "a.go", "critical", "unsafe dereference", "1 finding at or above high"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("text report is missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("unknown severity is reported as high", func(t *testing.T) {
		f := newGateFixture(t)
		f.opts.format = gateFormatText
		f.rewrite(t, func(s *gateReceiptSpec) {
			s.findings = []model.LlmComment{gateFinding("", "unlabelled finding")}
		})
		stdout, _, code := runGateCase(t, f.opts, gateTestNow)
		if code != gateExitFindings {
			t.Fatalf("exit code = %d, want %d\n%s", code, gateExitFindings, stdout)
		}
		if !strings.Contains(stdout, "[high]") {
			t.Errorf("text report does not report the applied severity as high:\n%s", stdout)
		}
	})
}

// TestGateNeverCreatesTheGateKey pins that verifying a receipt cannot seed a
// key: a key this process invents could not have signed the receipt it checks.
func TestGateNeverCreatesTheGateKey(t *testing.T) {
	f := newGateFixture(t)
	keyPath := gateKeyPath(t)
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	_, _, code := runGateCase(t, f.opts, gateTestNow)
	if code != gateExitMismatch {
		t.Fatalf("exit code = %d, want %d", code, gateExitMismatch)
	}
	if _, err := os.Lstat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gate created a gate key while verifying a receipt: %v", err)
	}
}

// TestGateWriteFailureIsAnEnvironmentError covers the one path where the gate
// cannot report at all: a failing output stream is an environment error, never a
// silent success.
func TestGateWriteFailureIsAnEnvironmentError(t *testing.T) {
	f := newGateFixture(t)
	err := runGate(f.opts, &failingWriter{err: errors.New("stream closed")}, &bytes.Buffer{}, func() time.Time { return gateTestNow })
	if code := gateExitCode(t, err); code != gateExitEnvironment {
		t.Fatalf("exit code = %d, want %d", code, gateExitEnvironment)
	}
}

// codedNonGateError implements ExitCode without being a gate outcome, so a
// plain consumer of the interface would mistake it for a gate result.
type codedNonGateError struct{ code int }

func (e codedNonGateError) Error() string { return "child failed" }

func (e codedNonGateError) ExitCode() int { return e.code }

// TestProcessExitCodeMapsGateCodes covers S6 at the process boundary: only a
// gate outcome leaves the 0/1 contract every other command keeps.
func TestProcessExitCodeMapsGateCodes(t *testing.T) {
	if os.Getenv("OCR_TEST_PROCESS_EXIT_CHILD") == "1" {
		os.Exit(7)
	}

	// A failing child process is how an exec or git failure reaches
	// processExitCode, wrapped so the original error stays in the chain.
	child := exec.Command(os.Args[0], "-test.run=^TestProcessExitCodeMapsGateCodes$")
	child.Env = append(os.Environ(), "OCR_TEST_PROCESS_EXIT_CHILD=1")
	childErr := child.Run()
	var exitErr *exec.ExitError
	if !errors.As(childErr, &exitErr) {
		t.Fatalf("child process did not fail with an exit status: %v", childErr)
	}

	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "no error", err: nil, want: 0},
		{name: "ordinary error keeps one", err: errors.New("review failed"), want: 1},
		{name: "wrapped child exit status keeps one", err: fmt.Errorf("git merge-base: %w", exitErr), want: 1},
		{name: "wrapped non-gate exit code keeps one", err: fmt.Errorf("review failed: %w", codedNonGateError{code: 42}), want: 1},
		{name: "pass", err: &gateExitError{code: gateExitPass, reason: "ok"}, want: 0},
		{name: "findings", err: &gateExitError{code: gateExitFindings, reason: "blocked"}, want: 10},
		{name: "no usable approval", err: &gateExitError{code: gateExitUnusable, reason: "none"}, want: 11},
		{name: "mismatch", err: &gateExitError{code: gateExitMismatch, reason: "mismatch"}, want: 12},
		{name: "environment", err: &gateExitError{code: gateExitEnvironment, reason: "boom"}, want: 13},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := processExitCode(tt.err); got != tt.want {
				t.Errorf("processExitCode(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

// TestReviewKeepsZeroOrOneExitCodes covers S6: the gate's codes belong to that
// verb alone, so a review failure still maps to 1.
func TestReviewKeepsZeroOrOneExitCodes(t *testing.T) {
	failing := runReview([]string{"--repo", t.TempDir()})
	if failing == nil {
		t.Fatal("review accepted a directory that is not a git repository")
	}
	if code := processExitCode(failing); code != 1 {
		t.Errorf("review failure exit code = %d, want 1", code)
	}
}

// TestGateProcessExitCodes proves the frozen codes actually reach the process
// status, which a unit test of processExitCode alone cannot show: only cobra,
// main and os.Exit together decide what a caller sees.
func TestGateProcessExitCodes(t *testing.T) {
	if os.Getenv("OCR_TEST_GATE_EXIT") == "1" {
		rootCmd.SetArgs(os.Args[3:])
		os.Exit(run())
	}

	home := t.TempDir()
	absent := filepath.Join(home, "absent.json")
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"missing receipt", []string{"gate", "--receipt", absent}, 11},
		{"missing receipt allowed", []string{"gate", "--receipt", absent, "--allow-unverified"}, 0},
		{"unsupported fail-on", []string{"gate", "--receipt", absent, "--fail-on", "blocker"}, 13},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestGateProcessExitCodes$", "--")
			cmd.Args = append(cmd.Args, tt.args...)
			cmd.Env = append(os.Environ(), "OCR_TEST_GATE_EXIT=1", "OCR_HOME="+home,
				"OCR_NO_UPDATE=1", "OCR_ENABLE_TELEMETRY=0")
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil {
				t.Fatalf("gate subprocess did not run: %v\n%s", err, output)
			}
			if got := cmd.ProcessState.ExitCode(); got != tt.want {
				t.Fatalf("exit code = %d, want %d; output:\n%s", got, tt.want, output)
			}
		})
	}
}

// TestGateCommandFreezesFlagSurface pins the exact flag set S7 froze, so a new or
// renamed flag is a failing test rather than a silent surface change.
func TestGateCommandFreezesFlagSurface(t *testing.T) {
	got := map[string]string{}
	gateCmd.Flags().VisitAll(func(flag *pflag.Flag) { got[flag.Name] = flag.DefValue })
	want := map[string]string{
		"receipt":          "",
		"repo":             "",
		"to":               gateDefaultTo,
		"max-age":          gateDefaultMaxAge,
		"fail-on":          gateDefaultThreshold,
		"allow-unverified": "false",
		"format":           gateDefaultFormat,
	}
	if len(got) != len(want) {
		t.Errorf("gate flags = %v, want exactly %v", got, want)
	}
	for name, def := range want {
		if got[name] != def {
			t.Errorf("--%s default = %q, want %q", name, got[name], def)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected gate flag --%s", name)
		}
	}
	if _, _, err := rootCmd.Find([]string{"gate"}); err != nil {
		t.Errorf("ocr gate is not registered on the root command: %v", err)
	}
}
