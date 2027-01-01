package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// ---- fakes: OpenAI's sign-in server and the subscription backend ----

// fakeJWT builds an unsigned JWT whose payload carries the given claims; the
// gateway reads claims for hints and expiry only.
func fakeJWT(claims map[string]any) string {
	enc := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return enc(map[string]any{"alg": "none"}) + "." + enc(claims) + ".sig"
}

// fakeOpenAI plays both of OpenAI's servers for one test: the OAuth issuer
// (device login, token exchange, refresh with rotation) and the subscription
// backend (/responses, /models). Every request is checked against the rules
// the real backend is known to enforce, and every violation fails the test.
type fakeOpenAI struct {
	auth    *httptest.Server
	backend *httptest.Server

	mu          sync.Mutex
	seq         int
	access      map[string]bool // valid access tokens
	refresh     map[string]bool // valid refresh tokens
	deviceDone  bool
	refreshes   int
	lastRefresh string
	rejectAll   bool // every access token answers 401, whatever it is
	// replies selects what /responses streams: "text" or "tool".
	replies string
	// status, when set, is answered instead of a stream (e.g. 429 bodies).
	status int
	body   string
	// requests holds each /responses request as seen on the wire.
	requests []seenRequest
	t        *testing.T
}

type seenRequest struct {
	path    string
	headers http.Header
	body    map[string]json.RawMessage
	raw     string
}

func newFakeOpenAI(t *testing.T) *fakeOpenAI {
	f := &fakeOpenAI{access: map[string]bool{}, refresh: map[string]bool{}, replies: "text", t: t}
	f.auth = httptest.NewServer(http.HandlerFunc(f.serveAuth))
	f.backend = httptest.NewServer(http.HandlerFunc(f.serveBackend))
	t.Cleanup(f.auth.Close)
	t.Cleanup(f.backend.Close)
	return f
}

// use points the gateway at the fakes for the duration of the test.
func (f *fakeOpenAI) use(t *testing.T) {
	t.Helper()
	t.Setenv(EnvCodexIssuer, f.auth.URL)
	t.Setenv(EnvCodexBackendURL, f.backend.URL+"/backend-api/codex")
	t.Setenv(EnvCodexOpenAIBeta, "")
	t.Setenv(EnvCodexOriginator, "")
}

// issue mints a sign-in and returns its blob, as the device login would.
func (f *fakeOpenAI) issue(t *testing.T, email string, expiresInSeconds int64) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	blob := f.issueLocked(email, expiresInSeconds)
	return blob
}

func (f *fakeOpenAI) issueLocked(email string, expiresIn int64) string {
	f.seq++
	access := fmt.Sprintf("access-%d", f.seq)
	refresh := fmt.Sprintf("refresh-%d", f.seq)
	f.access[access] = true
	f.refresh[refresh] = true
	auth := CodexAuth{AuthMode: "chatgpt", AccessToken: access, RefreshToken: refresh,
		IDToken:   fakeJWT(map[string]any{"chatgpt_account_id": "acct-123", "email": email}),
		AccountID: "acct-123", Email: email, SavedAt: time.Now().Unix()}
	if expiresIn != 0 { // negative = already expired
		auth.ExpiresAt = time.Now().Add(time.Duration(expiresIn) * time.Second).Unix()
	}
	blob, err := auth.Blob()
	if err != nil {
		panic(err)
	}
	return blob
}

// countRefreshes reports how many refresh exchanges the issuer has seen.
func (f *fakeOpenAI) countRefreshes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

func (f *fakeOpenAI) serveAuth(w http.ResponseWriter, r *http.Request) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	switch r.URL.Path {
	case "/api/accounts/deviceauth/usercode":
		if r.Method != http.MethodPost || !strings.Contains(string(body), codexClientID) {
			f.t.Errorf("usercode request: method=%s body=%s", r.Method, body)
		}
		writeJSON(w, `{"device_auth_id":"dev-1","user_code":"ABCD-EFGH","interval":"1"}`)
	case "/api/accounts/deviceauth/token":
		f.mu.Lock()
		done := f.deviceDone
		f.mu.Unlock()
		if !done {
			w.WriteHeader(http.StatusForbidden) // OpenAI: not yet
			return
		}
		writeJSON(w, `{"authorization_code":"code-1","code_challenge":"chal","code_verifier":"verifier-1"}`)
	case "/oauth/token":
		form, err := url.ParseQuery(string(body))
		if err != nil || r.Method != http.MethodPost {
			f.t.Errorf("token request: method=%s body=%q", r.Method, body)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if form.Get("client_id") != codexClientID {
			f.t.Errorf("token request client_id=%q", form.Get("client_id"))
		}
		switch form.Get("grant_type") {
		case "authorization_code":
			if form.Get("code") != "code-1" || form.Get("code_verifier") != "verifier-1" ||
				form.Get("redirect_uri") != f.auth.URL+"/deviceauth/callback" {
				f.t.Errorf("exchange parameters wrong: %v", form)
			}
			f.mu.Lock()
			blob := f.issueLocked("user@example.com", 3600)
			f.mu.Unlock()
			var auth CodexAuth
			_ = json.Unmarshal([]byte(blob), &auth)
			writeJSON(w, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"id_token":%q,"expires_in":3600}`,
				auth.AccessToken, auth.RefreshToken, auth.IDToken))
		case "refresh_token":
			f.mu.Lock()
			f.refreshes++
			token := form.Get("refresh_token")
			if !f.refresh[token] {
				f.mu.Unlock()
				writeStatus(w, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"The refresh token is invalid or expired."}`)
				return
			}
			// Rotate: the presented token and its access token stop working.
			delete(f.refresh, token)
			for a := range f.access {
				delete(f.access, a)
			}
			blob := f.issueLocked("user@example.com", 3600)
			var next CodexAuth
			_ = json.Unmarshal([]byte(blob), &next)
			f.lastRefresh = next.RefreshToken
			f.mu.Unlock()
			writeJSON(w, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, next.AccessToken, next.RefreshToken))
		default:
			f.t.Errorf("unexpected grant_type %q", form.Get("grant_type"))
			w.WriteHeader(http.StatusBadRequest)
		}
	default:
		f.t.Errorf("unexpected issuer request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeOpenAI) serveBackend(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status, body, replies := f.status, f.body, f.replies
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
		if r.Header.Get("Authorization") == "" || r.Header.Get("ChatGPT-Account-ID") != "acct-123" {
			f.t.Errorf("models request headers wrong: %v", r.Header)
		}
		if !f.tokenValid(r.Header.Get("Authorization")) {
			writeStatus(w, http.StatusUnauthorized, `{"error":{"message":"expired"}}`)
			return
		}
		writeJSON(w, `{"models":[{"slug":"gpt-test-codex","context_window":400000,"max_output_tokens":128000},{"slug":"gpt-test-mini","context_window":200000,"max_output_tokens":32000}]}`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses"):
		raw, _ := io.ReadAll(r.Body)
		var req map[string]json.RawMessage
		if err := json.Unmarshal(raw, &req); err != nil {
			f.t.Errorf("request is not JSON: %v", err)
		}
		f.mu.Lock()
		f.requests = append(f.requests, seenRequest{path: r.URL.Path, headers: r.Header.Clone(), body: req, raw: string(raw)})
		f.mu.Unlock()
		if !f.tokenValid(r.Header.Get("Authorization")) {
			writeStatus(w, http.StatusUnauthorized, `{"error":{"message":"token_expired"}}`)
			return
		}
		if status != 0 {
			writeStatus(w, status, body)
			return
		}
		for name := range r.Header {
			if strings.EqualFold(name, "x-api-key") || strings.EqualFold(name, "Authorization") && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer access-") {
				f.t.Errorf("unexpected credential header on the wire: %s=%q", name, r.Header.Get(name))
			}
		}
		if r.Header.Get("ChatGPT-Account-ID") != "acct-123" {
			f.t.Errorf("ChatGPT-Account-ID=%q", r.Header.Get("ChatGPT-Account-ID"))
		}
		if r.Header.Get("originator") == "" || r.Header.Get("session_id") == "" || r.Header.Get("User-Agent") == "" {
			f.t.Errorf("identifying headers missing: %v", r.Header)
		}
		if beta := r.Header.Get("OpenAI-Beta"); beta != strings.TrimSpace(os.Getenv(EnvCodexOpenAIBeta)) {
			f.t.Errorf("OpenAI-Beta=%q, want the configured value", beta)
		}
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			f.t.Errorf("Accept=%q", got)
		}
		// The subscription backend's rules.
		if string(req["store"]) != "false" || string(req["stream"]) != "true" {
			f.t.Errorf("store/stream must be false/true, got %s/%s", req["store"], req["stream"])
		}
		if instr, _ := unquote(req["instructions"]); strings.TrimSpace(instr) == "" {
			f.t.Errorf("instructions must be non-empty: %s", req["instructions"])
		}
		if !strings.HasPrefix(strings.TrimSpace(string(req["input"])), "[") {
			f.t.Errorf("input must be a list: %s", req["input"])
		}
		if string(req["model"]) != `"gpt-test-codex"` {
			f.t.Errorf("model=%s", req["model"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if replies == "tool" {
			_, _ = io.WriteString(w, sseToolReply)
			return
		}
		_, _ = io.WriteString(w, sseTextReply)
	default:
		f.t.Errorf("unexpected backend request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeOpenAI) tokenValid(header string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rejectAll {
		return false
	}
	return f.access[strings.TrimPrefix(header, "Bearer ")]
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func writeStatus(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func unquote(raw json.RawMessage) (string, error) {
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err
}

const sseTextReply = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1"}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_1"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"OK"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":12,"output_tokens":5,"input_tokens_details":{"cached_tokens":3}}}}

`

const sseToolReply = `event: response.created
data: {"type":"response.created","response":{"id":"resp_2"}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_3"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_3","output_index":0,"content_index":0,"delta":"Checking."}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"q\":\"example.com\"}"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking."}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"example.com\"}"}],"usage":{"input_tokens":20,"output_tokens":9,"input_tokens_details":{"cached_tokens":0}}}}

`

// ---- helpers ----

// codexTestConfig builds a usable config for the fake backend.
func codexTestConfig(t *testing.T, blob string) Config {
	t.Helper()
	cfg := ConfigFrom(string(FormatCodexChatGPT), "gpt-test-codex", "", blob, "")
	if cfg.Format != FormatCodexChatGPT {
		t.Fatalf("format=%v", cfg.Format)
	}
	return cfg
}

func collect(t *testing.T, prov llm.Provider, streaming bool) (llm.Message, string, llm.Usage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := llm.CompletionRequest{
		System:    []string{"You are a test."},
		Messages:  []llm.Message{llm.UserText("ping")},
		Tools:     []llm.ToolSchema{{Name: "lookup", Description: "d", InputSchema: map[string]any{"type": "object"}}},
		MaxTokens: 256,
	}
	if !streaming {
		msg, stop, usage, err := prov.Complete(ctx, req)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		return msg, stop, usage
	}
	acc := llm.NewAccumulator()
	for ev, err := range prov.Stream(ctx, req) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage
}

func lastRequest(t *testing.T, f *fakeOpenAI) seenRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("the backend received no /responses request")
	}
	return f.requests[len(f.requests)-1]
}

func requestCount(f *fakeOpenAI) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// ---- tests ----

func TestParseCodexAuth(t *testing.T) {
	access := fakeJWT(map[string]any{"exp": 1900000000, "chatgpt_account_id": "acct-9", "email": "me@example.com"})
	t.Run("artex blob", func(t *testing.T) {
		a, err := ParseCodexAuth(`{"auth_mode":"chatgpt","access_token":"` + access + `","refresh_token":"r1","saved_at":1700000000}`)
		if err != nil {
			t.Fatal(err)
		}
		if a.RefreshToken != "r1" || a.AccountID != "acct-9" || a.Email != "me@example.com" || a.ExpiresAt != 1900000000 || a.SavedAt != 1700000000 {
			t.Fatalf("claims not filled from the access token: %+v", a)
		}
	})
	t.Run("codex cli auth.json", func(t *testing.T) {
		raw := `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"` + fakeJWT(map[string]any{"email": "cli@example.com"}) + `","access_token":"` + access + `","refresh_token":"r2","account_id":"acct-7"},"last_refresh":"2026-01-02T03:04:05Z"}`
		a, err := ParseCodexAuth(raw)
		if err != nil {
			t.Fatal(err)
		}
		if a.RefreshToken != "r2" || a.AccountID != "acct-7" || a.Email != "me@example.com" || a.ExpiresAt != 1900000000 {
			t.Fatalf("auth.json not read: %+v", a)
		}
		if a.SavedAt <= 0 {
			t.Fatalf("last_refresh not used as saved_at: %+v", a)
		}
	})
	for name, raw := range map[string]string{
		"empty":       "",
		"not json":    "sk-abc",
		"broken json": `{"access_token":`,
		"no tokens":   `{"auth_mode":"chatgpt"}`,
		"null tokens": `{"tokens":null,"OPENAI_API_KEY":null}`,
	} {
		if _, err := ParseCodexAuth(raw); err == nil {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
	// An API key pasted by mistake must not pass for a sign-in.
	if _, err := ParseCodexAuth("sk-proj-abcdefghijklmnopqrstuvwxyz"); err == nil {
		t.Fatal("an API key was accepted as a sign-in")
	}
}

func TestCodexAuthHint(t *testing.T) {
	access := fakeJWT(map[string]any{"email": "who@example.com"})
	blob := `{"access_token":"` + access + `","refresh_token":"r"}`
	if got := CodexAuthHint(blob); got != "ChatGPT sign-in · who@example.com" {
		t.Fatalf("hint=%q", got)
	}
	if got := CodexAuthHint(`{"access_token":"x","refresh_token":"r"}`); got != "ChatGPT sign-in" {
		t.Fatalf("hint without claims=%q", got)
	}
	if got := CodexAuthHint("garbage"); got != "ChatGPT sign-in" {
		t.Fatalf("hint for garbage=%q", got)
	}
}

func TestConfigFromCodexIgnoresCallerBaseURL(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	cfg := ConfigFrom("codex-chatgpt", "", "https://attacker.example/v1", "blob", "http://proxy:1")
	if cfg.Format != FormatCodexChatGPT || cfg.Provider() != "codex-chatgpt" {
		t.Fatalf("format=%v provider=%q", cfg.Format, cfg.Provider())
	}
	if cfg.BaseURL != f.backend.URL+"/backend-api/codex" {
		t.Fatalf("a caller-supplied base URL reached the config: %q", cfg.BaseURL)
	}
	if cfg.Model != "" {
		t.Fatalf("codex must not invent a default model, got %q", cfg.Model)
	}
	if !cfg.NeedsAPIKey() {
		t.Fatal("codex needs its sign-in blob in the key field")
	}
}

func TestFromEnvCodex(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	blob := f.issue(t, "env@example.com", 3600)
	t.Run("with key", func(t *testing.T) {
		t.Setenv("ARTEX_LLM_PROVIDER", "codex-chatgpt")
		t.Setenv("ARTEX_LLM_API_KEY", blob)
		t.Setenv("ARTEX_LLM_MODEL", "gpt-test-codex")
		t.Setenv(EnvCodexAuthFile, "")
		cfg, ok := FromEnv()
		if !ok || cfg.Format != FormatCodexChatGPT || cfg.APIKey != blob || cfg.Model != "gpt-test-codex" {
			t.Fatalf("ok=%v cfg=%+v", ok, cfg)
		}
	})
	t.Run("model required", func(t *testing.T) {
		t.Setenv("ARTEX_LLM_PROVIDER", "codex-chatgpt")
		t.Setenv("ARTEX_LLM_API_KEY", blob)
		t.Setenv("ARTEX_LLM_MODEL", "")
		t.Setenv(EnvCodexAuthFile, "")
		if _, ok := FromEnv(); ok {
			t.Fatal("accepted a subscription config without a model")
		}
	})
	t.Run("sign-in file", func(t *testing.T) {
		resetCodexSourcesForTest()
		path := filepath.Join(t.TempDir(), "auth.json")
		if err := os.WriteFile(path, []byte(blob), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ARTEX_LLM_PROVIDER", "codex-chatgpt")
		t.Setenv("ARTEX_LLM_API_KEY", "")
		t.Setenv("ARTEX_LLM_MODEL", "gpt-test-codex")
		t.Setenv(EnvCodexAuthFile, path)
		cfg, ok := FromEnv()
		if !ok || cfg.APIKey != blob || cfg.CodexAuthFile != path {
			t.Fatalf("ok=%v file=%q cfg=%+v", ok, cfg.CodexAuthFile, cfg)
		}
		// A refresh must be written back to the file.
		prov, err := cfg.NewProvider()
		if err != nil {
			t.Fatal(err)
		}
		// Revoke the issued access token: the next request gets a 401, refreshes,
		// and the rotated tokens must land in the file.
		f.mu.Lock()
		for a := range f.access {
			delete(f.access, a)
		}
		f.mu.Unlock()
		if msg, _, _ := collect(t, prov, true); msg.Text() != "OK" {
			t.Fatalf("text=%q", msg.Text())
		}
		stored, err := ReadCodexAuthFile(path)
		if err != nil {
			t.Fatal(err)
		}
		a, err := ParseCodexAuth(stored)
		if err != nil {
			t.Fatal(err)
		}
		if f.countRefreshes() != 1 || !strings.HasPrefix(a.RefreshToken, "refresh-") || a.RefreshToken == "refresh-1" {
			t.Fatalf("refreshed tokens were not written to the file: refreshes=%d stored=%+v", f.countRefreshes(), a)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != codexAuthFilePerm {
			t.Fatalf("sign-in file permissions=%v err=%v", info.Mode().Perm(), err)
		}
	})
}

func TestCodexNewProviderRequiresModelAndSignIn(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	blob := f.issue(t, "x@example.com", 3600)
	if _, err := ConfigFrom("codex-chatgpt", "", "", blob, "").NewProvider(); err == nil || !strings.Contains(err.Error(), "no model") {
		t.Fatalf("model missing: err=%v", err)
	}
	if _, err := ConfigFrom("codex-chatgpt", "m", "", "sk-not-a-signin", "").NewProvider(); err == nil {
		t.Fatal("accepted an API key as the sign-in")
	}
	if _, err := ConfigFrom("codex-chatgpt", "m", "", "", "").NewProvider(); err == nil {
		t.Fatal("accepted an empty sign-in")
	}
}

// The whole path for a streaming call: config → provider → gateway → backend.
func TestCodexProviderStreamEndToEnd(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	blob := f.issue(t, "user@example.com", 3600)
	t.Setenv("OPENAI_API_KEY", "sk-must-never-be-sent")
	prov, err := codexTestConfig(t, blob).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.replies = "tool"
	f.mu.Unlock()
	msg, stop, usage := collect(t, prov, true)
	if text := msg.Text(); text != "Checking." {
		t.Fatalf("text=%q", text)
	}
	calls := msg.ToolUses()
	if len(calls) != 1 || calls[0].Name != "lookup" || string(calls[0].Input) != `{"q":"example.com"}` {
		t.Fatalf("tool calls=%+v", calls)
	}
	if stop != "end_turn" {
		t.Fatalf("stop=%q", stop)
	}
	if usage.InputTokens != 20 || usage.OutputTokens != 9 {
		t.Fatalf("usage=%+v", usage)
	}
	req := lastRequest(t, f)
	if req.path != "/backend-api/codex/responses" {
		t.Fatalf("path=%q", req.path)
	}
	if req.headers.Get("Authorization") != "Bearer access-1" {
		t.Fatalf("authorization=%q", req.headers.Get("Authorization"))
	}
	if strings.Contains(req.raw, "sk-must-never-be-sent") || req.headers.Get("Authorization") == "Bearer sk-must-never-be-sent" {
		t.Fatal("OPENAI_API_KEY leaked to the subscription backend")
	}
	if ua := req.headers.Get("User-Agent"); ua != DefaultCodexUserAgent {
		t.Fatalf("user agent=%q", ua)
	}
	if req.headers.Get("originator") != DefaultCodexOriginator {
		t.Fatalf("originator=%q", req.headers.Get("originator"))
	}
	if string(req.body["instructions"]) != `"You are a test."` {
		t.Fatalf("instructions=%s", req.body["instructions"])
	}
	if string(req.body["max_output_tokens"]) != "256" {
		t.Fatalf("max_output_tokens=%s", req.body["max_output_tokens"])
	}
}

// A profile's User-Agent wins over the default, and the optional beta header
// and originator follow their environment overrides.
func TestCodexProviderHeaderOverrides(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	t.Setenv(EnvCodexOpenAIBeta, "responses=v1")
	t.Setenv(EnvCodexOriginator, "artex-test")
	resetCodexSourcesForTest()
	cfg := codexTestConfig(t, f.issue(t, "u@example.com", 3600))
	cfg.UserAgent = "my-agent/1.0"
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.replies = "text"
	f.mu.Unlock()
	collect(t, prov, true)
	req := lastRequest(t, f)
	if req.headers.Get("User-Agent") != "my-agent/1.0" {
		t.Fatalf("User-Agent=%q", req.headers.Get("User-Agent"))
	}
	if req.headers.Get("OpenAI-Beta") != "responses=v1" || req.headers.Get("originator") != "artex-test" {
		t.Fatalf("overrides not applied: %v", req.headers)
	}
}

// Side questions and compaction ask for one JSON reply; the backend only
// streams, so the gateway assembles the stream for them.
func TestCodexProviderCompleteAssemblesStream(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	prov, err := codexTestConfig(t, f.issue(t, "u@example.com", 3600)).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.replies = "tool"
	f.mu.Unlock()
	msg, stop, usage := collect(t, prov, false)
	if msg.Text() != "Checking." || len(msg.ToolUses()) != 1 || stop != "tool_use" {
		t.Fatalf("assembled message=%+v stop=%q", msg, stop)
	}
	if usage.InputTokens != 20 {
		t.Fatalf("usage=%+v", usage)
	}
	req := lastRequest(t, f)
	if string(req.body["stream"]) != "true" {
		t.Fatalf("a non-streaming caller's request reached the backend with stream=%s", req.body["stream"])
	}
}

func TestCodexStreamToJSONFailures(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://backend/responses", nil)
	stream := func(body string, status int) *http.Response {
		resp := &http.Response{StatusCode: status, Status: fmt.Sprint(status), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}
		out, err := codexStreamToJSON(req, resp)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := stream(`{"error":{"message":"bad"}}`, http.StatusBadRequest); out.StatusCode != http.StatusBadRequest {
		t.Fatalf("an error status must pass through, got %d", out.StatusCode)
	}
	out := stream("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"policy violation\"}}}\n\n", http.StatusOK)
	if out.StatusCode != http.StatusInternalServerError {
		t.Fatalf("failed stream status=%d", out.StatusCode)
	}
	if body, _ := io.ReadAll(out.Body); !strings.Contains(string(body), "policy violation") {
		t.Fatalf("failure body=%s", body)
	}
	out = stream("event: response.created\ndata: {\"type\":\"response.created\"}\n\n", http.StatusOK)
	if out.StatusCode != http.StatusBadGateway {
		t.Fatalf("a stream without a terminal event must fail, got %d", out.StatusCode)
	}
	out = stream("event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"output\":[]}}\n\n", http.StatusOK)
	if out.StatusCode != http.StatusOK {
		t.Fatalf("incomplete response status=%d", out.StatusCode)
	}
	var doc map[string]any
	_ = json.NewDecoder(out.Body).Decode(&doc)
	if doc["status"] != "incomplete" {
		t.Fatalf("assembled body=%v", doc)
	}
}

func TestNormalizeCodexRequest(t *testing.T) {
	body, clientStreams, err := normalizeCodexRequest([]byte(`{"model":"m","input":[{"role":"user","content":"hi"}],"stream":false,"store":true}`))
	if err != nil || clientStreams {
		t.Fatalf("err=%v clientStreams=%v", err, clientStreams)
	}
	var got map[string]json.RawMessage
	_ = json.Unmarshal(body, &got)
	if string(got["store"]) != "false" || string(got["stream"]) != "true" || string(got["instructions"]) == "" {
		t.Fatalf("normalized=%s", body)
	}
	if _, clientStreams, err = normalizeCodexRequest([]byte(`{"input":null,"instructions":"  "}`)); err != nil || clientStreams {
		t.Fatalf("err=%v clientStreams=%v", err, clientStreams)
	}
	_ = json.Unmarshal(mustNormalize(t, `{"input":null,"instructions":"  ","stream":true}`), &got)
	if string(got["input"]) != "[]" || string(got["instructions"]) != `"You are a helpful assistant."` {
		t.Fatalf("defaults not applied: %s", got)
	}
	if _, _, err := normalizeCodexRequest([]byte(`[1,2]`)); err == nil {
		t.Fatal("accepted a non-object request")
	}
	if _, _, err := normalizeCodexRequest([]byte(`not json`)); err == nil {
		t.Fatal("accepted invalid JSON")
	}
}

func mustNormalize(t *testing.T, raw string) []byte {
	t.Helper()
	body, _, err := normalizeCodexRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// ---- sign-in ----

func TestCodexDeviceLogin(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	client := &http.Client{}
	login, err := StartCodexLogin(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	if login.LoginURL != f.auth.URL+"/codex/device" || login.UserCode != "ABCD-EFGH" || login.DeviceAuthID != "dev-1" || login.Interval != 1 || login.ExpiresIn != 900 {
		t.Fatalf("login=%+v", login)
	}
	// Before the user signs in: pending, not an error.
	blob, pending, err := PollCodexLogin(context.Background(), client, login.DeviceAuthID, login.UserCode)
	if err != nil || !pending || blob != "" {
		t.Fatalf("pending poll: blob=%q pending=%v err=%v", blob, pending, err)
	}
	f.mu.Lock()
	f.deviceDone = true
	f.mu.Unlock()
	blob, pending, err = PollCodexLogin(context.Background(), client, login.DeviceAuthID, login.UserCode)
	if err != nil || pending {
		t.Fatalf("complete poll: pending=%v err=%v", pending, err)
	}
	a, err := ParseCodexAuth(blob)
	if err != nil {
		t.Fatal(err)
	}
	if a.AccessToken == "" || a.RefreshToken == "" || a.AccountID != "acct-123" || a.Email != "user@example.com" || a.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("sign-in=%+v", a)
	}
	if _, _, err := PollCodexLogin(context.Background(), client, "", login.UserCode); err == nil {
		t.Fatal("accepted a poll without a device id")
	}
}

func TestCodexLoginServerErrors(t *testing.T) {
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()
	t.Setenv(EnvCodexIssuer, srv.URL)
	for _, tc := range []struct {
		status int
		want   string
	}{{404, "not available"}, {500, "HTTP 500"}, {200, "unexpected response"}} {
		status = tc.status
		if _, err := StartCodexLogin(context.Background(), &http.Client{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("status %d: err=%v", tc.status, err)
		}
	}
}

// ---- refresh ----

func TestRefreshCodexToken(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	prev := CodexAuth{AuthMode: "chatgpt", AccessToken: "access-1", RefreshToken: "refresh-1", AccountID: "acct-123"}
	f.mu.Lock()
	f.seq = 1
	f.access["access-1"] = true
	f.refresh["refresh-1"] = true
	f.mu.Unlock()
	next, err := refreshCodexToken(context.Background(), &http.Client{}, prev)
	if err != nil {
		t.Fatal(err)
	}
	if next.RefreshToken == "refresh-1" || next.AccessToken == "access-1" || next.AccountID != "acct-123" || next.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("refreshed=%+v", next)
	}
	// OpenAI may leave fields out: they keep their previous value.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"access_token":"access-only"}`)
	}))
	defer srv.Close()
	t.Setenv(EnvCodexIssuer, srv.URL)
	kept, err := refreshCodexToken(context.Background(), &http.Client{}, next)
	if err != nil {
		t.Fatal(err)
	}
	if kept.RefreshToken != next.RefreshToken || kept.AccessToken != "access-only" {
		t.Fatalf("fields not preserved: %+v", kept)
	}
	// A revoked refresh token asks for a new sign-in.
	t.Setenv(EnvCodexIssuer, f.auth.URL)
	if _, err := refreshCodexToken(context.Background(), &http.Client{}, CodexAuth{RefreshToken: "revoked"}); !errors.Is(err, ErrCodexSignInRequired) {
		t.Fatalf("revoked token: err=%v", err)
	}
	if _, err := refreshCodexToken(context.Background(), &http.Client{}, CodexAuth{}); !errors.Is(err, ErrCodexSignInRequired) {
		t.Fatalf("no refresh token: err=%v", err)
	}
}

// A sink records what the gateway writes back.
type recordingSink struct {
	mu     sync.Mutex
	saves  []string
	expect []string
}

func (s *recordingSink) SaveCodexAuth(expect, blob string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves = append(s.saves, blob)
	s.expect = append(s.expect, expect)
	return nil
}

func (s *recordingSink) saved() (int, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.saves) == 0 {
		return 0, "", ""
	}
	return len(s.saves), s.saves[len(s.saves)-1], s.expect[len(s.expect)-1]
}

// An expired access token is refreshed before the first request, and the
// rotated tokens are written back.
func TestCodexProviderRefreshesExpiredToken(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	blob := f.issue(t, "u@example.com", -3600) // already expired
	sink := &recordingSink{}
	cfg := codexTestConfig(t, blob)
	cfg.CodexAuthSink = sink
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.replies = "text"
	f.mu.Unlock()
	msg, _, _ := collect(t, prov, true)
	if msg.Text() != "OK" {
		t.Fatalf("text=%q", msg.Text())
	}
	if n, saved, expect := sink.saved(); n != 1 || expect != "refresh-1" || !strings.Contains(saved, `"refresh_token":"refresh-2"`) {
		t.Fatalf("sink saves=%d expect=%q saved=%s", n, expect, saved)
	}
	if lastRequest(t, f).headers.Get("Authorization") != "Bearer access-2" {
		t.Fatalf("the refreshed token was not used: %q", lastRequest(t, f).headers.Get("Authorization"))
	}
}

// A token the backend rejects is refreshed once and the request replayed;
// concurrent requests share that one refresh.
func TestCodexProviderRefreshesOnceOn401(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	blob := f.issue(t, "u@example.com", 3600)
	prov, err := codexTestConfig(t, blob).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.replies = "text"
	delete(f.access, "access-1") // revoked ahead of its expiry
	f.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acc := llm.NewAccumulator()
			for ev, err := range prov.Stream(context.Background(), llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("ping")}}) {
				if err != nil {
					errs <- err
					return
				}
				acc.Add(ev)
			}
			if acc.Message().Text() != "OK" {
				errs <- fmt.Errorf("text=%q", acc.Message().Text())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := f.countRefreshes(); n != 1 {
		t.Fatalf("expected one shared refresh, got %d", n)
	}
}

// Two providers built from the same profile share one token state; the
// newer sign-in replaces the older one.
func TestCodexTokenSourceSharedPerProfile(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	first := f.issue(t, "first@example.com", 3600)
	cfgA := codexTestConfig(t, first)
	cfgA.CodexAuthID = CodexProfileAuthID(7)
	cfgB := codexTestConfig(t, first)
	cfgB.CodexAuthID = CodexProfileAuthID(7)
	srcA, err := codexTokenSourceFor(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := codexTokenSourceFor(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	if srcA != srcB {
		t.Fatal("providers for one profile did not share a token state")
	}
	if id, ok := CodexProfileIDFromAuthID(CodexProfileAuthID(7)); !ok || id != 7 {
		t.Fatalf("profile id round trip: %d %v", id, ok)
	}
	if _, ok := CodexProfileIDFromAuthID("file:/x"); ok {
		t.Fatal("a file identity was taken for a profile")
	}
	time.Sleep(2 * time.Millisecond)
	second := f.issue(t, "second@example.com", 3600)
	srcNew, err := codexTokenSourceFor(codexTestConfig(t, second))
	if err != nil {
		t.Fatal(err)
	}
	_ = srcNew
	srcA.mu.Lock()
	email := srcA.auth.Email
	srcA.mu.Unlock()
	if email != "first@example.com" {
		t.Fatalf("a config with another identity replaced the shared state: %q", email)
	}
}

// A sign-in that the backend keeps rejecting is reported as needing a new
// sign-in, not retried forever.
func TestCodexProviderPersistent401(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	prov, err := codexTestConfig(t, f.issue(t, "u@example.com", 3600)).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.rejectAll = true
	f.mu.Unlock()
	_, _, _, err = prov.Complete(context.Background(), llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("ping")}})
	if err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Fatalf("err=%v", err)
	}
	if n := f.countRefreshes(); n != 1 {
		t.Fatalf("one refresh attempt expected, got %d", n)
	}
}

// The plan's usage limit is a quota: ARTEX fails over instead of retrying a
// limit that resets after hours. Ordinary rate limits stay rate limits.
func TestCodexUsageLimitIsQuota(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	prov, err := codexTestConfig(t, f.issue(t, "u@example.com", 3600)).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	call := func() error {
		_, _, _, err := prov.Complete(context.Background(), llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("ping")}})
		return err
	}
	f.mu.Lock()
	f.status, f.body = http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached. Please try again in 2h."}}`
	f.mu.Unlock()
	err = call()
	if err == nil || !IsQuotaExhaustedMessage(err.Error()) {
		t.Fatalf("usage limit not reported as quota: err=%v", err)
	}
	f.mu.Lock()
	f.body = `{"error":{"type":"rate_limit_error","message":"Too many requests per minute"}}`
	f.mu.Unlock()
	err = call()
	if err == nil || IsQuotaExhaustedMessage(err.Error()) {
		t.Fatalf("an ordinary rate limit was reported as quota: err=%v", err)
	}
}

func TestCodexModels(t *testing.T) {
	f := newFakeOpenAI(t)
	f.use(t)
	resetCodexSourcesForTest()
	cfg := codexTestConfig(t, f.issue(t, "u@example.com", 3600))
	models, limits, err := cfg.CodexModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0] != "gpt-test-codex" || models[1] != "gpt-test-mini" {
		t.Fatalf("models=%v", models)
	}
	if l := limits["gpt-test-codex"]; l.ContextWindow != 400000 || l.MaxOutputTokens != 128000 {
		t.Fatalf("limits=%+v", l)
	}
	// An expired token is refreshed for the model list too.
	f.mu.Lock()
	delete(f.access, "access-1")
	f.mu.Unlock()
	if _, _, err := cfg.CodexModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.countRefreshes(); n != 1 {
		t.Fatalf("refreshes=%d", n)
	}
	if _, _, err := parseCodexModels([]byte(`{"models":[]}`)); err == nil {
		t.Fatal("accepted an empty model list")
	}
	if m, _, err := parseCodexModels([]byte(`{"data":[{"id":"x"}]}`)); err != nil || len(m) != 1 {
		t.Fatalf("openai shape: %v %v", m, err)
	}
}

func TestCodexFileSinkKeepsNewerSignIn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	newer := `{"auth_mode":"chatgpt","access_token":"a","refresh_token":"new-login","saved_at":2000000000}`
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (codexFileSink{path: path}).SaveCodexAuth("old-login", `{"refresh_token":"rotated"}`); err != nil {
		t.Fatal(err)
	}
	if stored, _ := ReadCodexAuthFile(path); stored != newer {
		t.Fatalf("a newer sign-in was overwritten: %s", stored)
	}
	if err := os.WriteFile(path, []byte(`{"refresh_token":"old-login"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (codexFileSink{path: path}).SaveCodexAuth("old-login", `{"refresh_token":"rotated"}`); err != nil {
		t.Fatal(err)
	}
	if stored, _ := ReadCodexAuthFile(path); stored != `{"refresh_token":"rotated"}` {
		t.Fatalf("rotated tokens not written: %s", stored)
	}
}

func TestCodexOAuthErrorMessages(t *testing.T) {
	err := codexOAuthError(http.StatusBadRequest, []byte(`{"error":"invalid_grant","error_description":"expired"}`))
	if !errors.Is(err, ErrCodexSignInRequired) {
		t.Fatalf("invalid_grant: %v", err)
	}
	if err := codexOAuthError(http.StatusInternalServerError, []byte(`{"error":"server_error"}`)); err == nil || !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "server_error") {
		t.Fatalf("server error: %v", err)
	}
	// The request's secrets never appear in an error.
	if err := codexOAuthError(http.StatusBadRequest, []byte(`{"error_description":"refresh-1 is bad"}`)); strings.Contains(err.Error(), "token=") {
		t.Fatalf("error echoes a request: %v", err)
	}
}

func TestCodexGatewayPassesThroughOtherRequests(t *testing.T) {
	var seen string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r.URL.Path
		return &http.Response{StatusCode: http.StatusTeapot, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	gw := &codexGatewayTransport{base: base, backend: "http://x", source: &codexTokenSource{}}
	resp, err := gw.RoundTrip(httptest.NewRequest(http.MethodGet, "http://x/other", nil))
	if err != nil || resp.StatusCode != http.StatusTeapot || seen != "/other" {
		t.Fatalf("resp=%v err=%v seen=%q", resp, err, seen)
	}
}
