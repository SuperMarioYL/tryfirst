package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuperMarioYL/tryfirst/internal/gate"
	"github.com/SuperMarioYL/tryfirst/internal/plan"
	"github.com/SuperMarioYL/tryfirst/internal/receipt"
)

// captureOutput runs fn with stdout and stderr replaced by pipes and returns
// the exit code together with what each stream received.
func captureOutput(t *testing.T, fn func() int) (code int, stdout, stderr string) {
	t.Helper()
	oldStdout, oldStderr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		rOut.Close()
		wOut.Close()
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	defer func() {
		os.Stdout, os.Stderr = oldStdout, oldStderr
	}()

	code = fn()

	if err := wOut.Close(); err != nil {
		t.Fatal(err)
	}
	if err := wErr.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(rOut)
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := io.ReadAll(rErr)
	if err != nil {
		t.Fatal(err)
	}
	rOut.Close()
	rErr.Close()
	return code, string(out), string(errOut)
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func nodeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "package.json", `{"name":"demo","scripts":{"start":"node server.js"}}`)
	return dir
}

func skillOnlyRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "SKILL.md", "---\nname: prompt-only-skill\ndescription: no executable demo\n---\n\n# Prompt only\n")
	return dir
}

func TestMainHelpVersionAndUnknownCommand(t *testing.T) {
	code, stdout, stderr := captureOutput(t, func() int { return Main([]string{"help"}) })
	if code != 0 || !strings.Contains(stdout, "usage:") || stderr != "" {
		t.Fatalf("help: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, stdout, stderr = captureOutput(t, func() int { return Main([]string{"--version"}) })
	if code != 0 || stdout != Version()+"\n" || stderr != "" {
		t.Fatalf("version: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, _, stderr = captureOutput(t, func() int { return Main(nil) })
	if code != 2 || !strings.Contains(stderr, "usage:") {
		t.Fatalf("empty invocation: code=%d stderr=%q", code, stderr)
	}

	code, _, stderr = captureOutput(t, func() int { return Main([]string{"bogus"}) })
	if code != 2 || !strings.Contains(stderr, `unknown command "bogus"`) {
		t.Fatalf("unknown command: code=%d stderr=%q", code, stderr)
	}
}

func TestPlanLocalRepoPrintsDetectedPlan(t *testing.T) {
	repo := nodeRepo(t)
	code, stdout, stderr := captureOutput(t, func() int { return Main([]string{"plan", repo}) })
	if code != 0 || stderr != "" {
		t.Fatalf("plan: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, want := range []string{
		"repo:     " + repo,
		"runtime:  node-22",
		"image:    node:22-slim",
		"install:  npm install",
		"demo:     npm run start",
		"evidence: package.json:scripts.start",
		"verdict:  plan_only",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("plan output missing %q:\n%s", want, stdout)
		}
	}
}

func TestPlanJSONWritesPlanFile(t *testing.T) {
	repo := nodeRepo(t)
	outPath := filepath.Join(t.TempDir(), "plan.json")
	code, stdout, stderr := captureOutput(t, func() int {
		return Main([]string{"plan", repo, "--json", "--out", outPath})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("plan --json: code=%d stderr=%q", code, stderr)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout) != strings.TrimSpace(string(raw)) {
		t.Fatalf("stdout and plan.json differ:\n%s\n%s", stdout, raw)
	}
	var got plan.RunPlan
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("plan.json is not valid JSON: %v", err)
	}
	if got.Repo != repo || got.Runtime != "node-22" || got.BaseImage != "node:22-slim" {
		t.Fatalf("plan = %+v", got)
	}
	if len(got.Install) != 1 || got.Install[0] != "npm install" {
		t.Fatalf("install = %v", got.Install)
	}
	if strings.Join(got.DemoCommand, " ") != "npm run start" {
		t.Fatalf("demo_command = %v", got.DemoCommand)
	}
	if got.Evidence != "package.json:scripts.start" || got.NoDemoReason != "" {
		t.Fatalf("evidence=%q reason=%q", got.Evidence, got.NoDemoReason)
	}
}

func TestPlanReportsNoRunnableDemo(t *testing.T) {
	repo := skillOnlyRepo(t)
	code, stdout, stderr := captureOutput(t, func() int { return Main([]string{"plan", repo}) })
	if code != 0 || stderr != "" {
		t.Fatalf("plan: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "verdict:  "+plan.VerdictNoRunnableDemo) {
		t.Fatalf("verdict missing:\n%s", stdout)
	}
	if !strings.Contains(stdout, "declares no executable demo") {
		t.Fatalf("reason missing:\n%s", stdout)
	}
}

func TestRunNoRunnableDemoPersistsReceiptWithoutDocker(t *testing.T) {
	repo := skillOnlyRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	code, stdout, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, want := range []string{
		"verdict: " + plan.VerdictNoRunnableDemo,
		"reason:",
		"receipt:",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("run output missing %q:\n%s", want, stdout)
		}
	}

	entries, err := os.ReadDir(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("report dir has %d files, want 3", len(entries))
	}
	var jsonPath string
	for _, entry := range entries {
		switch filepath.Ext(entry.Name()) {
		case ".json":
			jsonPath = filepath.Join(reportDir, entry.Name())
		case ".html", ".log":
		default:
			t.Fatalf("unexpected file %s", entry.Name())
		}
	}
	if jsonPath == "" {
		t.Fatal("no receipt JSON was written")
	}

	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	var got receipt.Receipt
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("receipt is not JSON: %v", err)
	}
	if err := receipt.Verify(got); err != nil {
		t.Fatalf("receipt does not verify: %v", err)
	}
	if got.Schema != receipt.Schema || got.Verdict != plan.VerdictNoRunnableDemo || got.ExitCode != -1 {
		t.Fatalf("receipt = %+v", got)
	}
	if got.Plan.Repo != repo || got.ModelMode != plan.ModelStub || got.Network != "none" {
		t.Fatalf("receipt plan/mode/network = %+v / %q / %q", got.Plan, got.ModelMode, got.Network)
	}
	if len(got.RunID) != 8 {
		t.Fatalf("run_id = %q", got.RunID)
	}
	if got.Digest == "" || len(got.Artifacts) != 1 {
		t.Fatalf("seal/artifacts missing: %+v", got)
	}
	logPath := strings.TrimSuffix(jsonPath, ".json") + ".log"
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(logBytes)
	if got.Artifacts[0].Path != filepath.Base(logPath) ||
		got.Artifacts[0].SHA256 != hex.EncodeToString(sum[:]) ||
		got.Artifacts[0].Bytes != int64(len(logBytes)) {
		t.Fatalf("artifact does not match the log: %+v", got.Artifacts[0])
	}
}

func TestRunFlagErrors(t *testing.T) {
	repo := nodeRepo(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing repo", []string{"run"}, "needs a repository"},
		{"unknown flag", []string{"run", repo, "--bogus"}, "unknown flag"},
		{"bad model", []string{"run", repo, "--model", "turbo"}, "--model must be stub or live"},
		{"missing model value", []string{"run", repo, "--model"}, "--model needs"},
		{"bad timeout", []string{"run", repo, "--timeout", "soon"}, "invalid --timeout"},
		{"missing report dir value", []string{"run", repo, "--report-dir"}, "--report-dir needs"},
		{"missing plan repo", []string{"plan"}, "needs a repository"},
		{"plan unknown flag", []string{"plan", repo, "--bogus"}, "unknown flag"},
		{"stub unknown flag", []string{"__stub", "--bogus"}, "unknown flag"},
		{"gc unknown flag", []string{"gc", "--bogus"}, "unknown flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := captureOutput(t, func() int { return Main(tc.args) })
			if code != 2 {
				t.Fatalf("code = %d, want 2 (stderr=%q)", code, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr, tc.want)
			}
		})
	}
}

func TestRunLiveFailsClosedBeforeTouchingRepo(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	t.Setenv(gate.EnvUpstreamBaseURL, "")
	t.Setenv(gate.EnvUpstreamAPIKey, "")

	code, _, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--model", "live", "--report-dir", reportDir})
	})
	if code != 1 {
		t.Fatalf("code = %d, want 1 (stderr=%q)", code, stderr)
	}
	for _, want := range []string{gate.EnvUpstreamBaseURL, gate.EnvUpstreamAPIKey, "no container was started"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q: %q", want, stderr)
		}
	}
	if _, err := os.Stat(reportDir); !os.IsNotExist(err) {
		t.Fatalf("live mode must stop before creating a report dir: err=%v", err)
	}
}

func TestPrepareCopiesLocalRepoAndCleansUp(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, repo, "README.md", "# demo\n")
	writeFile(t, repo, "nested/file.txt", "hello")
	writeFile(t, repo, ".git/HEAD", "ref: refs/heads/main\n")

	ws, err := prepare(repo)
	if err != nil {
		t.Fatal(err)
	}
	if ws.owner != "local" || ws.name != filepath.Base(repo) || ws.display != repo {
		t.Fatalf("workspace identity = %+v", ws)
	}
	if ws.commit != shortCommit(repo) {
		t.Fatalf("commit = %q, want %q", ws.commit, shortCommit(repo))
	}
	copied, err := os.ReadFile(filepath.Join(ws.dir, "nested", "file.txt"))
	if err != nil || string(copied) != "hello" {
		t.Fatalf("nested file was not copied: %q err=%v", copied, err)
	}
	if _, err := os.Stat(filepath.Join(ws.dir, ".git")); !os.IsNotExist(err) {
		t.Fatalf(".git must not be copied into the work dir: err=%v", err)
	}
	dir := ws.dir
	ws.cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cleanup left the work dir behind: err=%v", err)
	}
}

func TestSplitRepoDerivesOwnerAndName(t *testing.T) {
	cases := []struct {
		arg, owner, name string
	}{
		{"https://github.com/acme/demo", "acme", "demo"},
		{"https://github.com/acme/demo/", "acme", "demo"},
		{"https://github.com/acme/demo.git", "acme", "demo"},
		{"git@github.com:acme/demo.git", "acme", "demo"},
		{"https://gitlab.example.com/group/sub/repo", "sub", "repo"},
	}
	for _, tc := range cases {
		owner, name, err := splitRepo(tc.arg)
		if err != nil {
			t.Fatalf("splitRepo(%q): %v", tc.arg, err)
		}
		if owner != tc.owner || name != tc.name {
			t.Fatalf("splitRepo(%q) = %q/%q, want %q/%q", tc.arg, owner, name, tc.owner, tc.name)
		}
	}
	for _, bad := range []string{"demo", "https://github.com/only-owner", "git@github.com:demo"} {
		if _, _, err := splitRepo(bad); err == nil {
			t.Fatalf("splitRepo(%q) must fail", bad)
		}
	}
}

func TestDescribeSource(t *testing.T) {
	if got := describeSource(plan.RunPlan{NoDemoReason: "none here"}); got != "none" {
		t.Fatalf("no-demo source = %q", got)
	}
	if got := describeSource(plan.RunPlan{}); got != "declared" {
		t.Fatalf("declared source = %q", got)
	}
	if got := describeSource(plan.RunPlan{Evidence: "README:Quick Start @L7"}); got != "README:Quick Start @L7" {
		t.Fatalf("evidence source = %q", got)
	}
}

func TestNewRunIDIsEightHexCharsAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		id := newRunID()
		if len(id) != 8 {
			t.Fatalf("run id %q is not 8 chars", id)
		}
		if _, err := hex.DecodeString(id); err != nil {
			t.Fatalf("run id %q is not hex: %v", id, err)
		}
		if seen[id] {
			t.Fatalf("run id %q repeated", id)
		}
		seen[id] = true
	}
}
