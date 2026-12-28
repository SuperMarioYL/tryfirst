// Package gate is the host-side model gateway for live mode. The container
// only ever holds a per-run ephemeral token; the operator's upstream credential
// stays in this process, and the run is cut at a request, token and time cap.
package gate

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/SuperMarioYL/tryfirst/internal/plan"
)

// Environment variables that configure the operator-held upstream. With either
// missing, live mode fails closed before a container starts.
const (
	EnvUpstreamBaseURL = "TRYFIRST_UPSTREAM_BASE_URL"
	EnvUpstreamAPIKey  = "TRYFIRST_UPSTREAM_API_KEY"
)

// Limits are the per-run caps enforced by the gate.
type Limits struct {
	MaxRequests int
	MaxTokens   int
	TimeLimit   time.Duration
}

// DefaultLimits match the documented caps: 20 requests, 50k tokens, 90s.
func DefaultLimits() Limits {
	return Limits{MaxRequests: 20, MaxTokens: 50_000, TimeLimit: 90 * time.Second}
}

// Gate proxies model calls and enforces Limits.
type Gate struct {
	upstream    *url.URL
	upstreamKey string
	limits      Limits
	token       string
	client      *http.Client

	mu               sync.Mutex
	requests         int
	promptTokens     int
	completionTokens int
	deadline         time.Time
	capped           bool
	capHit           bool
	stopped          chan struct{}
	stopClosed       bool

	timer    *time.Timer
	listener net.Listener
	server   *http.Server
}

// FromEnvironment builds a gate from the operator environment. An unset
// upstream is an error so live mode stops before any container exists.
func FromEnvironment() (*Gate, error) {
	base := strings.TrimSpace(os.Getenv(EnvUpstreamBaseURL))
	key := strings.TrimSpace(os.Getenv(EnvUpstreamAPIKey))
	if base == "" || key == "" {
		return nil, fmt.Errorf("live model mode needs %s and %s; no container was started", EnvUpstreamBaseURL, EnvUpstreamAPIKey)
	}
	return New(base, key, DefaultLimits())
}

// New builds a gate pointed at the operator's upstream.
func New(upstreamBaseURL, upstreamKey string, limits Limits) (*Gate, error) {
	parsed, err := url.Parse(strings.TrimSpace(upstreamBaseURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid upstream base URL %q", upstreamBaseURL)
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	parsed.RawQuery = ""
	if limits.MaxRequests <= 0 {
		limits.MaxRequests = DefaultLimits().MaxRequests
	}
	if limits.MaxTokens <= 0 {
		limits.MaxTokens = DefaultLimits().MaxTokens
	}
	if limits.TimeLimit <= 0 {
		limits.TimeLimit = DefaultLimits().TimeLimit
	}
	token, err := ephemeralToken()
	if err != nil {
		return nil, err
	}
	return &Gate{
		upstream:    parsed,
		upstreamKey: upstreamKey,
		limits:      limits,
		token:       token,
		client:      &http.Client{Timeout: 60 * time.Second},
		stopped:     make(chan struct{}),
	}, nil
}

func ephemeralToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "tryfirst-" + hex.EncodeToString(buf), nil
}

// Start binds the gate on an ephemeral loopback port and arms the time limit,
// so the gate stops even when no further request arrives.
func (g *Gate) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("gate listen: %w", err)
	}
	g.listener = ln
	g.mu.Lock()
	g.deadline = time.Now().Add(g.limits.TimeLimit)
	g.timer = time.AfterFunc(g.limits.TimeLimit, g.expire)
	g.mu.Unlock()
	g.server = &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = g.server.Serve(ln) }()
	return nil
}

// Close stops the gate.
func (g *Gate) Close() {
	g.mu.Lock()
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.mu.Unlock()
	if g.server != nil {
		_ = g.server.Close()
	}
}

// expire marks the time limit as reached. The timer runs independently of
// incoming requests so an idle demo still ends at the cap.
func (g *Gate) expire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.markCappedLocked()
}

// Done is closed as soon as any cap is reached, including the time limit with
// no incoming request. The CLI selects on it to cancel the sandbox run.
func (g *Gate) Done() <-chan struct{} { return g.stopped }

// Addr is the loopback address the container calls, e.g. 127.0.0.1:53412.
func (g *Gate) Addr() string {
	if g.listener == nil {
		return ""
	}
	return g.listener.Addr().String()
}

// Port is the gate's loopback port.
func (g *Gate) Port() string {
	_, port, err := net.SplitHostPort(g.Addr())
	if err != nil {
		return ""
	}
	return port
}

// Token is the ephemeral credential injected into the container.
func (g *Gate) Token() string { return g.token }

// Limits reports the caps this gate enforces, so the CLI can bound the
// sandbox timeout by the gate's time limit.
func (g *Gate) Limits() Limits { return g.limits }

// ModelCalls reports what the gate forwarded.
func (g *Gate) ModelCalls() plan.ModelCalls {
	g.mu.Lock()
	defer g.mu.Unlock()
	return plan.ModelCalls{Requests: g.requests, PromptTokens: g.promptTokens, CompletionTokens: g.completionTokens}
}

// CapHit reports whether any cap was reached, including a token or time cap
// crossed without another request arriving.
func (g *Gate) CapHit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.capHit
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(r) {
		http.Error(w, "tryfirst gate: missing or invalid run token", http.StatusUnauthorized)
		return
	}
	if !g.admit() {
		http.Error(w, "tryfirst gate: cap reached", http.StatusTooManyRequests)
		return
	}
	g.proxy(w, r)
}

func (g *Gate) authorized(r *http.Request) bool {
	if token := strings.TrimPrefix(r.Header.Get("authorization"), "Bearer "); token == g.token {
		return true
	}
	return r.Header.Get("x-api-key") == g.token
}

func (g *Gate) admit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.capped || time.Now().After(g.deadline) || g.requests >= g.limits.MaxRequests {
		g.markCappedLocked()
		return false
	}
	g.requests++
	return true
}

// markCappedLocked records that a cap was reached and closes the stop signal
// exactly once. The caller holds g.mu.
func (g *Gate) markCappedLocked() {
	g.capped = true
	g.capHit = true
	if !g.stopClosed {
		g.stopClosed = true
		close(g.stopped)
	}
}

func (g *Gate) proxy(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, "tryfirst gate: cannot read request", http.StatusBadRequest)
		return
	}
	target := *g.upstream
	target.Path = versionedPath(g.upstream.Path, r.URL.Path)
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "tryfirst gate: cannot build upstream request", http.StatusBadGateway)
		return
	}
	req.Header.Set("content-type", "application/json")
	for _, header := range []string{"anthropic-version", "anthropic-beta", "openai-beta", "accept"} {
		if v := r.Header.Get(header); v != "" {
			req.Header.Set(header, v)
		}
	}
	// The container's ephemeral token stops here; the operator credential is
	// attached only on the host side of the gate.
	req.Header.Set("authorization", "Bearer "+g.upstreamKey)
	req.Header.Set("x-api-key", g.upstreamKey)

	resp, err := g.client.Do(req)
	if err != nil {
		http.Error(w, "tryfirst gate: upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		http.Error(w, "tryfirst gate: cannot read upstream response", http.StatusBadGateway)
		return
	}
	if ct := resp.Header.Get("content-type"); ct != "" {
		w.Header().Set("content-type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
	g.addUsage(body, out, resp.Header.Get("content-type"))
}

// versionedPath joins the configured base path with the client request path so
// the /v1 version prefix is applied exactly once whether it appears in the
// base URL, in the client path, or in both.
func versionedPath(basePath, requestPath string) string {
	base := strings.TrimRight(basePath, "/")
	base = strings.TrimSuffix(base, "/v1")
	req := strings.TrimRight(requestPath, "/")
	req = strings.TrimPrefix(req, "/")
	if req == "v1" {
		req = ""
	} else {
		req = strings.TrimPrefix(req, "v1/")
	}
	out := "/v1"
	if base != "" {
		out = base + "/v1"
	}
	if req != "" {
		out += "/" + req
	}
	return out
}

type usageCounts struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
}

func (u usageCounts) prompt() int     { return u.PromptTokens + u.InputTokens }
func (u usageCounts) completion() int { return u.CompletionTokens + u.OutputTokens }

// addUsage records token usage from the upstream response and marks the gate
// capped as soon as the token cap is reached, without waiting for another
// request. Streaming bodies are parsed from their SSE events; when a stream
// carries no usage (the bundled stub), tokens are derived from the request
// body and the streamed text.
func (g *Gate) addUsage(requestBody, responseBody []byte, contentType string) {
	streaming := isEventStream(contentType, responseBody)
	var prompt, completion int
	if streaming {
		prompt, completion = streamUsage(responseBody, requestBody)
	} else {
		usage, ok := parseJSONUsage(responseBody)
		if !ok {
			return
		}
		prompt, completion = usage.prompt(), usage.completion()
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	g.promptTokens += prompt
	g.completionTokens += completion
	if g.promptTokens+g.completionTokens >= g.limits.MaxTokens {
		g.markCappedLocked()
	}
}

func parseJSONUsage(body []byte) (usageCounts, bool) {
	var envelope struct {
		Usage *usageCounts `json:"usage"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Usage == nil {
		return usageCounts{}, false
	}
	return *envelope.Usage, true
}

func isEventStream(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	for _, rawLine := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") {
			return true
		}
	}
	return false
}

// streamUsage reads SSE events for OpenAI final-chunk usage objects and
// Anthropic message_start/message_delta usage objects. Without any usage it
// falls back to counting the buffered request words and the streamed text.
func streamUsage(body, requestBody []byte) (prompt, completion int) {
	var sawUsage bool
	var text strings.Builder
	for _, rawLine := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var event struct {
			Usage   *usageCounts `json:"usage"`
			Message *struct {
				Usage *usageCounts `json:"usage"`
			} `json:"message"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		if event.Message != nil && event.Message.Usage != nil {
			prompt = max(prompt, event.Message.Usage.prompt())
			completion = max(completion, event.Message.Usage.completion())
			sawUsage = true
		}
		if event.Usage != nil {
			prompt = max(prompt, event.Usage.prompt())
			completion = max(completion, event.Usage.completion())
			sawUsage = true
		}
		for _, choice := range event.Choices {
			text.WriteString(choice.Delta.Content)
		}
		text.WriteString(event.Delta.Text)
	}
	if sawUsage {
		return prompt, completion
	}
	return requestTokens(requestBody), countWords(text.String())
}

func requestTokens(body []byte) int {
	var req struct {
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return 0
	}
	total := countWords(contentText(req.System))
	for _, message := range req.Messages {
		total += countWords(contentText(message.Content))
	}
	if total == 0 {
		total = 1
	}
	return total
}

// contentText flattens a content field that may be a string or an array of
// text blocks.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func countWords(s string) int { return len(strings.Fields(s)) }

// HostGatewayBase is the address a container reaches the host on.
func HostGatewayBase(port string) string {
	return "http://host.docker.internal:" + port
}
