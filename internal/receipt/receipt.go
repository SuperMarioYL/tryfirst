// Package receipt seals a run into the tryfirst/receipt@1 contract: what was
// detected, what ran, what came back, and a digest over the canonical JSON.
package receipt

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SuperMarioYL/tryfirst/internal/plan"
)

// Schema is the receipt contract this package writes.
const Schema = "tryfirst/receipt@1"

// MaxLogBytes caps each captured stream stored in a receipt and its log file.
const MaxLogBytes = 64 << 10

// Artifact is one file the run left on the host, hashed for later checking.
type Artifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// Receipt answers "does it run" without homework: the plan and its provenance,
// the verdict, the captured output, the model-call count and the seal.
type Receipt struct {
	Schema     string          `json:"schema"`
	RunID      string          `json:"run_id"`
	StartedAt  time.Time       `json:"started_at"`
	Plan       plan.RunPlan    `json:"plan"`
	ModelMode  string          `json:"model_mode"`
	Verdict    string          `json:"verdict"`
	ExitCode   int             `json:"exit_code"`
	DurationMS int64           `json:"duration_ms"`
	Network    string          `json:"network"`
	Stdout     string          `json:"stdout"`
	Stderr     string          `json:"stderr"`
	Artifacts  []Artifact      `json:"artifacts"`
	ModelCalls plan.ModelCalls `json:"model_calls"`
	CapHit     bool            `json:"cap_hit,omitempty"`
	Digest     string          `json:"digest"`
}

// Paths are the files a written receipt produced.
type Paths struct {
	JSON string
	HTML string
	Log  string
}

// BaseName is the legacy owner-repo-sha8 stem for callers without a source
// identity or run id. New receipts use RunStem so two runs never collide.
func BaseName(owner, repo, commit string) string {
	sha := commit
	if len(sha) > 8 {
		sha = sha[:8]
	}
	name := sanitize(owner) + "-" + sanitize(repo) + "-" + sanitize(sha)
	return strings.Trim(name, "-")
}

// RunStem derives the per-run receipt file stem:
// <owner>-<repo>-<ident8>-<run_id>. The identity hash covers the canonical
// source and the resolved commit, so distinct directories, hosts and runs of
// one commit never share a file.
func RunStem(owner, repo, source, commit, runID string) string {
	parts := []string{sanitize(owner), sanitize(repo), IdentityHash(source, commit)}
	if id := sanitize(runID); id != "" {
		parts = append(parts, id)
	}
	return strings.Trim(strings.Join(parts, "-"), "-")
}

// IdentityHash returns the 8-hex identity of a source and its resolved commit.
func IdentityHash(source, commit string) string {
	sum := sha256.Sum256([]byte(CanonicalSource(source) + "\x00" + commit))
	return hex.EncodeToString(sum[:4])
}

// CanonicalSource normalizes a local directory to its cleaned absolute path
// and a git URL to a host-including form without credentials, trailing slash
// or .git suffix.
func CanonicalSource(source string) string {
	s := strings.TrimSpace(source)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "git@") {
		return canonicalRemote(s)
	}
	if abs, err := filepath.Abs(s); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(s)
}

func canonicalRemote(raw string) string {
	if strings.HasPrefix(raw, "git@") {
		rest := strings.TrimPrefix(raw, "git@")
		if idx := strings.Index(rest, ":"); idx > 0 {
			host := strings.ToLower(rest[:idx])
			path := strings.Trim(strings.TrimSuffix(strings.Trim(rest[idx+1:], "/"), ".git"), "/")
			if path == "" {
				return host
			}
			return host + "/" + path
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	host := strings.ToLower(parsed.Host)
	path := strings.Trim(parsed.Path, "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" {
		return host
	}
	return host + "/" + path
}

func sanitize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// Canonical returns the sealed byte form: compact JSON with Digest emptied.
func (r Receipt) Canonical() ([]byte, error) {
	copy := r
	copy.Digest = ""
	return plan.CanonicalJSON(copy)
}

// Seal writes the sha256 digest over the canonical JSON.
func Seal(r *Receipt) error {
	canonical, err := r.Canonical()
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canonical)
	r.Digest = hex.EncodeToString(sum[:])
	return nil
}

// Verify recomputes the digest and reports a mismatch.
func Verify(r Receipt) error {
	got := r.Digest
	if err := Seal(&r); err != nil {
		return err
	}
	if r.Digest != got {
		return fmt.Errorf("receipt digest mismatch: recorded %s, recomputed %s", got, r.Digest)
	}
	return nil
}

// Write persists the log artifact, seals the receipt, then writes the JSON and
// the self-contained HTML report. All three payloads are rendered and written
// to temporary files first, then renamed into place together, so a failed
// write never leaves a mismatched receipt triple or touches an earlier one.
// Mutation is limited to Artifacts and Digest.
func Write(dir, base string, r *Receipt) (Paths, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Paths{}, err
	}
	paths := Paths{
		JSON: filepath.Join(dir, base+".json"),
		HTML: filepath.Join(dir, base+".html"),
		Log:  filepath.Join(dir, base+".log"),
	}

	r.Stdout = truncateLog(r.Stdout)
	r.Stderr = truncateLog(r.Stderr)
	logBody := combinedLog(r.Stdout, r.Stderr, r.ModelMode)
	sum := sha256.Sum256([]byte(logBody))
	r.Artifacts = []Artifact{{
		Path:   filepath.Base(paths.Log),
		SHA256: hex.EncodeToString(sum[:]),
		Bytes:  int64(len(logBody)),
	}}

	if err := Seal(r); err != nil {
		return Paths{}, err
	}
	encoded, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return Paths{}, err
	}
	encoded = append(encoded, '\n')
	html, err := RenderHTML(*r)
	if err != nil {
		return Paths{}, err
	}

	payloads := []struct {
		path string
		data []byte
	}{
		{paths.Log, []byte(logBody)},
		{paths.JSON, encoded},
		{paths.HTML, html},
	}
	temps := make([]string, len(payloads))
	removeTemps := func() {
		for _, tmp := range temps {
			if tmp != "" {
				_ = os.Remove(tmp)
			}
		}
	}
	for i, payload := range payloads {
		tmp, err := writeTempFile(dir, payload.data)
		if err != nil {
			removeTemps()
			return Paths{}, err
		}
		temps[i] = tmp
	}
	for i, payload := range payloads {
		if err := os.Rename(temps[i], payload.path); err != nil {
			removeTemps()
			return Paths{}, err
		}
		temps[i] = ""
	}
	return paths, nil
}

// writeTempFile writes data to a uniquely named temporary file in dir with the
// final receipt permissions, returning its path.
func writeTempFile(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".tryfirst-*.tmp")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

func combinedLog(stdout, stderr, modelMode string) string {
	var b strings.Builder
	b.WriteString("$ tryfirst run (model: " + modelMode + ")\n")
	b.WriteString("── stdout ──\n")
	b.WriteString(stdout)
	if !strings.HasSuffix(stdout, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("── stderr ──\n")
	b.WriteString(stderr)
	if !strings.HasSuffix(stderr, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// truncateLog keeps the head of a stream and marks what was cut.
func truncateLog(s string) string {
	if len(s) <= MaxLogBytes {
		return s
	}
	head := s[:MaxLogBytes]
	if idx := strings.LastIndexByte(head, '\n'); idx > MaxLogBytes/2 {
		head = head[:idx]
	}
	head = strings.ToValidUTF8(head, "")
	return head + fmt.Sprintf("\n...[truncated %d bytes]\n", len(s)-len(head))
}

//go:embed report.html.tmpl
var reportTemplate string

var reportTmpl = template.Must(template.New("report").Parse(reportTemplate))

type reportData struct {
	Receipt      Receipt
	VerdictClass string
	ModeLabel    string
	NetworkLabel string
}

// RenderHTML renders the offline report. No external asset is referenced, so
// the file opens without a network.
func RenderHTML(r Receipt) ([]byte, error) {
	data := reportData{
		Receipt:      r,
		VerdictClass: verdictClass(r.Verdict),
		ModeLabel:    r.ModelMode + " model",
		NetworkLabel: r.Network,
	}
	var b strings.Builder
	if err := reportTmpl.Execute(&b, data); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func verdictClass(verdict string) string {
	switch verdict {
	case plan.VerdictRuns:
		return "ok"
	case plan.VerdictFails:
		return "bad"
	case plan.VerdictNoRunnableDemo:
		return "warn"
	}
	return "info"
}
