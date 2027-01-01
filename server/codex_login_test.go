package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// codexFake plays OpenAI's sign-in server and the subscription backend for the
// handler tests. It is deliberately small: the protocol itself is covered in
// agent/codex_gateway_test.go; here it only has to be realistic enough for the
// server's HTTP paths (sign-in endpoints, model list, connection test, saved
// profile).
type codexFake struct {
	auth      *httptest.Server
	backend   *httptest.Server
	mu        sync.Mutex
	seq       int
	valid     map[string]bool // access tokens the backend accepts
	issued    int             // sign-ins issued
	done      bool            // device login finished
	models    int             // /models calls
	replies   int             // /responses calls
	noRefresh bool            // the refresh token was revoked: refresh answers invalid_grant
	// pfx makes every fake's tokens unique, so tests never share the agent
	// package's token state (keyed by the sign-in blob when no profile is named).
	pfx string
}

func newCodexFake(t *testing.T) *codexFake {
	f := &codexFake{valid: map[string]bool{}, pfx: fmt.Sprintf("t%d-", time.Now().UnixNano())}
	f.auth = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			io.WriteString(w, `{"device_auth_id":"dev-1","user_code":"CODE-1","interval":"1"}`)
		case "/api/accounts/deviceauth/token":
			var poll struct {
				DeviceAuthID string `json:"device_auth_id"`
				UserCode     string `json:"user_code"`
			}
			_ = json.NewDecoder(r.Body).Decode(&poll)
			if poll.DeviceAuthID != "dev-1" || poll.UserCode != "CODE-1" {
				w.WriteHeader(http.StatusBadRequest) // unknown login
				return
			}
			f.mu.Lock()
			done := f.done
			f.mu.Unlock()
			if !done {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			io.WriteString(w, `{"authorization_code":"c1","code_verifier":"v1"}`)
		case "/oauth/token":
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			defer f.mu.Unlock()
			if strings.Contains(string(body), "grant_type=refresh_token") {
				if f.noRefresh || !strings.Contains(string(body), "refresh_token="+f.pfx+"r1") {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				delete(f.valid, f.pfx+"a1")
				f.valid[f.pfx+"a2"] = true
				io.WriteString(w, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, f.pfx+"a2", f.pfx+"r2"))
				return
			}
			f.seq++
			f.issued++
			f.valid[f.pfx+fmt.Sprintf("a%d", f.seq)] = true
			io.WriteString(w, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"id_token":"%s","expires_in":3600}`, f.pfx+fmt.Sprintf("a%d", f.seq), f.pfx+fmt.Sprintf("r%d", f.seq), codexFakeJWT))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	f.backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		valid := f.valid[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !valid || r.Header.Get("ChatGPT-Account-ID") != "acct-1" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"token_expired"}}`)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			f.mu.Lock()
			f.models++
			f.mu.Unlock()
			io.WriteString(w, `{"models":[{"slug":"gpt-codex-test","context_window":400000,"max_output_tokens":128000}]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses"):
			f.mu.Lock()
			f.replies++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"+
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.auth.Close)
	t.Cleanup(f.backend.Close)
	return f
}

// codexFakeJWT carries the account id and email claims the gateway reads.
const codexFakeJWT = "eyJhbGciOiJub25lIn0.eyJjaGF0Z3B0X2FjY291bnRfaWQiOiJhY2N0LTEiLCJlbWFpbCI6InVzZXJAZXhhbXBsZS5jb20ifQ.sig"

func (f *codexFake) use(t *testing.T) {
	t.Helper()
	t.Setenv(agent.EnvCodexIssuer, f.auth.URL)
	t.Setenv(agent.EnvCodexBackendURL, f.backend.URL+"/backend-api/codex")
}

// blob is a sign-in blob the fake backend accepts.
func (f *codexFake) blob(t *testing.T) string {
	t.Helper()
	// SavedAt is unique per fake: a provider built from this blob is never
	// confused with an earlier test's sign-in.
	blob, err := (agent.CodexAuth{AuthMode: "chatgpt", AccessToken: f.pfx + "a1", RefreshToken: f.pfx + "r1", IDToken: codexFakeJWT,
		AccountID: "acct-1", Email: "user@example.com", ExpiresAt: 1, SavedAt: time.Now().UnixNano()}).Blob()
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.valid[f.pfx+"a1"] = true
	f.seq = 1
	f.mu.Unlock()
	return blob
}

func codexTestServer(t *testing.T) *Server {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	s := New(t.Context(), m, t.TempDir(), t.TempDir(), t.TempDir())
	s.allowLoopbackModels = true // the fakes listen on loopback (test-only guard seam)
	return s
}

func call(t *testing.T, handler http.HandlerFunc, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/llm/x", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// The device login: start → pending → complete, with the sign-in blob handed
// to the browser exactly once.
func TestCodexLoginHandlers(t *testing.T) {
	f := newCodexFake(t)
	f.use(t)
	s := codexTestServer(t)

	code, out := call(t, s.pgCodexLoginStart, map[string]any{})
	if code != 200 || out["ok"] != true || out["login_url"] != f.auth.URL+"/codex/device" || out["user_code"] != "CODE-1" || out["device_auth_id"] != "dev-1" || out["interval"] != float64(1) {
		t.Fatalf("start: HTTP %d %v", code, out)
	}
	poll := func() map[string]any {
		_, out := call(t, s.pgCodexLoginPoll, map[string]any{"device_auth_id": out["device_auth_id"], "user_code": "CODE-1"})
		return out
	}
	if pending := poll(); pending["ok"] != true || pending["status"] != "pending" || pending["auth"] != nil {
		t.Fatalf("pending poll: %v", pending)
	}
	f.mu.Lock()
	f.done = true
	f.mu.Unlock()
	done := poll()
	if done["ok"] != true || done["status"] != "complete" || done["auth"] == "" {
		t.Fatalf("complete poll: %v", done)
	}
	a, err := agent.ParseCodexAuth(done["auth"].(string))
	if err != nil || a.AccessToken == "" || a.RefreshToken == "" || a.AccountID != "acct-1" || a.Email != "user@example.com" {
		t.Fatalf("sign-in blob: %+v err=%v", a, err)
	}
	if done["hint"] != "ChatGPT sign-in · user@example.com" {
		t.Fatalf("hint=%v", done["hint"])
	}
	// Malformed bodies are client errors; a proxy the guard refuses is reported, not dialed.
	if code, _ := call(t, s.pgCodexLoginPoll, map[string]any{"device_auth_id": "", "user_code": "x"}); code != 200 {
		t.Fatalf("empty poll: HTTP %d", code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/llm/codex/login", strings.NewReader("{not json"))
	rec := httptest.NewRecorder()
	s.pgCodexLoginStart(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON: HTTP %d", rec.Code)
	}
	s.allowLoopbackModels = false
	_, refused := call(t, s.pgCodexLoginStart, map[string]any{"proxy": "http://127.0.0.1:9"})
	if refused["ok"] != false || refused["error"] == "" {
		t.Fatalf("a loopback proxy was accepted: %v", refused)
	}
	s.allowLoopbackModels = true
	_, bad := call(t, s.pgCodexLoginPoll, map[string]any{"device_auth_id": "dev-x", "user_code": "nope"})
	if bad["ok"] != false || bad["status"] != "error" {
		t.Fatalf("unknown login: %v", bad)
	}
}

// POST /api/llm/models for the subscription format: with the form's sign-in,
// with the stored profile's, and the message when there is none.
func TestCodexListModelsHandler(t *testing.T) {
	f := newCodexFake(t)
	f.use(t)
	s := codexTestServer(t)
	blob := f.blob(t)

	_, out := call(t, s.pgListModels, map[string]any{"provider": "codex-chatgpt", "api_key": blob, "base_url": ""})
	if out["ok"] != true {
		t.Fatalf("list models: %v", out)
	}
	models, _ := out["models"].([]any)
	if len(models) != 1 || models[0] != "gpt-codex-test" {
		t.Fatalf("models=%v", out["models"])
	}
	if limits, _ := out["limits"].(map[string]any); limits["gpt-codex-test"].(map[string]any)["context_window"] != float64(400000) {
		t.Fatalf("limits=%v", out["limits"])
	}
	// A typed base URL never redirects the request: the endpoint is fixed.
	if _, out = call(t, s.pgListModels, map[string]any{"provider": "codex-chatgpt", "api_key": blob, "base_url": "https://attacker.example/v1"}); out["ok"] != true {
		t.Fatalf("typed base URL broke the fixed endpoint: %v", out)
	}
	if _, out = call(t, s.pgListModels, map[string]any{"provider": "codex-chatgpt", "api_key": ""}); out["ok"] != false || !strings.Contains(out["error"].(string), "sign in with ChatGPT") {
		t.Fatalf("missing sign-in: %v", out)
	}
	if _, out = call(t, s.pgListModels, map[string]any{"provider": "codex-chatgpt", "api_key": "sk-not-a-sign-in"}); out["ok"] != false {
		t.Fatalf("an API key listed subscription models: %v", out)
	}
	f.mu.Lock()
	calls := f.models
	f.mu.Unlock()
	if calls != 2 {
		t.Fatalf("model list calls=%d", calls)
	}
}

// The connection test button for a draft subscription profile, through the
// real provider stack (agentcore run) and the server's URL guard.
func TestCodexConnectionTest(t *testing.T) {
	f := newCodexFake(t)
	f.use(t)
	s := codexTestServer(t)
	blob := f.blob(t)
	code, out := call(t, s.testLLM, map[string]any{"provider": "codex-chatgpt", "model": "gpt-codex-test", "api_key": blob})
	if code != 200 || out["ok"] != true || out["reply"] != "OK" {
		t.Fatalf("connection test: HTTP %d %v", code, out)
	}
	_, out = call(t, s.testLLM, map[string]any{"provider": "codex-chatgpt", "model": "gpt-codex-test", "api_key": "sk-not-a-sign-in"})
	if out["ok"] != false || !strings.Contains(out["error"].(string), "sign-in") {
		t.Fatalf("API key as sign-in: %v", out)
	}
	// A revoked sign-in (the refresh token too): a clear failure asking for a new one.
	f.mu.Lock()
	f.noRefresh = true
	delete(f.valid, f.pfx+"a1")
	f.mu.Unlock()
	_, out = call(t, s.testLLM, map[string]any{"provider": "codex-chatgpt", "model": "gpt-codex-test", "api_key": blob})
	if out["ok"] != false || !strings.Contains(out["error"].(string), "sign in") {
		t.Fatalf("revoked sign-in: %v", out)
	}
	f.mu.Lock()
	f.noRefresh = false
	f.mu.Unlock()
	// Non-streaming profiles work too: the gateway assembles the stream.
	_, out = call(t, s.testLLM, map[string]any{"provider": "codex-chatgpt", "model": "gpt-codex-test", "api_key": f.blob(t), "streaming": false})
	if out["ok"] != true {
		t.Fatalf("non-streaming test: %v", out)
	}
}

// A saved subscription profile, end to end against the profile store: the
// handler's validation, the stored label, the stored sign-in used by the
// model list and the connection test, and a refresh written back to the row.
func TestCodexSavedProfileEndToEnd(t *testing.T) {
	skipWithoutDSN(t)
	f := newCodexFake(t)
	f.use(t)
	s := codexTestServer(t)
	if s.m.pg == nil {
		db.SkipNoPG(t)
	}
	pg := s.m.pg
	blob := f.blob(t)
	save := func(body map[string]any) (int, map[string]any) {
		body["name"] = "t-codex-profile"
		body["format"] = "codex-chatgpt"
		return call(t, s.pgSaveProfile, body)
	}
	cleanup := func(id float64) { _, _ = pg.Exec(`DELETE FROM llm_profiles WHERE id=$1`, int64(id)) }

	// Validation: no sign-in, an API key instead of a sign-in, no model.
	for name, body := range map[string]map[string]any{
		"no sign-in":   {"model": "gpt-codex-test", "api_key": ""},
		"api key":      {"model": "gpt-codex-test", "api_key": "sk-live-abcdefghijklmnopqrstuvwxyz"},
		"broken blob":  {"model": "gpt-codex-test", "api_key": "{\"access_token\":"},
		"no model":     {"api_key": blob},
		"garbage json": {"model": "m", "api_key": "not json"},
	} {
		if code, out := save(body); code != http.StatusBadRequest {
			cleanup(0)
			t.Fatalf("%s: accepted with HTTP %d %v", name, code, out)
		}
	}
	code, out := save(map[string]any{"model": "gpt-codex-test", "api_key": blob, "base_url": "https://attacker.example/v1"})
	if code != 200 {
		t.Fatalf("save: HTTP %d %v", code, out)
	}
	id := int64(out["id"].(float64))
	t.Cleanup(func() { cleanup(float64(id)) })
	stored, err := pg.ProfileByID(id)
	if err != nil || stored == nil {
		t.Fatalf("stored profile: %v %v", stored, err)
	}
	if stored.Format != "codex-chatgpt" || stored.APIKey != blob || stored.BaseURL != agent.CodexBackendURL() {
		t.Fatalf("stored profile: format=%q base=%q key=%q", stored.Format, stored.BaseURL, stored.APIKey)
	}
	var hint string
	if err := pg.QueryRow(`SELECT api_key_hint FROM llm_profiles WHERE id=$1`, id).Scan(&hint); err != nil || hint != "ChatGPT sign-in · user@example.com" {
		t.Fatalf("stored hint=%q err=%v", hint, err)
	}
	// The list never carries the blob, and labels the profile by account.
	list, err := pg.ListProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.ID != id {
			continue
		}
		raw, _ := json.Marshal(llmProfileDTO(p))
		if strings.Contains(string(raw), "access_token") || strings.Contains(string(raw), "refresh_token") {
			t.Fatalf("profile list exposed the sign-in: %s", raw)
		}
		if !strings.Contains(string(raw), "ChatGPT sign-in · user@example.com") {
			t.Fatalf("profile list lacks the account label: %s", raw)
		}
	}
	// Stored sign-in for the model list and the connection test (form key empty).
	_, models := call(t, s.pgListModels, map[string]any{"provider": "codex-chatgpt", "api_key": "", "profile_id": id})
	if models["ok"] != true {
		t.Fatalf("model list with the stored sign-in: %v", models)
	}
	_, test := call(t, s.testLLM, map[string]any{"provider": "codex-chatgpt", "model": "gpt-codex-test", "api_key": "", "profile_id": id})
	if test["ok"] != true {
		t.Fatalf("connection test with the stored sign-in: %v", test)
	}
	// Editing without a new sign-in keeps the stored one; switching the format away needs a key.
	if code, _ := save(map[string]any{"id": id, "model": "gpt-codex-test", "api_key": ""}); code != 200 {
		t.Fatalf("edit keeping the sign-in: HTTP %d", code)
	}
	if code, _ := call(t, s.pgSaveProfile, map[string]any{"id": id, "name": "t-codex-profile", "format": "openai", "model": "gpt-4o", "api_key": ""}); code != http.StatusBadRequest {
		t.Fatalf("format switch without a key accepted: HTTP %d", code)
	}
	// The running provider: built like the engine builds it, it refreshes a
	// revoked token and the rotated sign-in lands in the profile row.
	f.mu.Lock()
	delete(f.valid, f.pfx+"a1") // revoked ahead of its expiry
	f.mu.Unlock()
	loaded, err := pg.ProfileByID(id)
	if err != nil {
		t.Fatal(err)
	}
	cfg, ok := s.profileConfig(loaded)
	if !ok || cfg.CodexAuthID != agent.CodexProfileAuthID(id) {
		t.Fatalf("profile config: ok=%v id=%q", ok, cfg.CodexAuthID)
	}
	cfg = s.guardModelConfig(cfg)
	if cfg.CodexAuthSink == nil {
		t.Fatal("the guarded provider has no sign-in sink")
	}
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	msg, _, _, err := prov.Complete(context.Background(), llm.CompletionRequest{System: []string{"You are a test."}, Messages: []llm.Message{llm.UserText("ping")}})
	if err != nil || msg.Text() != "OK" {
		t.Fatalf("provider call: %v %q", err, msg.Text())
	}
	refreshed, err := pg.ProfileByID(id)
	if err != nil {
		t.Fatal(err)
	}
	a, err := agent.ParseCodexAuth(refreshed.APIKey)
	if err != nil || a.RefreshToken != f.pfx+"r2" || a.AccessToken != f.pfx+"a2" {
		t.Fatalf("refreshed sign-in not stored: %+v err=%v", a, err)
	}
	if err := pg.QueryRow(`SELECT api_key_hint FROM llm_profiles WHERE id=$1`, id).Scan(&hint); err != nil || hint != "ChatGPT sign-in · user@example.com" {
		t.Fatalf("refresh changed the label: %q err=%v", hint, err)
	}
	// The stored blob is sealed at rest.
	var raw string
	if err := pg.QueryRow(`SELECT api_key FROM llm_profiles WHERE id=$1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "refresh_token") || raw == refreshed.APIKey {
		t.Fatalf("the sign-in is stored in plain text: %q", raw)
	}
}
