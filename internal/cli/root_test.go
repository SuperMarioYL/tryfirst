package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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

// fakeDockerOnPath installs a docker shim for the CLI and a prebuilt stub so
// tests never need a Docker daemon or the Go cross-build toolchain.
func fakeDockerOnPath(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	callLog := filepath.Join(binDir, "docker.log")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> '%s'
case "$1" in
version)
  case "$*" in
  *Server.Version*) echo "27.4.0" ;;
  *Server.Arch*) echo "arm64" ;;
  *) echo "27.4.0" ;;
  esac
  ;;
build)
  if [ "$FAKE_BUILD_FAIL" = "1" ]; then
    echo "ERROR: failed to solve: pip install . failed: exit code 1" >&2
    exit 1
  fi
  ;;
run)
  case "$FAKE_RUN" in
  ok) echo "hello-skill: ok"; exit 0 ;;
  exit7) echo "demo failing" >&2; exit 7 ;;
  long) exec sleep 5 ;;
  daemon125) echo "docker: Error response from daemon: failed to create task for container" >&2; exit 125 ;;
  esac
  ;;
kill|rm) : ;;
esac
exit 0
`, callLog)
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(binDir, "tryfirst-stub")
	if err := os.WriteFile(stub, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRYFIRST_STUB_BIN", stub)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return callLog
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func soleReceipt(t *testing.T, reportDir string) receipt.Receipt {
	t.Helper()
	entries, err := os.ReadDir(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	var jsonPaths []string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			jsonPaths = append(jsonPaths, filepath.Join(reportDir, entry.Name()))
		}
	}
	if len(jsonPaths) != 1 {
		t.Fatalf("report dir has %d JSON receipts (%v), want 1", len(jsonPaths), entries)
	}
	raw, err := os.ReadFile(jsonPaths[0])
	if err != nil {
		t.Fatal(err)
	}
	var got receipt.Receipt
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if err := receipt.Verify(got); err != nil {
		t.Fatalf("receipt does not verify: %v", err)
	}
	return got
}

func TestRunBuildFailureSealsFailsReceipt(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	callLog := fakeDockerOnPath(t)
	t.Setenv("FAKE_BUILD_FAIL", "1")

	code, stdout, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("run: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "fails · exit") {
		t.Fatalf("verdict missing:\n%s", stdout)
	}
	got := soleReceipt(t, reportDir)
	if got.Verdict != plan.VerdictFails || got.ExitCode == 0 || got.Stdout != "" {
		t.Fatalf("receipt = %+v", got)
	}
	if !strings.Contains(got.Stderr, "ERROR: failed to solve") {
		t.Fatalf("stderr missing build error: %q", got.Stderr)
	}
	calls := readLog(t, callLog)
	if strings.Contains(calls, "run --rm") {
		t.Fatalf("docker run must not start after a failed build:\n%s", calls)
	}
}

func TestRunDockerExitCodeControls(t *testing.T) {
	cases := []struct {
		name     string
		runMode  string
		verdict  string
		exitCode int
	}{
		{"runs", "ok", plan.VerdictRuns, 0},
		{"fails-exit-7", "exit7", plan.VerdictFails, 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := nodeRepo(t)
			reportDir := filepath.Join(t.TempDir(), "report")
			fakeDockerOnPath(t)
			t.Setenv("FAKE_RUN", tc.runMode)
			code, _, stderr := captureOutput(t, func() int {
				return Main([]string{"run", repo, "--report-dir", reportDir})
			})
			if code != 0 || stderr != "" {
				t.Fatalf("run: code=%d stderr=%q", code, stderr)
			}
			got := soleReceipt(t, reportDir)
			if got.Verdict != tc.verdict || got.ExitCode != tc.exitCode {
				t.Fatalf("receipt = verdict %q exit %d, want %q/%d", got.Verdict, got.ExitCode, tc.verdict, tc.exitCode)
			}
		})
	}
}

func TestRunDockerCLIFailureWritesNoReceipt(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	fakeDockerOnPath(t)
	t.Setenv("FAKE_RUN", "daemon125")

	code, _, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir})
	})
	if code == 0 || !strings.Contains(stderr, "docker: Error response from daemon") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(reportDir); !os.IsNotExist(err) {
		t.Fatalf("docker CLI failure must not write a receipt: %v", err)
	}
}

func TestRunDockerUnreachableStillFailsClosed(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	binDir := t.TempDir()
	script := "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, _, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir})
	})
	if code != 1 || !strings.Contains(stderr, "cannot reach the Docker daemon") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(reportDir); !os.IsNotExist(err) {
		t.Fatalf("daemon failure must not create a report dir: %v", err)
	}
}

func TestRunTimeoutKillsContainerAndSealsReceipt(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	callLog := fakeDockerOnPath(t)
	t.Setenv("FAKE_RUN", "long")

	code, stdout, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir, "--timeout", "200ms"})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("run: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	got := soleReceipt(t, reportDir)
	if got.Verdict != plan.VerdictFails || got.ExitCode != 124 || !strings.Contains(got.Stderr, "demo exceeded 200ms and was killed") {
		t.Fatalf("receipt = %+v", got)
	}
	calls := readLog(t, callLog)
	if strings.Contains(calls, "run --rm") {
		for _, want := range []string{"kill tryfirst-", "rm -f tryfirst-"} {
			if !strings.Contains(calls, want) {
				t.Fatalf("teardown missing %q:\n%s", want, calls)
			}
		}
	}
}

func TestRunInterruptTearsDownAndWritesNoReceipt(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	callLog := fakeDockerOnPath(t)
	t.Setenv("FAKE_RUN", "long")

	interrupted := make(chan struct{})
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			maybe, _ := os.ReadFile(callLog)
			if strings.Contains(string(maybe), "run --rm") {
				_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
				close(interrupted)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code, _, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--report-dir", reportDir})
	})
	select {
	case <-interrupted:
	case <-time.After(2 * time.Second):
		t.Fatal("docker run never started before the interrupt timeout")
	}
	if code == 0 {
		t.Fatalf("an interrupted run must exit non-zero (stderr=%q)", stderr)
	}
	if _, err := os.Stat(reportDir); !os.IsNotExist(err) {
		t.Fatalf("an interrupted run must not seal a receipt: %v", err)
	}
	calls := readLog(t, callLog)
	if strings.Contains(calls, "run --rm") {
		for _, want := range []string{"kill tryfirst-", "rm -f tryfirst-"} {
			if !strings.Contains(calls, want) {
				t.Fatalf("teardown missing %q:\n%s", want, calls)
			}
		}
	}
}

func TestRunLocalSourcesGetDistinctReceiptStems(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "a", "demo")
	second := filepath.Join(root, "b", "demo")
	for _, dir := range []string{first, second} {
		writeFile(t, dir, "SKILL.md", "---\nname: prompt-only-skill\n---\n")
	}
	reportDir := filepath.Join(root, "report")
	for _, repo := range []string{first, second} {
		code, _, stderr := captureOutput(t, func() int {
			return Main([]string{"run", repo, "--report-dir", reportDir})
		})
		if code != 0 || stderr != "" {
			t.Fatalf("run %s: code=%d stderr=%q", repo, code, stderr)
		}
	}
	entries, err := os.ReadDir(reportDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 6 {
		t.Fatalf("expected two distinct receipt triples, got %d files", len(entries))
	}
	repos := map[string]bool{}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(reportDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var got receipt.Receipt
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if err := receipt.Verify(got); err != nil {
			t.Fatalf("receipt %s does not verify: %v", entry.Name(), err)
		}
		repos[got.Plan.Repo] = true
	}
	if !repos[first] || !repos[second] {
		t.Fatalf("both sources must keep their own receipt: %v", repos)
	}
}

func TestEffectiveTimeoutBoundsLiveRunByGateLimit(t *testing.T) {
	g, err := gate.New("http://127.0.0.1:1", "k", gate.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if got := effectiveTimeout(180*time.Second, g); got != 90*time.Second {
		t.Fatalf("live timeout = %s, want 90s", got)
	}
	if got := effectiveTimeout(30*time.Second, g); got != 30*time.Second {
		t.Fatalf("shorter live timeout = %s, want 30s", got)
	}
	if got := effectiveTimeout(180*time.Second, nil); got != 180*time.Second {
		t.Fatalf("stub timeout = %s, want 180s", got)
	}
}

func TestRunLiveGateStopSealsCapHitReceipt(t *testing.T) {
	repo := nodeRepo(t)
	reportDir := filepath.Join(t.TempDir(), "report")
	callLog := fakeDockerOnPath(t)
	t.Setenv("FAKE_RUN", "long")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	old := gateFromEnvironment
	gateFromEnvironment = func() (*gate.Gate, error) {
		return gate.New(upstream.URL, "operator-key", gate.Limits{
			MaxRequests: 20,
			MaxTokens:   50_000,
			TimeLimit:   300 * time.Millisecond,
		})
	}
	defer func() { gateFromEnvironment = old }()

	code, stdout, stderr := captureOutput(t, func() int {
		return Main([]string{"run", repo, "--model", "live", "--timeout", "180s", "--report-dir", reportDir})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("run: code=%d stderr=%q stdout=%q", code, stderr, stdout)
	}
	got := soleReceipt(t, reportDir)
	if !got.CapHit || got.ExitCode != 124 || got.Verdict != plan.VerdictFails {
		t.Fatalf("receipt = cap_hit=%v exit=%d verdict=%q", got.CapHit, got.ExitCode, got.Verdict)
	}
	if got.Network != "gate" {
		t.Fatalf("network = %q", got.Network)
	}
	if !strings.Contains(got.Stderr, "model gate cap/time limit stopped the demo") {
		t.Fatalf("stderr missing gate note: %q", got.Stderr)
	}
	calls := readLog(t, callLog)
	if strings.Contains(calls, "run --rm") {
		for _, want := range []string{"kill tryfirst-", "rm -f tryfirst-"} {
			if !strings.Contains(calls, want) {
				t.Fatalf("teardown missing %q:\n%s", want, calls)
			}
		}
	}
}
