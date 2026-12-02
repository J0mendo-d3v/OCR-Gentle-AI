// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package session

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/ocrhome"
)

// ReceiptSchemaVersion identifies the review attestation written by
// `ocr review --receipt`. A receipt binds a completed review to the frozen
// candidate it reviewed; it is not a tamper-proof authority, because a holder
// of the local gate key can forge one.
const ReceiptSchemaVersion = "ocr.review-receipt/v1"

// GateKeyFile is the local HMAC key file name inside OCR_HOME.
const GateKeyFile = "gate.key"

const gateKeySize = 32

// Receipt is the `ocr.review-receipt/v1` payload. Every field is copied from
// the run manifest or computed from the published findings, so a receipt can
// only describe an input the review actually ran against. The findings
// themselves travel inside the payload, which is what gives `ocr gate --fail-on`
// an authenticated severity to read; a receipt written before they were included
// no longer verifies, and failing closed is the intended outcome.
type Receipt struct {
	SchemaVersion        string             `json:"schema_version"`
	Repository           ManifestRepository `json:"repository"`
	ResolvedBase         string             `json:"resolved_base"`
	ResolvedHead         string             `json:"resolved_head"`
	ExactRange           string             `json:"exact_range"`
	SourceArtifactSHA256 string             `json:"source_artifact_sha256"`
	RuleConfigSHA256     string             `json:"rule_config_sha256"`
	PromptInputSHA256    string             `json:"prompt_input_sha256"`
	Provider             string             `json:"provider"`
	Model                string             `json:"model"`
	Verdict              string             `json:"verdict"`
	Findings             []model.LlmComment `json:"findings"`
	FindingsSHA256       string             `json:"findings_sha256"`
	Timestamp            string             `json:"timestamp"`
	HMACSHA256           string             `json:"hmac_sha256,omitempty"`
}

// ReceiptableMode reports whether a review input mode freezes its endpoints to
// resolved SHAs and may therefore produce a receipt. Workspace reviews read a
// live working tree and are never receiptable.
func ReceiptableMode(mode string) bool {
	return mode == InputModeRange || mode == InputModeCommit
}

// NewReceipt builds an unsigned receipt from a finalized run manifest. It
// rejects a non-receiptable mode and a manifest missing the frozen identity a
// receipt attests, so an incomplete attestation is never written.
func NewReceipt(manifest *RunManifest, findings []model.LlmComment, promptInput string, at time.Time) (Receipt, error) {
	if manifest == nil {
		return Receipt{}, errors.New("receipt: run manifest is required")
	}
	if !ReceiptableMode(manifest.Input.Mode) {
		return Receipt{}, fmt.Errorf("receipt: input mode %q is not receiptable", manifest.Input.Mode)
	}
	if manifest.Input.ResolvedHead == "" {
		return Receipt{}, errors.New("receipt: run manifest has no resolved head")
	}
	if manifest.Input.Mode == InputModeRange && manifest.Input.ResolvedBase == "" {
		return Receipt{}, errors.New("receipt: range run manifest has no resolved base")
	}
	if manifest.Input.SourceArtifactSHA256 == "" {
		return Receipt{}, errors.New("receipt: run manifest has no source_artifact_sha256")
	}
	if manifest.Execution.RuleConfigSHA256 == "" {
		return Receipt{}, errors.New("receipt: run manifest has no rule_config_sha256")
	}
	if manifest.Execution.Model == "" {
		return Receipt{}, errors.New("receipt: run manifest has no model identity")
	}
	if at.IsZero() {
		at = time.Now()
	}
	published := publishedFindings(findings)
	return Receipt{
		SchemaVersion:        ReceiptSchemaVersion,
		Repository:           manifest.Repository,
		ResolvedBase:         manifest.Input.ResolvedBase,
		ResolvedHead:         manifest.Input.ResolvedHead,
		ExactRange:           manifest.Input.ExactRange,
		SourceArtifactSHA256: manifest.Input.SourceArtifactSHA256,
		RuleConfigSHA256:     manifest.Execution.RuleConfigSHA256,
		PromptInputSHA256:    promptInputSHA256(promptInput, manifest),
		Provider:             manifest.Execution.Provider,
		Model:                manifest.Execution.Model,
		Verdict:              string(manifest.TerminalState),
		Findings:             published,
		FindingsSHA256:       FindingsSHA256(published),
		Timestamp:            at.UTC().Format(time.RFC3339),
	}, nil
}

// publishedFindings is what the signed payload carries: the fields the review
// publishes, with model-internal Thinking dropped. The finding digest ignores
// Thinking too, so the digest and the embedded findings agree.
func publishedFindings(findings []model.LlmComment) []model.LlmComment {
	published := make([]model.LlmComment, 0, len(findings))
	for _, finding := range findings {
		finding.Thinking = ""
		published = append(published, finding)
	}
	return published
}

// Sign computes the HMAC-SHA256 over the canonical receipt payload and stores
// it in the receipt. The payload is the receipt JSON with hmac_sha256 omitted;
// encoding/json emits struct fields in declaration order, so the bytes are
// stable for a given schema version.
func (r *Receipt) Sign(key []byte) error {
	if r == nil {
		return errors.New("receipt: nil receipt")
	}
	if len(key) == 0 {
		return errors.New("receipt: empty signing key")
	}
	mac, err := r.canonicalMAC(key)
	if err != nil {
		return err
	}
	r.HMACSHA256 = hex.EncodeToString(mac)
	return nil
}

// Verify checks the receipt's HMAC-SHA256 against key. It never trusts the
// stored digest without recomputing the canonical payload.
func (r *Receipt) Verify(key []byte) error {
	if r == nil {
		return errors.New("receipt: nil receipt")
	}
	if len(key) == 0 {
		return errors.New("receipt: empty signing key")
	}
	if r.HMACSHA256 == "" {
		return errors.New("receipt: missing hmac_sha256")
	}
	stored, err := hex.DecodeString(r.HMACSHA256)
	if err != nil {
		return fmt.Errorf("receipt: decode hmac_sha256: %w", err)
	}
	mac, err := r.canonicalMAC(key)
	if err != nil {
		return err
	}
	if !hmac.Equal(stored, mac) {
		return errors.New("receipt: signature mismatch")
	}
	return nil
}

func (r Receipt) canonicalMAC(key []byte) ([]byte, error) {
	payload := r
	payload.HMACSHA256 = ""
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("receipt: encode canonical payload: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil), nil
}

// FindingsSHA256 is the order-independent digest of the published findings.
// Model-internal Thinking text is excluded because it is not part of the
// finding the review delivered.
func FindingsSHA256(findings []model.LlmComment) string {
	normalized := append([]model.LlmComment(nil), findings...)
	sort.SliceStable(normalized, func(i, j int) bool {
		return findingLess(normalized[i], normalized[j])
	})
	fields := make([]string, 0, len(normalized)*8)
	for _, finding := range normalized {
		fields = append(fields,
			"path", finding.Path,
			"start_line", strconv.Itoa(finding.StartLine),
			"end_line", strconv.Itoa(finding.EndLine),
			"category", finding.Category,
			"severity", finding.Severity,
			"content", finding.Content,
			"suggestion_code", finding.SuggestionCode,
			"existing_code", finding.ExistingCode,
		)
	}
	return receiptHashFields(fields...)
}

func findingLess(a, b model.LlmComment) bool {
	switch {
	case a.Path != b.Path:
		return a.Path < b.Path
	case a.StartLine != b.StartLine:
		return a.StartLine < b.StartLine
	case a.EndLine != b.EndLine:
		return a.EndLine < b.EndLine
	case a.Category != b.Category:
		return a.Category < b.Category
	case a.Severity != b.Severity:
		return a.Severity < b.Severity
	case a.Content != b.Content:
		return a.Content < b.Content
	case a.SuggestionCode != b.SuggestionCode:
		return a.SuggestionCode < b.SuggestionCode
	default:
		return a.ExistingCode < b.ExistingCode
	}
}

func promptInputSHA256(background string, manifest *RunManifest) string {
	return receiptHashFields(
		"background", background,
		"source_artifact_sha256", manifest.Input.SourceArtifactSHA256,
		"rule_config_sha256", manifest.Execution.RuleConfigSHA256,
	)
}

// receiptHashFields uses the same length-prefixed framing as the manifest
// identity hashes, so no two distinct field sequences can collide at a boundary.
func receiptHashFields(fields ...string) string {
	h := sha256.New()
	var lenBuf [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(field)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// GateKeyPath returns the local HMAC key location, $OCR_HOME/gate.key.
func GateKeyPath() (string, error) {
	dir, err := ocrhome.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, GateKeyFile), nil
}

// LoadGateKey reads the existing local HMAC key without creating it. The gate
// verifies with this, never with LoadOrCreateGateKey: a key this process invents
// could not have signed the receipt it is checking.
func LoadGateKey() ([]byte, error) {
	path, err := GateKeyPath()
	if err != nil {
		return nil, err
	}
	return readGateKey(path)
}

// LoadOrCreateGateKey returns the local HMAC key, creating it with mode 0600
// inside OCR_HOME when it does not exist yet. An existing key must be a regular
// file owned by the current user; it is tightened to 0600 before use.
func LoadOrCreateGateKey() ([]byte, error) {
	path, err := GateKeyPath()
	if err != nil {
		return nil, err
	}
	key, err := readGateKey(path)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("receipt: read gate key: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("receipt: create OCR home: %w", err)
	}

	key = make([]byte, gateKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("receipt: generate gate key: %w", err)
	}
	if err := writeGateKeyAtomically(dir, path, key); err != nil {
		return nil, err
	}
	// Return exactly what is on disk: a concurrent first creation may have
	// installed its own key before this process renamed, and a receipt signed
	// with a key that is not stored would never verify.
	stored, err := readGateKey(path)
	if err != nil {
		return nil, fmt.Errorf("receipt: read created gate key: %w", err)
	}
	return stored, nil
}

// gateKeyLink is os.Link, replaced in tests to reach the fallback for a
// filesystem that refuses hard links, which cannot be mounted here.
var gateKeyLink = os.Link

// writeGateKeyAtomically installs a fully written key with one hard link, so a
// concurrent reader sees either no key or a complete one, and a concurrent
// creator cannot replace a key another process has already returned: the link
// refuses to clobber, so exactly one creator wins and every other one reads the
// winner. A filesystem that refuses hard links falls back to the rename below,
// which keeps the last-writer-wins window this install removes elsewhere.
func writeGateKeyAtomically(dir, path string, key []byte) error {
	temp, err := createGateKeyTemp(dir)
	if err != nil {
		return fmt.Errorf("receipt: create temporary gate key: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(key); err != nil {
		_ = temp.Close()
		return fmt.Errorf("receipt: write gate key: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("receipt: sync gate key: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("receipt: close gate key: %w", err)
	}
	err = gateKeyLink(tempName, path)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		// Another process installed its key first. Removing the temporary file
		// leaves that key in place, and the caller's post-install read returns it.
		return nil
	}
	if !gateKeyLinkRefused(err) {
		return fmt.Errorf("receipt: install gate key: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("receipt: install gate key: %w", err)
	}
	return nil
}

// createGateKeyTemp creates the key in a fresh temporary file. O_EXCL refuses
// an existing path and gateKeyNoFollow refuses a symlink; the later link
// installs the completed file at a name that must not already exist.
func createGateKeyTemp(dir string) (*os.File, error) {
	for range 100 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, ".gate.key.tmp-"+hex.EncodeToString(suffix[:]))
		file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|gateKeyNoFollow, 0o600)
		if err == nil {
			return file, nil
		}
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return nil, err
	}
	return nil, errors.New("receipt: could not allocate a temporary gate key file")
}

func readGateKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("receipt: gate key %s is not a regular file (mode %s)", path, info.Mode())
	}
	if err := gateKeyOwnedByCurrentUser(path, info); err != nil {
		return nil, err
	}

	file, err := openGateKeyReadOnly(path)
	if err != nil {
		return nil, fmt.Errorf("receipt: open gate key: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("receipt: stat open gate key: %w", err)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("receipt: gate key %s is not a regular file", path)
	}
	if !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("receipt: gate key %s changed while opening", path)
	}
	if err := gateKeyOwnedByCurrentUser(path, openedInfo); err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("receipt: tighten gate key %s: %w", path, err)
	}
	key, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("receipt: read gate key: %w", err)
	}
	if len(key) != gateKeySize {
		return nil, fmt.Errorf("receipt: gate key %s must be %d bytes, got %d", path, gateKeySize, len(key))
	}
	return key, nil
}

// WriteReceiptFile writes the receipt as indented JSON with a trailing newline.
// The write is atomic and lands with mode 0600; a wider pre-existing target is
// replaced rather than reused. The gate key itself is never a valid destination.
func WriteReceiptFile(path string, receipt *Receipt) error {
	if receipt == nil {
		return errors.New("receipt: nil receipt")
	}
	if err := refuseGateKeyDestination(path); err != nil {
		return err
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return fmt.Errorf("receipt: encode: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomically(path, data, 0o600); err != nil {
		return fmt.Errorf("receipt: write %s: %w", path, err)
	}
	return nil
}

func refuseGateKeyDestination(path string) error {
	gatePath, err := GateKeyPath()
	if err != nil {
		return fmt.Errorf("receipt: resolve gate key path: %w", err)
	}
	same, err := sameFilePath(path, gatePath)
	if err != nil {
		return fmt.Errorf("receipt: compare receipt destination with gate key: %w", err)
	}
	if same {
		return fmt.Errorf("receipt: refusing to write a receipt over the gate key %s", gatePath)
	}
	return nil
}

func sameFilePath(a, b string) (bool, error) {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	if filepath.Clean(absA) == filepath.Clean(absB) {
		return true, nil
	}
	if target, err := os.Readlink(a); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(a), target)
		}
		if targetAbs, absErr := filepath.Abs(target); absErr == nil && filepath.Clean(targetAbs) == filepath.Clean(absB) {
			return true, nil
		}
	}

	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	if aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo) {
		return true, nil
	}
	if aErr != nil && !errors.Is(aErr, fs.ErrNotExist) {
		return false, aErr
	}
	if bErr != nil && !errors.Is(bErr, fs.ErrNotExist) {
		return false, bErr
	}

	aResolved, aErr := resolveReceiptPath(a)
	bResolved, bErr := resolveReceiptPath(b)
	if aErr == nil && bErr == nil {
		return aResolved == bResolved, nil
	}
	return false, nil
}

// resolveReceiptPath follows an existing final symlink. For a path that does
// not exist yet, it resolves the parent instead so a symlinked directory cannot
// hide the gate key behind a different spelling.
func resolveReceiptPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
	if parentErr != nil {
		return "", parentErr
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

// writeFileAtomically installs data with one rename so a concurrent reader
// never sees a partial file and an existing target is replaced rather than
// reused with its old mode.
func writeFileAtomically(path string, data []byte, perm os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(perm); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

// LoadReceiptFile reads a receipt document without verifying it; callers must
// call Verify with the local gate key before trusting its contents.
func LoadReceiptFile(path string) (*Receipt, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var receipt Receipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, fmt.Errorf("receipt: decode %s: %w", path, err)
	}
	return &receipt, nil
}
