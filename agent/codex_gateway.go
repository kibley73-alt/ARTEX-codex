// ChatGPT / Codex subscription as a provider format.
//
// A ChatGPT subscription has no API key. The official Codex CLI signs in with
// ChatGPT (an OAuth device login) and then calls
// https://chatgpt.com/backend-api/codex with the account's bearer token. This
// file adds exactly that as a profile format, on top of the OpenAI Responses
// wire format the SDK already speaks (llm.FormatOpenAIResponses): the
// transport below supplies the sign-in (tokens, refresh, headers) and shapes
// each request the way the subscription backend requires. Everything else
// (profiles, pooling, failover, the connection test) treats it like any other
// key-bearing format, where the "key" is the sealed sign-in blob.
//
// Wire rules of the subscription backend, each enforced by the transport:
//   - store must be false and stream must be true; a caller that asked for a
//     non-streaming reply (compaction, side questions) gets the stream
//     assembled back into one JSON response.
//   - instructions must be non-empty and input must be a list.
//   - Authorization carries the OAuth access token, with the account id in
//     ChatGPT-Account-ID.
//
// OpenAI rotates the refresh token on every refresh, so refreshed tokens are
// written back to where they came from (CodexAuthSink); a sign-in that is
// never written back stops working after the next restart.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// FormatCodexChatGPT is the profile format backed by a ChatGPT subscription.
const FormatCodexChatGPT llm.Format = "codex-chatgpt"

const (
	// DefaultCodexIssuer is OpenAI's OAuth issuer (sign-in, token exchange and
	// refresh). ARTEX_CODEX_ISSUER overrides it.
	DefaultCodexIssuer = "https://auth.openai.com"
	// DefaultCodexBackend is the subscription backend; the provider appends
	// /responses and the model list /models. ARTEX_CODEX_BACKEND_URL overrides it.
	DefaultCodexBackend = "https://chatgpt.com/backend-api/codex"
	// codexClientID is the public OAuth client id of the Codex CLI; the
	// subscription backend accepts tokens issued to it (and to no other client).
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// codexPlaceholderKey is handed to the SDK in place of an API key. The
	// transport sets the real Authorization header; a concrete value only keeps
	// the SDK from falling back to OPENAI_API_KEY.
	codexPlaceholderKey = "codex-chatgpt"
	// DefaultCodexUserAgent and DefaultCodexOriginator identify this client to
	// OpenAI. A profile's User-Agent overrides the former; ARTEX_CODEX_ORIGINATOR
	// the latter.
	DefaultCodexUserAgent  = "artex-codex/1.0"
	DefaultCodexOriginator = "artex"
	// codexFallbackInstructions is sent when a request carries no system prompt;
	// the backend rejects an empty instructions field.
	codexFallbackInstructions = "You are a helpful assistant."
	// codexLoginTimeout bounds a device login; OpenAI expires the code after
	// 15 minutes.
	codexLoginTimeout = 15 * time.Minute
	// codexAuthCallTimeout bounds one call to the OAuth issuer.
	codexAuthCallTimeout = 45 * time.Second
	// codexRefreshSkew refreshes an access token this long before it expires.
	codexRefreshSkew = 2 * time.Minute
	// codexMaxStreamBytes bounds a stream assembled into one JSON response,
	// matching the SDK's own cap on a non-streaming body.
	codexMaxStreamBytes = 64 << 20
)

// EnvCodexIssuer / EnvCodexBackendURL / EnvCodexOriginator / EnvCodexOpenAIBeta
// are operator overrides for the endpoints and identifiers above. They exist
// so a change on OpenAI's side can be followed without a code change; the
// OpenAI-Beta header is not sent unless its value is set.
const (
	EnvCodexIssuer       = "ARTEX_CODEX_ISSUER"
	EnvCodexBackendURL   = "ARTEX_CODEX_BACKEND_URL"
	EnvCodexOriginator   = "ARTEX_CODEX_ORIGINATOR"
	EnvCodexOpenAIBeta   = "ARTEX_CODEX_OPENAI_BETA"
	EnvCodexAuthFile     = "ARTEX_CODEX_AUTH_FILE"
	codexAuthFilePerm    = 0o600
	codexProviderName    = "codex-chatgpt"
	codexModelsClientVer = "0.0.0"
)

// ErrCodexSignInRequired reports a sign-in that OpenAI no longer accepts (the
// refresh token was revoked or rotated elsewhere). The user must sign in again.
var ErrCodexSignInRequired = errors.New("ChatGPT sign-in is no longer valid; sign in with ChatGPT again")

// CodexIssuer returns the OAuth issuer for sign-in, exchange and refresh.
func CodexIssuer() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvCodexIssuer)), "/"); v != "" {
		return v
	}
	return DefaultCodexIssuer
}

// CodexBackendURL returns the subscription backend base URL (no trailing slash).
func CodexBackendURL() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvCodexBackendURL)), "/"); v != "" {
		return v
	}
	return DefaultCodexBackend
}

// CodexAuth is the ChatGPT sign-in stored for a profile. Its JSON form is what
// the profile's key field holds (sealed at rest like an API key). It accepts
// the Codex CLI's ~/.codex/auth.json as input, so a sign-in made there can be
// pasted instead of repeating the device login.
type CodexAuth struct {
	AuthMode     string `json:"auth_mode"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token,omitempty"`
	AccountID    string `json:"account_id,omitempty"`
	Email        string `json:"email,omitempty"`
	// ExpiresAt is the access token's expiry (unix seconds); 0 = unknown, in
	// which case the token is refreshed only after the backend rejects it.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// SavedAt is when this blob was written (unix seconds). Two token states
	// for one profile are reconciled by it: the newer wins.
	SavedAt int64 `json:"saved_at,omitempty"`
}

// Blob is the compact JSON stored in the key field.
func (a CodexAuth) Blob() (string, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// expired reports whether the access token is due for a refresh.
func (a CodexAuth) expired(now time.Time) bool {
	return a.ExpiresAt > 0 && now.Add(codexRefreshSkew).Unix() >= a.ExpiresAt
}

// ParseCodexAuth reads a sign-in blob from either ARTEX's own JSON or the
// Codex CLI's auth.json. The access token's claims fill in the account id,
// email and expiry when the input does not carry them; the signature is not
// verified because these values only schedule refreshes and label the profile —
// OpenAI's backend decides what the token is worth.
func ParseCodexAuth(raw string) (CodexAuth, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return CodexAuth{}, errors.New("no ChatGPT sign-in: sign in with ChatGPT first")
	}
	if raw[0] != '{' {
		return CodexAuth{}, errors.New("the ChatGPT sign-in data is not a JSON object (paste the sign-in blob or the Codex CLI's auth.json)")
	}
	var doc struct {
		CodexAuth
		LastRefresh string `json:"last_refresh"`
		// Codex CLI auth.json nests the tokens.
		Tokens *CodexAuth `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return CodexAuth{}, errors.New("the ChatGPT sign-in data is not valid JSON")
	}
	a := doc.CodexAuth
	if doc.Tokens != nil {
		a = *doc.Tokens
	}
	if a.AccessToken == "" && a.RefreshToken == "" {
		return CodexAuth{}, errors.New("the ChatGPT sign-in data has no tokens; sign in with ChatGPT again")
	}
	if a.AccountID == "" || a.Email == "" || a.ExpiresAt == 0 {
		claims := jwtClaims(a.AccessToken)
		if len(claims) == 0 {
			claims = jwtClaims(a.IDToken)
		}
		if a.AccountID == "" {
			a.AccountID, _ = claims["chatgpt_account_id"].(string)
		}
		if a.Email == "" {
			a.Email, _ = claims["email"].(string)
		}
		if a.ExpiresAt == 0 {
			if exp, ok := claims["exp"].(float64); ok && exp > 0 {
				a.ExpiresAt = int64(exp)
			}
		}
	}
	if a.SavedAt == 0 && doc.LastRefresh != "" {
		if t, err := time.Parse(time.RFC3339, doc.LastRefresh); err == nil {
			a.SavedAt = t.Unix()
		}
	}
	a.AuthMode = "chatgpt"
	return a, nil
}

// CodexAuthHint labels a stored sign-in for the UI without revealing tokens.
func CodexAuthHint(raw string) string {
	a, err := ParseCodexAuth(raw)
	if err != nil {
		return "ChatGPT sign-in"
	}
	switch {
	case a.Email != "":
		return "ChatGPT sign-in · " + a.Email
	case a.AccountID != "":
		return "ChatGPT sign-in · account " + a.AccountID
	default:
		return "ChatGPT sign-in"
	}
}

// jwtClaims decodes a JWT's payload. Malformed input yields nil.
func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		if payload, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err != nil {
			return nil
		}
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

// CodexAuthSink persists refreshed tokens where the sign-in came from.
// expectRefreshToken is the token that was exchanged; a sink may skip the
// write when the stored sign-in was replaced by a different one in the meantime.
type CodexAuthSink interface {
	SaveCodexAuth(expectRefreshToken, blob string) error
}

// ReadCodexAuthFile reads a sign-in kept in a file (ARTEX_CODEX_AUTH_FILE).
func ReadCodexAuthFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// codexFileSink keeps a sign-in file current across restarts. The write is
// atomic and owner-only; the file is ARTEX's own store and must not be the
// Codex CLI's auth.json, which that CLI rewrites independently.
type codexFileSink struct{ path string }

func (s codexFileSink) SaveCodexAuth(expect, blob string) error {
	if current, err := ReadCodexAuthFile(s.path); err == nil {
		if a, err := ParseCodexAuth(current); err == nil && a.RefreshToken != expect {
			slog.Info("codex-chatgpt: sign-in file was replaced by a newer sign-in; keeping it")
			return nil
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(blob+"\n"), codexAuthFilePerm); err != nil {
		return err
	}
	if err := os.Chmod(tmp, codexAuthFilePerm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

// ---- OAuth: device login and refresh ----

// CodexLogin is a pending device login shown to the user.
type CodexLogin struct {
	LoginURL     string `json:"login_url"`
	UserCode     string `json:"user_code"`
	DeviceAuthID string `json:"device_auth_id"`
	Interval     int    `json:"interval"`
	ExpiresIn    int    `json:"expires_in"`
}

type codexTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
	// Only the device-login poll carries the authorization code and its PKCE pair.
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
}

// codexAuthClient returns the HTTP client for calls to the OAuth issuer and,
// in the absence of a guarded transport, the backend. A caller-supplied base
// transport (the server's model URL guard) is used as is; otherwise the
// profile's proxy applies, with no fallback to the *_PROXY environment.
func (c Config) codexAuthClient() (*http.Client, error) {
	client, err := c.quotaAwareHTTPClient("")
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: client.Transport, Timeout: codexAuthCallTimeout}, nil
}

// codexPostForm posts a form to the issuer's token endpoint. Error text never
// echoes the request (it carries refresh tokens or codes).
func codexPostForm(ctx context.Context, client *http.Client, endpoint string, form url.Values) (codexTokenResponse, error) {
	var out codexTokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return out, errors.New("codex-chatgpt: invalid OAuth endpoint " + strconv.Quote(endpoint))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", DefaultCodexUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, fmt.Errorf("codex-chatgpt: could not reach the ChatGPT sign-in server: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return out, codexOAuthError(resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, errors.New("codex-chatgpt: the ChatGPT sign-in server returned an unexpected response")
	}
	return out, nil
}

// codexOAuthError turns a token-endpoint rejection into a user-facing error.
// A revoked or rotated refresh token (invalid_grant) is reported as
// ErrCodexSignInRequired so the UI can ask for a new sign-in.
func codexOAuthError(status int, body []byte) error {
	var doc struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		Detail           string `json:"detail"`
		Message          string `json:"message"`
	}
	_ = json.Unmarshal(body, &doc)
	code := strings.TrimSpace(doc.Error)
	desc := strings.TrimSpace(doc.ErrorDescription)
	if desc == "" {
		desc = strings.TrimSpace(doc.Detail)
	}
	if desc == "" {
		desc = strings.TrimSpace(doc.Message)
	}
	if code == "invalid_grant" || strings.Contains(strings.ToLower(desc), "refresh token") && status == http.StatusBadRequest {
		return fmt.Errorf("%w (HTTP %d)", ErrCodexSignInRequired, status)
	}
	msg := fmt.Sprintf("codex-chatgpt: the ChatGPT sign-in server answered HTTP %d", status)
	if code != "" || desc != "" {
		msg += ": " + strings.TrimSpace(code+" "+desc)
	}
	return errors.New(msg)
}

// CodexAuthClient is the HTTP client used for a device login: through the
// given transport (the server's model URL guard), via the optional proxy.
func CodexAuthClient(base http.RoundTripper, proxy string) (*http.Client, error) {
	return Config{HTTPTransport: base, Proxy: proxy}.codexAuthClient()
}

// StartCodexLogin requests a device code from OpenAI. The user opens LoginURL,
// signs in and enters UserCode; PollCodexLogin completes the sign-in.
func StartCodexLogin(ctx context.Context, client *http.Client) (CodexLogin, error) {
	var login CodexLogin
	api := CodexIssuer() + "/api/accounts"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/deviceauth/usercode",
		strings.NewReader(`{"client_id":"`+codexClientID+`"}`))
	if err != nil {
		return login, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", DefaultCodexUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return login, ctx.Err()
		}
		return login, fmt.Errorf("codex-chatgpt: could not reach the ChatGPT sign-in server: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return login, errors.New("codex-chatgpt: device sign-in is not available for this ChatGPT account; paste the Codex CLI's auth.json instead")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return login, fmt.Errorf("codex-chatgpt: the ChatGPT sign-in server answered HTTP %d", resp.StatusCode)
	}
	var doc struct {
		DeviceAuthID string `json:"device_auth_id"`
		UserCode     string `json:"user_code"`
		Interval     any    `json:"interval"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.DeviceAuthID == "" || doc.UserCode == "" {
		return login, errors.New("codex-chatgpt: the ChatGPT sign-in server returned an unexpected response")
	}
	login = CodexLogin{
		LoginURL:     CodexIssuer() + "/codex/device",
		UserCode:     doc.UserCode,
		DeviceAuthID: doc.DeviceAuthID,
		Interval:     5,
		ExpiresIn:    int(codexLoginTimeout / time.Second),
	}
	switch v := doc.Interval.(type) {
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			login.Interval = n
		}
	case float64:
		if v > 0 {
			login.Interval = int(v)
		}
	}
	if login.Interval < 1 {
		login.Interval = 1
	}
	return login, nil
}

// PollCodexLogin asks OpenAI whether the user finished the device login. It
// returns the sign-in blob once, or pending=true while the user has not signed
// in yet. A pending login is not an error: the UI polls again after Interval.
func PollCodexLogin(ctx context.Context, client *http.Client, deviceAuthID, userCode string) (blob string, pending bool, err error) {
	deviceAuthID, userCode = strings.TrimSpace(deviceAuthID), strings.TrimSpace(userCode)
	if deviceAuthID == "" || userCode == "" {
		return "", false, errors.New("codex-chatgpt: no sign-in is in progress; start the sign-in again")
	}
	api := CodexIssuer() + "/api/accounts"
	payload, _ := json.Marshal(map[string]string{"device_auth_id": deviceAuthID, "user_code": userCode})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/deviceauth/token", bytes.NewReader(payload))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", DefaultCodexUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, fmt.Errorf("codex-chatgpt: could not reach the ChatGPT sign-in server: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// OpenAI answers 403/404 until the user has entered the code.
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return "", true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", false, fmt.Errorf("codex-chatgpt: the ChatGPT sign-in server answered HTTP %d", resp.StatusCode)
	}
	var code codexTokenResponse
	if err := json.Unmarshal(body, &code); err != nil || code.AuthorizationCode == "" {
		return "", false, errors.New("codex-chatgpt: the ChatGPT sign-in server returned an unexpected response")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {codexClientID},
		"code":          {code.AuthorizationCode},
		"redirect_uri":  {CodexIssuer() + "/deviceauth/callback"},
		"code_verifier": {code.CodeVerifier},
	}
	tokens, err := codexPostForm(ctx, client, CodexIssuer()+"/oauth/token", form)
	if err != nil {
		return "", false, err
	}
	if tokens.AccessToken == "" {
		return "", false, errors.New("codex-chatgpt: the ChatGPT sign-in did not return an access token; sign in again")
	}
	now := time.Now()
	auth := CodexAuth{AuthMode: "chatgpt", AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken,
		IDToken: tokens.IDToken, ExpiresAt: tokenExpiry(now, tokens.ExpiresIn), SavedAt: now.Unix()}
	// Normalize through the parser so claims (account id, email) are filled.
	stored, err := json.Marshal(map[string]any{
		"access_token": auth.AccessToken, "refresh_token": auth.RefreshToken, "id_token": auth.IDToken,
		"expires_at": auth.ExpiresAt, "saved_at": auth.SavedAt,
	})
	if err != nil {
		return "", false, err
	}
	parsed, err := ParseCodexAuth(string(stored))
	if err != nil {
		return "", false, err
	}
	blob, err = parsed.Blob()
	return blob, false, err
}

func tokenExpiry(now time.Time, expiresIn int64) int64 {
	if expiresIn <= 0 {
		return 0
	}
	return now.Add(time.Duration(expiresIn) * time.Second).Unix()
}

// refreshCodexToken exchanges a refresh token for new tokens. Fields OpenAI
// leaves out keep their previous value.
func refreshCodexToken(ctx context.Context, client *http.Client, prev CodexAuth) (CodexAuth, error) {
	if prev.RefreshToken == "" {
		return CodexAuth{}, ErrCodexSignInRequired
	}
	ctx, cancel := context.WithTimeout(ctx, codexAuthCallTimeout)
	defer cancel()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {codexClientID}, "refresh_token": {prev.RefreshToken}}
	tokens, err := codexPostForm(ctx, client, CodexIssuer()+"/oauth/token", form)
	if err != nil {
		return CodexAuth{}, err
	}
	next := prev
	if tokens.AccessToken != "" {
		next.AccessToken = tokens.AccessToken
	}
	if tokens.RefreshToken != "" {
		next.RefreshToken = tokens.RefreshToken
	}
	if tokens.IDToken != "" {
		next.IDToken = tokens.IDToken
		if next.AccountID == "" {
			next.AccountID, _ = jwtClaims(tokens.IDToken)["chatgpt_account_id"].(string)
		}
	}
	now := time.Now()
	next.ExpiresAt = tokenExpiry(now, tokens.ExpiresIn)
	if next.ExpiresAt == 0 {
		if exp, ok := jwtClaims(next.AccessToken)["exp"].(float64); ok {
			next.ExpiresAt = int64(exp)
		}
	}
	next.SavedAt = now.Unix()
	return next, nil
}

// ---- shared token state ----

// codexTokenSource holds the current tokens for one sign-in. Every provider
// built from the same profile shares one source (codexSources), so planner,
// workers and background passes never refresh the same token twice — the
// second refresh would present a refresh token OpenAI has already rotated.
type codexTokenSource struct {
	mu     sync.Mutex
	auth   CodexAuth
	client *http.Client
	sink   CodexAuthSink
}

var codexSources sync.Map // identity string -> *codexTokenSource

// token returns a valid access token. stale, when non-empty, is a token the
// backend just rejected; a token another request already replaced is returned
// without another refresh.
func (s *codexTokenSource) token(ctx context.Context, stale string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stale != "" && s.auth.AccessToken != "" && s.auth.AccessToken != stale {
		return s.auth.AccessToken, nil
	}
	if stale == "" && s.auth.AccessToken != "" && !s.auth.expired(time.Now()) {
		return s.auth.AccessToken, nil
	}
	prev := s.auth
	next, err := refreshCodexToken(ctx, s.client, prev)
	if err != nil {
		return "", err
	}
	s.auth = next
	if s.sink != nil {
		blob, err := next.Blob()
		if err == nil {
			if err := s.sink.SaveCodexAuth(prev.RefreshToken, blob); err != nil {
				// The sign-in still works until the next restart; say so, never the tokens.
				slog.Warn("codex-chatgpt: refreshed sign-in could not be saved; a restart needs a new sign-in", "error", err)
			}
		}
	}
	return next.AccessToken, nil
}

// accountID is the ChatGPT account of the current sign-in ("" when unknown).
func (s *codexTokenSource) accountID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth.AccountID
}

// codexTokenSourceFor returns the shared source for a config, adopting the
// config's sign-in when it is newer than what the source holds (the user
// signed in again) and keeping the source's tokens otherwise (they were
// refreshed since the stored blob was read).
func codexTokenSourceFor(c Config) (*codexTokenSource, error) {
	auth, err := ParseCodexAuth(c.APIKey)
	if err != nil {
		return nil, err
	}
	client, err := c.codexAuthClient()
	if err != nil {
		return nil, err
	}
	sink := c.CodexAuthSink
	identity := strings.TrimSpace(c.CodexAuthID)
	if path := strings.TrimSpace(c.CodexAuthFile); path != "" {
		sink = codexFileSink{path: path}
		if identity == "" {
			identity = "file:" + path
		}
	}
	if identity == "" {
		sum := sha256.Sum256([]byte(auth.RefreshToken + "\x00" + auth.AccessToken))
		identity = "key:" + hex.EncodeToString(sum[:])
	}
	fresh := &codexTokenSource{auth: auth, client: client, sink: sink}
	src := fresh
	if actual, loaded := codexSources.LoadOrStore(identity, fresh); loaded {
		src = actual.(*codexTokenSource)
		src.mu.Lock()
		if auth.SavedAt >= src.auth.SavedAt && auth.RefreshToken != src.auth.RefreshToken {
			src.auth, src.client, src.sink = auth, client, sink
		}
		src.mu.Unlock()
	}
	return src, nil
}

// resetCodexSourcesForTest drops every shared token state.
func resetCodexSourcesForTest() { codexSources.Clear() }

// ---- request shaping ----

// normalizeCodexRequest applies the subscription backend's rules to a
// Responses request body. The second result says whether the caller asked for
// a stream; when it did not, the reply stream is assembled into JSON.
func normalizeCodexRequest(raw []byte) ([]byte, bool, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, false, errors.New("codex-chatgpt: request is not a JSON object")
	}
	clientStreams := false
	var streamFlag struct {
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(raw, &streamFlag) == nil {
		clientStreams = streamFlag.Stream
	}
	body["store"] = json.RawMessage("false")
	body["stream"] = json.RawMessage("true")
	if instructions, ok := body["instructions"]; !ok || codexBlankJSON(instructions) {
		body["instructions"] = json.RawMessage(strconv.Quote(codexFallbackInstructions))
	}
	if input, ok := body["input"]; !ok || codexBlankJSON(input) {
		body["input"] = json.RawMessage("[]")
	}
	out, err := json.Marshal(body)
	if err != nil {
		return nil, false, err
	}
	return out, clientStreams, nil
}

// isEmptyJSON reports a missing, null or blank-string value.
func codexBlankJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s) == ""
	}
	return false
}

// codexGatewayTransport sends Responses requests to the subscription backend
// with the account's sign-in. It sits inside the quota-aware layer, which
// therefore still records and classifies the backend's final response.
type codexGatewayTransport struct {
	base       http.RoundTripper
	backend    string
	source     *codexTokenSource
	originator string
	beta       string
}

func (t *codexGatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || !strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/responses") {
		return t.base.RoundTrip(req)
	}
	if req.Body == nil {
		return nil, errors.New("codex-chatgpt: request has no body")
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("codex-chatgpt: read request: %w", err)
	}
	body, clientStreams, err := normalizeCodexRequest(raw)
	if err != nil {
		return nil, err
	}
	// A sign-in problem is answered, not raised: the SDK retries transport
	// errors, and no retry can fix a refresh token OpenAI no longer accepts.
	token, err := t.source.token(req.Context(), "")
	if err != nil {
		return codexAuthFailureResponse(req, err), nil
	}
	resp, err := t.send(req, body, token)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		discardBody(resp)
		// The token expired ahead of its claims, or was revoked: refresh once.
		if token, err = t.source.token(req.Context(), token); err != nil {
			return codexAuthFailureResponse(req, err), nil
		}
		if resp, err = t.send(req, body, token); err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			discardBody(resp)
			return codexAuthFailureResponse(req, errRejectedSignIn), nil
		}
	}
	resp = codexUsageLimitResponse(resp)
	if !clientStreams {
		return codexStreamToJSON(req, resp)
	}
	return resp, nil
}

func discardBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// send performs one POST /responses with the given access token.
func (t *codexGatewayTransport) send(req *http.Request, body []byte, token string) (*http.Response, error) {
	out, err := http.NewRequestWithContext(req.Context(), http.MethodPost, t.backend+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, values := range req.Header {
		switch strings.ToLower(name) {
		case "authorization", "chatgpt-account-id", "proxy-authorization":
			continue
		}
		out.Header[name] = append([]string(nil), values...)
	}
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept", "text/event-stream")
	out.Header.Set("Authorization", "Bearer "+token)
	if account := t.source.accountID(); account != "" {
		out.Header.Set("ChatGPT-Account-ID", account)
	}
	if out.Header.Get("User-Agent") == "" {
		out.Header.Set("User-Agent", DefaultCodexUserAgent)
	}
	if t.originator != "" {
		out.Header.Set("originator", t.originator)
	}
	if t.beta != "" {
		out.Header.Set("OpenAI-Beta", t.beta)
	}
	if out.Header.Get("session_id") == "" {
		session := transcript.SessionIDFrom(req.Context())
		if session == "" {
			session = transcript.NewSessionID()
		}
		out.Header.Set("session_id", session)
	}
	return t.base.RoundTrip(out)
}

// errRejectedSignIn is the failure of a sign-in the backend rejected twice.
var errRejectedSignIn = fmt.Errorf("%w (the ChatGPT backend answered HTTP 401)", ErrCodexSignInRequired)

// codexAuthFailureResponse turns a refresh failure into the response the SDK
// and the task router already understand: 401 when the sign-in itself is no
// longer valid (no retry, the profile needs a new sign-in), 503 when the
// sign-in server could not be reached (retryable, like any outage).
func codexAuthFailureResponse(req *http.Request, err error) *http.Response {
	status, code := http.StatusServiceUnavailable, "codex_signin_unavailable"
	if errors.Is(err, ErrCodexSignInRequired) {
		status, code = http.StatusUnauthorized, "codex_signin_required"
	}
	msg := strings.TrimPrefix(err.Error(), "codex-chatgpt: ")
	return codexJSONResponse(req, status, map[string]any{"error": map[string]string{"type": code, "message": "codex-chatgpt: " + msg}})
}

// codexUsageLimitResponse maps a plan usage limit (429 usage_limit_reached,
// which resets after hours) onto 402, the status the quota-aware layer and
// the task router already treat as "this profile is spent, fail over" instead
// of retrying a limit that no retry can lift. Other 429s are left alone.
func codexUsageLimitResponse(resp *http.Response) *http.Response {
	if resp.StatusCode != http.StatusTooManyRequests {
		return resp
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	if bytes.Contains(bytes.ToLower(body), []byte("usage_limit_reached")) {
		resp.StatusCode = http.StatusPaymentRequired
		resp.Status = "402 Payment Required"
	}
	return resp
}

// codexStreamToJSON turns a completed SSE stream into the single JSON response
// a non-streaming caller expects: the `response` object of the terminal
// event, which is exactly what POST /responses returns without stream. A
// failed stream becomes an HTTP 500 whose body carries the backend's error,
// matching how the SDK reports a non-200.
func codexStreamToJSON(req *http.Request, resp *http.Response) (*http.Response, error) {
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, codexMaxStreamBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("codex-chatgpt: read response stream: %w", err)
	}
	if len(raw) > codexMaxStreamBytes {
		return nil, errors.New("codex-chatgpt: response stream exceeds the size limit")
	}
	final, failure := codexTerminalResponse(raw)
	if failure != "" {
		return codexJSONResponse(req, http.StatusInternalServerError, map[string]any{"error": map[string]string{"message": failure}}), nil
	}
	if len(final) == 0 {
		return codexJSONResponse(req, http.StatusBadGateway, map[string]any{"error": map[string]string{"message": "the response stream ended without a completed response"}}), nil
	}
	return codexJSONResponse(req, http.StatusOK, json.RawMessage(final)), nil
}

// extractObjectField returns the raw JSON value of a top-level object field,
// so the assembled response is byte-for-byte what the backend sent.
func extractObjectField(object, field string) string {
	dec := json.NewDecoder(strings.NewReader(object))
	if tok, err := dec.Token(); err != nil {
		return ""
	} else if d, ok := tok.(json.Delim); !ok || d != '{' {
		return ""
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return ""
		}
		if key == field {
			return string(raw)
		}
	}
	return ""
}

func codexJSONResponse(req *http.Request, status int, payload any) *http.Response {
	body, err := json.Marshal(payload)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"codex-chatgpt: could not encode the response"}}`)
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode:    status,
		Status:        strconv.Itoa(status) + " " + http.StatusText(status),
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// codexTerminalResponse scans an SSE body for the terminal event. It returns
// the final `response` object, or the message of a failure event.
func codexTerminalResponse(raw []byte) (final []byte, failure string) {
	var data []string
	flush := func() {
		if len(data) == 0 {
			return
		}
		payload := strings.Join(data, "\n")
		data = nil
		var frame struct {
			Type     string `json:"type"`
			Response *struct {
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"response"`
			// response.failed carries the error under response; the error
			// event carries it at the top level.
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(payload), &frame) != nil {
			return
		}
		switch frame.Type {
		case "response.completed", "response.incomplete":
			if i := strings.Index(payload, `"response"`); i >= 0 {
				final = json.RawMessage(extractObjectField(payload, "response"))
			}
		case "response.failed", "error":
			failure = "the ChatGPT backend reported a stream error"
			switch {
			case frame.Error != nil && strings.TrimSpace(frame.Error.Message) != "":
				failure = frame.Error.Message
			case frame.Response.Error != nil && strings.TrimSpace(frame.Response.Error.Message) != "":
				failure = frame.Response.Error.Message
			}
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), codexMaxStreamBytes)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return final, failure
}

// ---- model list ----

// CodexModelLimits is what the backend publishes for one model.
type CodexModelLimits struct {
	ContextWindow   int `json:"context_window,omitempty"`
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// CodexModels lists the models the signed-in ChatGPT plan may use.
func (c Config) CodexModels(ctx context.Context) ([]string, map[string]CodexModelLimits, error) {
	source, err := codexTokenSourceFor(c)
	if err != nil {
		return nil, nil, err
	}
	backend := CodexBackendURL()
	fetch := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, backend+"/models?client_version="+codexModelsClientVer, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", DefaultCodexUserAgent)
		if originator := strings.TrimSpace(os.Getenv(EnvCodexOriginator)); originator != "" {
			req.Header.Set("originator", originator)
		} else {
			req.Header.Set("originator", DefaultCodexOriginator)
		}
		if account := source.accountID(); account != "" {
			req.Header.Set("ChatGPT-Account-ID", account)
		}
		return source.client.Do(req)
	}
	token, err := source.token(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	resp, err := fetch(token)
	if err != nil {
		return nil, nil, fmt.Errorf("codex-chatgpt: could not reach the ChatGPT backend: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		discardBody(resp)
		if token, err = source.token(ctx, token); err != nil {
			return nil, nil, err
		}
		if resp, err = fetch(token); err != nil {
			return nil, nil, err
		}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("codex-chatgpt: the ChatGPT backend answered HTTP %d", resp.StatusCode)
	}
	return parseCodexModels(body)
}

// parseCodexModels reads the backend's {"models":[{"slug":...}]} list; the
// OpenAI shape {"data":[{"id":...}]} is accepted for gateways that proxy it.
func parseCodexModels(raw []byte) ([]string, map[string]CodexModelLimits, error) {
	var doc struct {
		Models []struct {
			Slug            string `json:"slug"`
			ID              string `json:"id"`
			ContextWindow   int64  `json:"context_window"`
			MaxOutputTokens int64  `json:"max_output_tokens"`
		} `json:"models"`
		Data []struct {
			ID              string `json:"id"`
			ContextWindow   int64  `json:"context_window"`
			MaxOutputTokens int64  `json:"max_output_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, errors.New("codex-chatgpt: the ChatGPT backend returned an unexpected model list")
	}
	models := []string{}
	limits := map[string]CodexModelLimits{}
	add := func(id string, context, output int64) {
		if id == "" {
			return
		}
		models = append(models, id)
		if l := (CodexModelLimits{ContextWindow: int(context), MaxOutputTokens: int(output)}); l != (CodexModelLimits{}) {
			limits[id] = l
		}
	}
	for _, m := range doc.Models {
		add(m.Slug, m.ContextWindow, m.MaxOutputTokens)
		if m.Slug == "" {
			add(m.ID, m.ContextWindow, m.MaxOutputTokens)
		}
	}
	for _, m := range doc.Data {
		add(m.ID, m.ContextWindow, m.MaxOutputTokens)
	}
	if len(models) == 0 {
		return nil, nil, errors.New("codex-chatgpt: the ChatGPT backend returned no models for this account")
	}
	return models, limits, nil
}

// CodexProfileAuthID is the sign-in identity of a stored profile: every
// provider built from that profile shares one token state.
func CodexProfileAuthID(profileID int64) string { return "profile:" + strconv.FormatInt(profileID, 10) }

// CodexProfileIDFromAuthID is the inverse of CodexProfileAuthID.
func CodexProfileIDFromAuthID(id string) (int64, bool) {
	v, ok := strings.CutPrefix(strings.TrimSpace(id), "profile:")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n > 0
}
