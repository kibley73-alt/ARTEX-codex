package server

// ChatGPT / Codex subscription profiles (format codex-chatgpt): the sign-in
// endpoints and the pieces the generic profile handlers need. The protocol
// itself — device login, token refresh, request shaping — lives in
// agent/codex_gateway.go; this file only wires it to HTTP and the profile store.

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// codexFormat is the profile format value of a ChatGPT subscription.
const codexFormat = "codex-chatgpt"

// codexLoginRequest is the body of both sign-in calls. The proxy is optional
// and follows the same rules as a profile's proxy; device_auth_id and
// user_code come from the start reply and are presented on every poll.
type codexLoginRequest struct {
	Proxy        string `json:"proxy"`
	DeviceAuthID string `json:"device_auth_id"`
	UserCode     string `json:"user_code"`
}

// codexAuthClient builds the HTTP client for calls to OpenAI's sign-in server:
// through the model URL guard, via the optional proxy. The returned function
// releases the transport's connections when the call is done.
func (s *Server) codexAuthClient(r *http.Request, proxy string) (*http.Client, func(), error) {
	guard := newModelURLGuard(s)
	var proxyURL *url.URL
	if p := strings.TrimSpace(proxy); p != "" {
		var err error
		if proxyURL, err = guard.validateURL(r.Context(), p, "proxy"); err != nil {
			return nil, nil, err
		}
	}
	transport := s.modelTransport(guard, proxyURL)
	client, err := agent.CodexAuthClient(transport, "")
	if err != nil {
		transport.CloseIdleConnections()
		return nil, nil, err
	}
	return client, transport.CloseIdleConnections, nil
}

// pgCodexLoginStart begins a device login. The reply names the page to open
// and the one-time code to enter there. Nothing is kept on the server: the
// browser holds device_auth_id and presents it to pgCodexLoginPoll.
func (s *Server) pgCodexLoginStart(w http.ResponseWriter, r *http.Request) {
	var req codexLoginRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	client, done, err := s.codexAuthClient(r, req.Proxy)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	defer done()
	login, err := agent.StartCodexLogin(r.Context(), client)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "login_url": login.LoginURL, "user_code": login.UserCode,
		"device_auth_id": login.DeviceAuthID, "interval": login.Interval, "expires_in": login.ExpiresIn,
	})
}

// pgCodexLoginPoll reports whether the user finished the device login. Until
// then the reply is pending and the browser polls again after the start
// reply's interval; once it is complete the reply carries the sign-in blob,
// which the browser submits as the profile's key when the profile is saved
// (the server seals it like any API key).
func (s *Server) pgCodexLoginPoll(w http.ResponseWriter, r *http.Request) {
	var req codexLoginRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	client, done, err := s.codexAuthClient(r, req.Proxy)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "status": "error", "error": err.Error()})
		return
	}
	defer done()
	blob, pending, err := agent.PollCodexLogin(r.Context(), client, req.DeviceAuthID, req.UserCode)
	switch {
	case err != nil:
		writeJSON(w, 200, map[string]any{"ok": false, "status": "error", "error": err.Error()})
	case pending:
		writeJSON(w, 200, map[string]any{"ok": true, "status": "pending"})
	default:
		writeJSON(w, 200, map[string]any{"ok": true, "status": "complete", "auth": blob, "hint": agent.CodexAuthHint(blob)})
	}
}

// pgListCodexModels answers POST /api/llm/models for the codex-chatgpt
// format. The backend publishes the plan's models under its own shape, with
// the account's sign-in rather than an API key, so the generic list path
// does not apply. blob is the sign-in from the form or, when the form is
// empty, the stored profile's.
func (s *Server) pgListCodexModels(w http.ResponseWriter, r *http.Request, blob, proxy string) {
	if strings.TrimSpace(blob) == "" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "sign in with ChatGPT first"})
		return
	}
	guard := newModelURLGuard(s)
	var proxyURL *url.URL
	if p := strings.TrimSpace(proxy); p != "" {
		var err error
		if proxyURL, err = guard.validateURL(r.Context(), p, "proxy"); err != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	transport := s.modelTransport(guard, proxyURL)
	defer transport.CloseIdleConnections()
	cfg := agent.Config{Format: agent.FormatCodexChatGPT, APIKey: blob, HTTPTransport: transport}
	models, limits, err := cfg.CodexModels(r.Context())
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	result := map[string]any{"ok": true, "models": models}
	if len(limits) > 0 {
		result["limits"] = limits
	}
	writeJSON(w, 200, result)
}

// attachCodexAuthSink connects a codex-chatgpt config that belongs to a
// stored profile (Config.CodexAuthID from agent.CodexProfileAuthID) to that
// profile row, so refreshed tokens survive a restart.
func (s *Server) attachCodexAuthSink(cfg *agent.Config) {
	if cfg.Format != agent.FormatCodexChatGPT || s.m == nil || s.m.pg == nil {
		return
	}
	id, ok := agent.CodexProfileIDFromAuthID(cfg.CodexAuthID)
	if !ok {
		return
	}
	cfg.CodexAuthSink = codexProfileSink{pg: s.m.pg, id: id}
}

// codexProfileSink writes refreshed sign-in tokens back to their profile.
type codexProfileSink struct {
	pg *db.DB
	id int64
}

// SaveCodexAuth updates the profile unless it was deleted, switched to
// another format, or signed in again in the meantime: a newer sign-in is
// never overwritten by tokens refreshed from the previous one.
func (s codexProfileSink) SaveCodexAuth(expectRefreshToken, blob string) error {
	current, err := s.pg.ProfileByID(s.id)
	if err != nil {
		return err
	}
	if current == nil || current.Format != codexFormat {
		return nil
	}
	if a, err := agent.ParseCodexAuth(current.APIKey); err == nil && a.RefreshToken != expectRefreshToken {
		return nil
	}
	return s.pg.UpdateLLMProfileKey(s.id, blob)
}
