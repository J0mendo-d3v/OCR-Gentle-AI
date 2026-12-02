// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/open-code-review/internal/model"
)

// wantPrivateFileMode is the permission Go reports for a file written with
// 0600 on this platform. Windows has no POSIX bits and reports every writable
// file as 0666, so the Unix-only expectation is asserted on Unix only.
func wantPrivateFileMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o666
	}
	return 0o600
}

func receiptTestManifest(mode string) RunManifest {
	return RunManifest{
		SchemaVersion: ManifestSchemaVersion,
		RunID:         "run-receipt",
		Operation:     OperationReview,
		TerminalState: StateComplete,
		Repository:    ManifestRepository{IdentitySHA256: "repository-sha"},
		Input: ManifestInput{
			Mode:                 mode,
			ResolvedBase:         "base-sha",
			ResolvedHead:         "head-sha",
			ExactRange:           "base-sha..head-sha",
			SourceArtifactSHA256: "artifact-sha",
		},
		Execution: ManifestExecution{
			Provider:         "anthropic",
			Model:            "claude-test",
			RuleConfigSHA256: "rules-sha",
		},
	}
}

func TestNewReceiptFromManifest(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	findings := []model.LlmComment{{
		Path:      "a.go",
		Content:   "fix this",
		StartLine: 3,
		EndLine:   4,
		Category:  "bug",
		Severity:  "high",
	}}
	at := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)

	receipt, err := NewReceipt(&manifest, findings, "review background", at)
	if err != nil {
		t.Fatalf("NewReceipt: %v", err)
	}
	if receipt.SchemaVersion != ReceiptSchemaVersion {
		t.Errorf("schema_version = %q, want %q", receipt.SchemaVersion, ReceiptSchemaVersion)
	}
	if receipt.Repository != manifest.Repository {
		t.Errorf("repository = %+v, want %+v", receipt.Repository, manifest.Repository)
	}
	if receipt.ResolvedBase != manifest.Input.ResolvedBase ||
		receipt.ResolvedHead != manifest.Input.ResolvedHead ||
		receipt.ExactRange != manifest.Input.ExactRange {
		t.Errorf("resolved candidate = %+v, want %+v", receipt, manifest.Input)
	}
	if receipt.SourceArtifactSHA256 != manifest.Input.SourceArtifactSHA256 {
		t.Errorf("source_artifact_sha256 = %q, want %q", receipt.SourceArtifactSHA256, manifest.Input.SourceArtifactSHA256)
	}
	if receipt.RuleConfigSHA256 != manifest.Execution.RuleConfigSHA256 {
		t.Errorf("rule_config_sha256 = %q, want %q", receipt.RuleConfigSHA256, manifest.Execution.RuleConfigSHA256)
	}
	if receipt.Provider != manifest.Execution.Provider || receipt.Model != manifest.Execution.Model {
		t.Errorf("provider/model = %q/%q, want %q/%q", receipt.Provider, receipt.Model, manifest.Execution.Provider, manifest.Execution.Model)
	}
	if receipt.Verdict != string(manifest.TerminalState) {
		t.Errorf("verdict = %q, want %q", receipt.Verdict, manifest.TerminalState)
	}
	if receipt.FindingsSHA256 != FindingsSHA256(findings) {
		t.Errorf("findings_sha256 = %q, want %q", receipt.FindingsSHA256, FindingsSHA256(findings))
	}
	if receipt.PromptInputSHA256 == "" || receipt.PromptInputSHA256 == receipt.SourceArtifactSHA256 {
		t.Errorf("prompt_input_sha256 = %q, want an independent non-empty digest", receipt.PromptInputSHA256)
	}
	if receipt.Timestamp != "2026-08-07T12:00:00Z" {
		t.Errorf("timestamp = %q, want 2026-08-07T12:00:00Z", receipt.Timestamp)
	}
}

func TestNewReceiptPromptInputHashTracksBackground(t *testing.T) {
	manifest := receiptTestManifest(InputModeCommit)
	first, err := NewReceipt(&manifest, nil, "background one", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewReceipt(&manifest, nil, "background two", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if first.PromptInputSHA256 == second.PromptInputSHA256 {
		t.Error("prompt_input_sha256 did not change with the review background")
	}
}

func TestNewReceiptRejectsNonReceiptableInput(t *testing.T) {
	for _, mode := range []string{InputModeWorkspace, "", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			manifest := receiptTestManifest(mode)
			if _, err := NewReceipt(&manifest, nil, "", time.Now()); err == nil {
				t.Fatalf("NewReceipt(%q) succeeded, want an error", mode)
			}
		})
	}
}

func TestNewReceiptRejectsIncompleteManifest(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	manifest.Input.SourceArtifactSHA256 = ""
	if _, err := NewReceipt(&manifest, nil, "", time.Now()); err == nil {
		t.Fatal("NewReceipt succeeded without source_artifact_sha256")
	}
}

func TestFindingsSHA256IsOrderIndependent(t *testing.T) {
	first := model.LlmComment{Path: "a.go", Content: "first", StartLine: 1, EndLine: 1, Category: "bug", Severity: "high"}
	second := model.LlmComment{Path: "b.go", Content: "second", StartLine: 2, EndLine: 2, Category: "style", Severity: "low"}

	forward := FindingsSHA256([]model.LlmComment{first, second})
	reverse := FindingsSHA256([]model.LlmComment{second, first})
	if forward != reverse {
		t.Errorf("findings digest depends on input order: %q != %q", forward, reverse)
	}
	if forward == FindingsSHA256(nil) {
		t.Error("findings digest did not change when findings were added")
	}

	changed := second
	changed.Severity = "critical"
	if FindingsSHA256([]model.LlmComment{first, changed}) == forward {
		t.Error("findings digest did not change with severity")
	}
}

func TestReceiptSignAndVerify(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	key := bytes.Repeat([]byte{0x42}, gateKeySize)
	receipt, err := NewReceipt(&manifest, []model.LlmComment{{Path: "a.go", Content: "finding"}}, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := receipt.Verify(key); err == nil {
		t.Fatal("Verify accepted an unsigned receipt")
	}
	if err := receipt.Sign(key); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if receipt.HMACSHA256 == "" {
		t.Fatal("Sign left hmac_sha256 empty")
	}
	if err := receipt.Verify(key); err != nil {
		t.Fatalf("Verify rejected a valid receipt: %v", err)
	}

	tampered := receipt
	tampered.FindingsSHA256 = "different"
	if err := tampered.Verify(key); err == nil {
		t.Fatal("Verify accepted a receipt with a changed findings digest")
	}
	if err := receipt.Verify(bytes.Repeat([]byte{0x24}, gateKeySize)); err == nil {
		t.Fatal("Verify accepted a receipt signed with a different key")
	}
}

func TestLoadOrCreateGateKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)

	path, err := GateKeyPath()
	if err != nil {
		t.Fatalf("GateKeyPath: %v", err)
	}
	if path != filepath.Join(home, GateKeyFile) {
		t.Errorf("GateKeyPath = %q, want %q", path, filepath.Join(home, GateKeyFile))
	}

	first, err := LoadOrCreateGateKey()
	if err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	if len(first) != gateKeySize {
		t.Fatalf("gate key length = %d, want %d", len(first), gateKeySize)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat gate key: %v", err)
	}
	if got := info.Mode().Perm(); got != wantPrivateFileMode() {
		t.Errorf("gate key mode = %o, want 600", got)
	}

	second, err := LoadOrCreateGateKey()
	if err != nil {
		t.Fatalf("LoadOrCreateGateKey second call: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Error("LoadOrCreateGateKey created a different key on the second call")
	}
}

func TestLoadOrCreateGateKeyRejectsMalformedKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	path := filepath.Join(home, GateKeyFile)
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey accepted a malformed key")
	}
}

func TestWriteAndLoadReceiptFile(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := receipt.Sign(bytes.Repeat([]byte{0x11}, gateKeySize)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "review.receipt.json")
	if err := WriteReceiptFile(path, &receipt); err != nil {
		t.Fatalf("WriteReceiptFile: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal receipt bytes: %v", err)
	}
	wantKeys := []string{
		"schema_version", "repository", "resolved_base", "resolved_head", "exact_range",
		"source_artifact_sha256", "rule_config_sha256", "prompt_input_sha256",
		"provider", "model", "verdict", "findings", "findings_sha256", "timestamp", "hmac_sha256",
	}
	if len(raw) != len(wantKeys) {
		t.Errorf("receipt keys = %v, want exactly %v", raw, wantKeys)
	}
	for _, key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Errorf("receipt is missing key %q", key)
		}
	}
	var version struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		t.Fatal(err)
	}
	if version.SchemaVersion != ReceiptSchemaVersion {
		t.Errorf("schema_version = %q, want %q", version.SchemaVersion, ReceiptSchemaVersion)
	}

	loaded, err := LoadReceiptFile(path)
	if err != nil {
		t.Fatalf("LoadReceiptFile: %v", err)
	}
	if loaded.SchemaVersion != receipt.SchemaVersion || loaded.HMACSHA256 != receipt.HMACSHA256 ||
		loaded.FindingsSHA256 != receipt.FindingsSHA256 || loaded.Timestamp != receipt.Timestamp {
		t.Errorf("loaded receipt = %+v, want %+v", loaded, receipt)
	}
}

func TestLoadReceiptFileRejectsMissingFile(t *testing.T) {
	if _, err := LoadReceiptFile(filepath.Join(t.TempDir(), "absent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadReceiptFile error = %v, want os.ErrNotExist", err)
	}
}

func TestNewReceiptValidationBranches(t *testing.T) {
	if _, err := NewReceipt(nil, nil, "", time.Now()); err == nil {
		t.Fatal("NewReceipt accepted a nil manifest")
	}
	tests := []struct {
		name   string
		mutate func(*RunManifest)
	}{
		{"missing head", func(m *RunManifest) { m.Input.ResolvedHead = "" }},
		{"missing range base", func(m *RunManifest) { m.Input.ResolvedBase = "" }},
		{"missing rule hash", func(m *RunManifest) { m.Execution.RuleConfigSHA256 = "" }},
		{"missing model", func(m *RunManifest) { m.Execution.Model = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifest := receiptTestManifest(InputModeRange)
			tt.mutate(&manifest)
			if _, err := NewReceipt(&manifest, nil, "", time.Now()); err == nil {
				t.Fatalf("NewReceipt accepted %s", tt.name)
			}
		})
	}

	// A commit review may legitimately have no base (root commit) but still
	// needs a head, and a zero timestamp becomes the current run time.
	manifest := receiptTestManifest(InputModeCommit)
	manifest.Input.ResolvedBase = ""
	manifest.Input.ExactRange = ""
	receipt, err := NewReceipt(&manifest, nil, "", time.Time{})
	if err != nil {
		t.Fatalf("NewReceipt commit without base: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, receipt.Timestamp); err != nil {
		t.Errorf("zero timestamp was not replaced: %q (%v)", receipt.Timestamp, err)
	}
}

func TestReceiptSignAndVerifyRejectInvalidInput(t *testing.T) {
	var nilReceipt *Receipt
	if err := nilReceipt.Sign([]byte("key")); err == nil {
		t.Fatal("nil Receipt.Sign succeeded")
	}
	if err := nilReceipt.Verify([]byte("key")); err == nil {
		t.Fatal("nil Receipt.Verify succeeded")
	}
	receipt := &Receipt{}
	if err := receipt.Sign(nil); err == nil {
		t.Fatal("Sign accepted an empty key")
	}
	if err := receipt.Verify(nil); err == nil {
		t.Fatal("Verify accepted an empty key")
	}
	if err := receipt.Verify([]byte("key")); err == nil {
		t.Fatal("Verify accepted a receipt without hmac_sha256")
	}
	receipt.HMACSHA256 = "not-hex"
	if err := receipt.Verify([]byte("key")); err == nil {
		t.Fatal("Verify accepted a malformed hmac_sha256")
	}
}

func TestGateKeyPathRejectsRelativeOCRHome(t *testing.T) {
	t.Setenv("OCR_HOME", "relative/path")
	if _, err := GateKeyPath(); err == nil {
		t.Fatal("GateKeyPath accepted a relative OCR_HOME")
	}
	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey accepted a relative OCR_HOME")
	}
}

func TestLoadOrCreateGateKeyReportsUnreadableStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	if err := os.Mkdir(filepath.Join(home, GateKeyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey succeeded when gate.key is a directory")
	}
}

func TestWriteReceiptFileRejectsNilReceipt(t *testing.T) {
	if err := WriteReceiptFile(filepath.Join(t.TempDir(), "receipt.json"), nil); err == nil {
		t.Fatal("WriteReceiptFile accepted a nil receipt")
	}
}

func TestWriteReceiptFileReportsWriteFailure(t *testing.T) {
	if err := WriteReceiptFile(t.TempDir(), &Receipt{}); err == nil {
		t.Fatal("WriteReceiptFile succeeded when the path is a directory")
	}
}

func TestLoadReceiptFileRejectsMalformedJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReceiptFile(path); err == nil {
		t.Fatal("LoadReceiptFile accepted malformed JSON")
	}
}

func TestReceiptCarriesPublishedFindings(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	findings := []model.LlmComment{{
		Path:           "a.go",
		Content:        "unsafe dereference",
		SuggestionCode: "if p == nil {\n\t\treturn 0\n\t}",
		ExistingCode:   "return p.x",
		StartLine:      3,
		EndLine:        4,
		Category:       "bug",
		Severity:       "critical",
		Thinking:       "internal chain of thought",
	}}
	at := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)

	receipt, err := NewReceipt(&manifest, findings, "background", at)
	if err != nil {
		t.Fatalf("NewReceipt: %v", err)
	}
	if len(receipt.Findings) != 1 {
		t.Fatalf("receipt findings = %+v, want the finding the review published", receipt.Findings)
	}
	want := findings[0]
	want.Thinking = ""
	if receipt.Findings[0] != want {
		t.Errorf("receipt finding = %+v, want %+v without model-internal thinking", receipt.Findings[0], want)
	}
	if got, want := receipt.FindingsSHA256, FindingsSHA256(findings); got != want {
		t.Errorf("findings_sha256 = %q, want the digest of the published findings %q", got, want)
	}
	if got, want := receipt.FindingsSHA256, FindingsSHA256(receipt.Findings); got != want {
		t.Errorf("findings_sha256 = %q, but the embedded findings hash to %q", got, want)
	}

	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	if !bytes.Contains(data, []byte(`"findings"`)) {
		t.Errorf("receipt document has no findings: %s", data)
	}
	if bytes.Contains(data, []byte("internal chain of thought")) || bytes.Contains(data, []byte(`"thinking"`)) {
		t.Errorf("receipt document carries model-internal thinking: %s", data)
	}
}

func TestReceiptEncodesEmptyFindingsAsAnArray(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	if !bytes.Contains(data, []byte(`"findings":[]`)) {
		t.Errorf("receipt without findings did not encode an empty array: %s", data)
	}
}

// TestReceiptSignatureCoversFindings proves the findings are inside the signed
// payload instead of assuming it: the MAC must break for every edit that matters
// to the gate, and the document must survive a sign/write/load round trip.
func TestReceiptSignatureCoversFindings(t *testing.T) {
	manifest := receiptTestManifest(InputModeRange)
	key := bytes.Repeat([]byte{0x31}, gateKeySize)
	finding := model.LlmComment{
		Path: "a.go", Content: "unsafe dereference", StartLine: 1, EndLine: 2,
		Category: "bug", Severity: "critical",
	}
	receipt, err := NewReceipt(&manifest, []model.LlmComment{finding}, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := receipt.Sign(key); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := receipt.Verify(key); err != nil {
		t.Fatalf("Verify rejected a receipt this test just signed: %v", err)
	}

	dropped := receipt
	dropped.Findings = nil
	if err := dropped.Verify(key); err == nil {
		t.Error("Verify accepted a receipt whose findings were removed")
	}

	lowered := receipt
	lowered.Findings = []model.LlmComment{finding}
	lowered.Findings[0].Severity = "low"
	if err := lowered.Verify(key); err == nil {
		t.Error("Verify accepted a finding whose severity was lowered after signing")
	}

	path := filepath.Join(t.TempDir(), "review.receipt.json")
	if err := WriteReceiptFile(path, &receipt); err != nil {
		t.Fatalf("WriteReceiptFile: %v", err)
	}
	loaded, err := LoadReceiptFile(path)
	if err != nil {
		t.Fatalf("LoadReceiptFile: %v", err)
	}
	if err := loaded.Verify(key); err != nil {
		t.Fatalf("round-tripped receipt did not verify: %v", err)
	}
	if len(loaded.Findings) != 1 {
		t.Fatalf("round-tripped findings = %+v, want %+v", loaded.Findings, finding)
	}
	if loaded.Findings[0] != finding {
		t.Errorf("round-tripped finding = %+v, want %+v", loaded.Findings[0], finding)
	}
	loaded.Findings[0].Content = "rewritten in the written document"
	if err := loaded.Verify(key); err == nil {
		t.Error("Verify accepted a finding edited in the written document")
	}
}

func TestLoadGateKeyReadsExistingKeyWithoutCreatingOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	if _, err := LoadGateKey(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadGateKey error = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Lstat(filepath.Join(home, GateKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadGateKey created a gate key: %v", err)
	}

	created, err := LoadOrCreateGateKey()
	if err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	loaded, err := LoadGateKey()
	if err != nil {
		t.Fatalf("LoadGateKey: %v", err)
	}
	if !bytes.Equal(created, loaded) {
		t.Error("LoadGateKey returned a different key than the stored one")
	}
}

func TestLoadGateKeyRejectsRelativeOCRHome(t *testing.T) {
	t.Setenv("OCR_HOME", "relative/path")
	if _, err := LoadGateKey(); err == nil {
		t.Fatal("LoadGateKey accepted a relative OCR_HOME")
	}
}

func TestFindingLessOrdersEveryField(t *testing.T) {
	base := model.LlmComment{
		Path: "a.go", StartLine: 1, EndLine: 2, Category: "bug",
		Severity: "high", Content: "content", SuggestionCode: "new",
		ExistingCode: "old",
	}
	greater := func(mutate func(*model.LlmComment)) model.LlmComment {
		comment := base
		mutate(&comment)
		return comment
	}
	tests := []struct {
		name  string
		later model.LlmComment
	}{
		{"path", greater(func(c *model.LlmComment) { c.Path = "b.go" })},
		{"start line", greater(func(c *model.LlmComment) { c.StartLine = 2 })},
		{"end line", greater(func(c *model.LlmComment) { c.EndLine = 3 })},
		{"category", greater(func(c *model.LlmComment) { c.Category = "style" })},
		{"severity", greater(func(c *model.LlmComment) { c.Severity = "low" })},
		{"content", greater(func(c *model.LlmComment) { c.Content = "z" })},
		{"suggestion", greater(func(c *model.LlmComment) { c.SuggestionCode = "z" })},
		{"existing", greater(func(c *model.LlmComment) { c.ExistingCode = "z" })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !findingLess(base, tt.later) {
				t.Errorf("findingLess did not order by %s", tt.name)
			}
			if findingLess(tt.later, base) {
				t.Errorf("findingLess ordered %s backwards", tt.name)
			}
		})
	}
	if findingLess(base, base) {
		t.Error("findingLess reported an identical finding as less than itself")
	}
}

func TestLoadOrCreateGateKeyReportsDirectoryCreationFailure(t *testing.T) {
	base := t.TempDir()
	readonly := filepath.Join(base, "readonly")
	if err := os.Mkdir(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readonly, 0o700) })
	t.Setenv("OCR_HOME", filepath.Join(readonly, "ocr"))
	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey created a key under a read-only parent")
	}
}

func TestLoadOrCreateGateKeyReportsUnreadableExistingEntry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	if err := os.Symlink(filepath.Join(home, "missing-target"), filepath.Join(home, GateKeyFile)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey accepted an unreadable existing entry")
	}
}

func TestLoadOrCreateGateKeyRejectsSymlinkToKnownContent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	target := filepath.Join(home, "seed")
	if err := os.WriteFile(target, bytes.Repeat([]byte{0xAB}, gateKeySize), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, GateKeyFile)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	key, err := LoadOrCreateGateKey()
	if err == nil {
		t.Fatalf("LoadOrCreateGateKey accepted a symlink whose 32-byte content is attacker-known (key %v)", key)
	}
	if _, statErr := os.Lstat(filepath.Join(home, GateKeyFile)); statErr != nil {
		t.Errorf("rejected key path was removed: %v", statErr)
	}
}

func TestLoadOrCreateGateKeyTightensWidePermissions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	path := filepath.Join(home, GateKeyFile)
	if err := os.WriteFile(path, bytes.Repeat([]byte{0x9}, gateKeySize), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateGateKey(); err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != wantPrivateFileMode() {
		t.Errorf("pre-existing key mode = %o, want tightened to 600", got)
	}
}

func TestLoadOrCreateGateKeyLeavesNoTempFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	if _, err := LoadOrCreateGateKey(); err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != GateKeyFile {
		t.Errorf("OCR_HOME entries = %v, want only %s", entries, GateKeyFile)
	}
}

func TestLoadOrCreateGateKeyConcurrentCreatorsShareOneKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	path := filepath.Join(home, GateKeyFile)

	const creators = 16
	keys := make([][]byte, creators)
	errs := make([]error, creators)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range creators {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			keys[i], errs[i] = LoadOrCreateGateKey()
		}()
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("creator %d: LoadOrCreateGateKey: %v", i, err)
		}
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read gate key: %v", err)
	}
	if len(stored) != gateKeySize {
		t.Fatalf("gate key on disk = %d bytes, want %d", len(stored), gateKeySize)
	}
	for i, key := range keys {
		if !bytes.Equal(key, keys[0]) {
			t.Fatalf("creator %d returned a key that is not creator 0's key", i)
		}
		if !bytes.Equal(key, stored) {
			t.Fatalf("creator %d returned a key that is not the %d bytes on disk", i, gateKeySize)
		}
	}
	assertNoGateKeyTempFiles(t, home)
}

// refuseHardLinks makes the key install fail its hard-link step with cause, as
// a filesystem without hard-link support does.
func refuseHardLinks(t *testing.T, cause error) {
	t.Helper()
	original := gateKeyLink
	gateKeyLink = func(oldname, newpath string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newpath, Err: cause}
	}
	t.Cleanup(func() { gateKeyLink = original })
}

func assertNoGateKeyTempFiles(t *testing.T, home string) {
	t.Helper()
	leftovers, err := filepath.Glob(filepath.Join(home, ".gate.key.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary gate key files left behind: %v", leftovers)
	}
}

func TestWriteGateKeyFallsBackToRenameWhenHardLinksAreRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	refuseHardLinks(t, errors.ErrUnsupported)

	key, err := LoadOrCreateGateKey()
	if err != nil {
		t.Fatalf("LoadOrCreateGateKey: %v", err)
	}
	stored, err := os.ReadFile(filepath.Join(home, GateKeyFile))
	if err != nil {
		t.Fatalf("read gate key: %v", err)
	}
	if !bytes.Equal(key, stored) {
		t.Error("returned key is not the key the rename fallback installed")
	}
	assertNoGateKeyTempFiles(t, home)
}

func TestWriteGateKeyReportsHardLinkFailureThatIsNotARefusal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	refuseHardLinks(t, fs.ErrPermission)

	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey succeeded after an unrecoverable link failure")
	}
	if _, err := os.Lstat(filepath.Join(home, GateKeyFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("failed install left a gate key behind: %v", err)
	}
	assertNoGateKeyTempFiles(t, home)
}

func TestWriteGateKeyReportsRenameFallbackFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	original := gateKeyLink
	gateKeyLink = func(oldname, newpath string) error {
		if err := os.RemoveAll(filepath.Dir(newpath)); err != nil {
			t.Fatalf("remove OCR home: %v", err)
		}
		return &os.LinkError{Op: "link", Old: oldname, New: newpath, Err: errors.ErrUnsupported}
	}
	t.Cleanup(func() { gateKeyLink = original })

	if _, err := LoadOrCreateGateKey(); err == nil {
		t.Fatal("LoadOrCreateGateKey succeeded although the fallback rename failed")
	}
}

func TestWriteReceiptFileRefusesGateKeyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	gatePath := filepath.Join(home, GateKeyFile)
	if err := WriteReceiptFile(gatePath, &receipt); err == nil {
		t.Fatal("WriteReceiptFile accepted the gate key path")
	}
	if _, err := os.Lstat(gatePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refused write created or changed the gate key: %v", err)
	}
}

func TestWriteReceiptFileRefusesSymlinkToGateKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	key, err := LoadOrCreateGateKey()
	if err != nil {
		t.Fatal(err)
	}
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.Symlink(filepath.Join(home, GateKeyFile), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := WriteReceiptFile(link, &receipt); err == nil {
		t.Fatal("WriteReceiptFile accepted a symlink to the gate key")
	}
	got, err := os.ReadFile(filepath.Join(home, GateKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, key) {
		t.Error("receipt write changed the gate key through a symlink")
	}
}

func TestWriteReceiptFileTightensExistingModeAndLeavesNoTempFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	dir := t.TempDir()
	path := filepath.Join(dir, "receipt.json")
	if err := os.WriteFile(path, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteReceiptFile(path, &receipt); err != nil {
		t.Fatalf("WriteReceiptFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != wantPrivateFileMode() {
		t.Errorf("receipt mode = %o, want 600", got)
	}
	loaded, err := LoadReceiptFile(path)
	if err != nil {
		t.Fatalf("LoadReceiptFile: %v", err)
	}
	if loaded.SchemaVersion != ReceiptSchemaVersion || loaded.FindingsSHA256 != receipt.FindingsSHA256 {
		t.Errorf("loaded receipt = %+v, want %+v", loaded, receipt)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".receipt.json.tmp-") {
			t.Errorf("temporary receipt file left behind: %s", entry.Name())
		}
	}
}

func TestWriteGateKeyAtomicallyReportsErrors(t *testing.T) {
	key := bytes.Repeat([]byte{0x1}, gateKeySize)
	missingDir := filepath.Join(t.TempDir(), "missing")
	if err := writeGateKeyAtomically(missingDir, filepath.Join(missingDir, GateKeyFile), key); err == nil {
		t.Fatal("writeGateKeyAtomically succeeded without a directory")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "occupied")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeGateKeyAtomically(dir, target, key); err != nil {
		t.Fatalf("writeGateKeyAtomically over an occupied path: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Error("writeGateKeyAtomically replaced an occupied path")
	}
}

func TestReadGateKeyReportsUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission-based read failure is not observable here")
	}
	path := filepath.Join(t.TempDir(), GateKeyFile)
	if err := os.WriteFile(path, bytes.Repeat([]byte{0x2}, gateKeySize), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := readGateKey(path); err == nil {
		t.Fatal("readGateKey accepted an unreadable key file")
	}
}

func TestSameFilePathReportsStatErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(file, "child")
	if _, err := sameFilePath(child, filepath.Join(dir, "other")); err == nil {
		t.Fatal("sameFilePath ignored a destination stat error")
	}
	if _, err := sameFilePath(filepath.Join(dir, "other"), child); err == nil {
		t.Fatal("sameFilePath ignored a gate-path stat error")
	}
}

func TestResolveReceiptPathReportsErrors(t *testing.T) {
	dir := t.TempDir()
	loopA := filepath.Join(dir, "loop-a")
	loopB := filepath.Join(dir, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := resolveReceiptPath(loopA); err == nil {
		t.Fatal("resolveReceiptPath accepted a symlink loop")
	}
	if _, err := resolveReceiptPath(filepath.Join(dir, "missing", "child")); err == nil {
		t.Fatal("resolveReceiptPath accepted a missing parent")
	}
}

func TestWriteReceiptFileReportsMissingParent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "missing", "receipt.json")
	if err := WriteReceiptFile(path, &receipt); err == nil {
		t.Fatal("WriteReceiptFile succeeded without a parent directory")
	}
}

func TestWriteReceiptFileReportsPathUnderFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteReceiptFile(filepath.Join(file, "receipt.json"), &receipt); err == nil {
		t.Fatal("WriteReceiptFile accepted a path under a regular file")
	}
}

func TestWriteReceiptFileReportsGatePathResolutionError(t *testing.T) {
	t.Setenv("OCR_HOME", "relative/path")
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteReceiptFile(filepath.Join(t.TempDir(), "receipt.json"), &receipt); err == nil {
		t.Fatal("WriteReceiptFile accepted an unresolvable gate key path")
	}
}

type receiptFakeFileInfo struct{ os.FileInfo }

func (receiptFakeFileInfo) Sys() any { return struct{}{} }

func TestGateKeyOwnedByCurrentUserRejectsUnavailableMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ownership is read from the security descriptor, not FileInfo.Sys")
	}
	if err := gateKeyOwnedByCurrentUser("gate.key", receiptFakeFileInfo{}); err == nil {
		t.Fatal("gateKeyOwnedByCurrentUser accepted FileInfo without Unix ownership metadata")
	}
}

func TestWriteReceiptFileRefusesDanglingSymlinkToGateKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OCR_HOME", home)
	manifest := receiptTestManifest(InputModeRange)
	receipt, err := NewReceipt(&manifest, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.Symlink(filepath.Join(home, GateKeyFile), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := WriteReceiptFile(link, &receipt); err == nil {
		t.Fatal("WriteReceiptFile accepted a dangling symlink to the gate key")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("refused destination was removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, GateKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refused write created the gate key: %v", err)
	}
}
