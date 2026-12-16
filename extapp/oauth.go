package extapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const (
	ExternalOAuthCallbackPath = "/api/v1/oauth/plugin/external-mail/callback"

	defaultGoogleAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultGoogleTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // public OAuth2 endpoint
	defaultMSAuthURL      = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	defaultMSTokenURL     = "https://login.microsoftonline.com/common/oauth2/v2.0/token" //nolint:gosec // public OAuth2 endpoint

	kvOAuthUsedStatePrefix = "oauth:state_used:"
	kvOAuthSecretKey       = "secret:oauth:state_secret"
	legacyOAuthSecretKey   = "oauth:state_secret"
	kvOAuthAppPrefix       = "secret:oauth:app:"
	legacyOAuthAppPrefix   = "oauth:app:"
	defaultStateTTL        = int64(600)
)

// OAuthAppConfig represents a BYO Google or Microsoft OAuth app configuration.
type OAuthAppConfig struct {
	Provider     string `json:"provider"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	RedirectURI  string `json:"redirect_uri"`
	Enabled      bool   `json:"enabled"`
}

// OAuthStartRequest starts a BYO OAuth 2.0 authorization flow.
type OAuthStartRequest struct {
	Provider    string `json:"provider"`
	RedirectURI string `json:"redirect_uri,omitempty"`
	LoginHint   string `json:"login_hint,omitempty"`
}

// OAuthStartResult returns the authorization URL and signed state.
type OAuthStartResult struct {
	AuthURL string `json:"auth_url"`
	State   string `json:"state"`
}

// OAuthCallbackRequest completes a BYO OAuth 2.0 callback.
type OAuthCallbackRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

type oauthStatePayload struct {
	MailboxID   int64  `json:"mailbox_id"`
	Provider    string `json:"provider"`
	RedirectURI string `json:"redirect_uri"`
	Nonce       string `json:"nonce"`
	IssuedAt    int64  `json:"issued_at"`
	ExpiresAt   int64  `json:"expires_at"`
	// CodeVerifier is the PKCE verifier bound into the HMAC-signed state so
	// only the flow that minted the authorization URL can exchange the code
	// (X-bbea6291ef).
	CodeVerifier string `json:"code_verifier,omitempty"`
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// BYOOAuthManager manages Google and Microsoft BYO OAuth apps and token flows.
type BYOOAuthManager struct {
	platform Platform
}

func NewBYOOAuthManager(platform Platform) *BYOOAuthManager {
	return &BYOOAuthManager{platform: platform}
}

// stateSecret loads, migrates, or creates the OAuth state signing secret.
// Every KV error is propagated; a newly generated secret is re-read and
// adopted from the store so a concurrent initializer always ends up with one
// shared secret, and the legacy key is removed only after the new copy is
// confirmed persisted (X-0ec4ca058c).
func (m *BYOOAuthManager) stateSecret(ctx context.Context) ([]byte, error) {
	if raw, ok, err := m.platform.KVGet(ctx, kvOAuthSecretKey); err != nil {
		return nil, errors.New("oauth state store unavailable")
	} else if ok && len(raw) >= 16 {
		return raw, nil
	}
	if raw, ok, err := m.platform.KVGet(ctx, legacyOAuthSecretKey); err != nil {
		return nil, errors.New("oauth state store unavailable")
	} else if ok && len(raw) >= 16 {
		if err := m.platform.KVPut(ctx, kvOAuthSecretKey, raw, 0); err != nil {
			return nil, err
		}
		got, ok, err := m.platform.KVGet(ctx, kvOAuthSecretKey)
		if err != nil || !ok || len(got) < 16 {
			return nil, errors.New("oauth state store unavailable")
		}
		if err := m.platform.KVDelete(ctx, legacyOAuthSecretKey); err != nil {
			return nil, err
		}
		return got, nil
	}
	sec := m.platform.RandomBytes(32)
	if len(sec) < 16 {
		return nil, errors.New("failed to generate oauth state secret")
	}
	if err := m.platform.KVPut(ctx, kvOAuthSecretKey, sec, 0); err != nil {
		return nil, err
	}
	// Read back and adopt whatever is stored: if a concurrent initializer
	// overwrote our value, both instances must sign with the same secret.
	got, ok, err := m.platform.KVGet(ctx, kvOAuthSecretKey)
	if err != nil || !ok || len(got) < 16 {
		return nil, errors.New("oauth state store unavailable")
	}
	return got, nil
}

func validateOAuthRedirectURI(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("redirect_uri must be a valid https URL")
	}
	if u.Path != ExternalOAuthCallbackPath {
		return fmt.Errorf("redirect_uri path must be %s", ExternalOAuthCallbackPath)
	}
	return nil
}

func (m *BYOOAuthManager) SaveApp(ctx context.Context, req OAuthAppConfig) (*OAuthAppConfig, error) {
	prov := normalizeOAuthProvider(req.Provider)
	if prov == "" {
		return nil, fmt.Errorf("unsupported oauth provider %q", req.Provider)
	}
	if strings.TrimSpace(req.ClientID) == "" {
		return nil, errors.New("client_id is required")
	}
	if err := validateOAuthRedirectURI(req.RedirectURI); err != nil {
		return nil, err
	}
	if req.ClientSecret == "" {
		if existing, err := m.GetApp(ctx, prov, PluginConfig{}); err == nil && existing != nil {
			req.ClientSecret = existing.ClientSecret
		}
	}
	req.Provider = prov
	raw, _ := json.Marshal(req)
	if err := m.platform.KVPut(ctx, kvOAuthAppPrefix+prov, raw, 0); err != nil {
		return nil, err
	}
	_ = m.platform.KVDelete(ctx, legacyOAuthAppPrefix+prov)
	cp := req
	cp.ClientSecret = ""
	return &cp, nil
}

func (m *BYOOAuthManager) GetApp(ctx context.Context, provider string, cfg PluginConfig) (*OAuthAppConfig, error) {
	prov := normalizeOAuthProvider(provider)
	if prov == "" {
		return nil, fmt.Errorf("unsupported oauth provider %q", provider)
	}
	// Prefer admin config_schema values when configured, so stale legacy KV
	// entries cannot permanently shadow console configuration changes.
	switch prov {
	case ProviderGmail:
		if strings.TrimSpace(cfg.GoogleClientID) != "" {
			if !cfg.GoogleEnabled {
				return nil, errors.New("oauth app not configured or disabled")
			}
			return &OAuthAppConfig{
				Provider:     ProviderGmail,
				ClientID:     strings.TrimSpace(cfg.GoogleClientID),
				ClientSecret: cfg.GoogleClientSecret,
				RedirectURI:  strings.TrimSpace(cfg.GoogleRedirectURI),
				Enabled:      true,
			}, nil
		}
	case ProviderMSGraph:
		if strings.TrimSpace(cfg.MSGraphClientID) != "" {
			if !cfg.MSGraphEnabled {
				return nil, errors.New("oauth app not configured or disabled")
			}
			return &OAuthAppConfig{
				Provider:     ProviderMSGraph,
				ClientID:     strings.TrimSpace(cfg.MSGraphClientID),
				ClientSecret: cfg.MSGraphClientSecret,
				RedirectURI:  strings.TrimSpace(cfg.MSGraphRedirectURI),
				Enabled:      true,
			}, nil
		}
	}
	// A provider explicitly disabled in admin config must never be served
	// from legacy KV entries, which would resurrect a disabled OAuth app
	// (X-9f86e84668 / X-bdd28e0335).
	switch prov {
	case ProviderGmail:
		if !cfg.GoogleEnabled {
			return nil, errors.New("oauth app not configured or disabled")
		}
	case ProviderMSGraph:
		if !cfg.MSGraphEnabled {
			return nil, errors.New("oauth app not configured or disabled")
		}
	}
	// Fallback to legacy KV entries when admin config_schema has not configured this provider.
	if raw, ok, err := m.platform.KVGet(ctx, kvOAuthAppPrefix+prov); err == nil && ok && len(raw) > 0 {
		var app OAuthAppConfig
		if err := json.Unmarshal(raw, &app); err == nil {
			return &app, nil
		}
	}
	if raw, ok, err := m.platform.KVGet(ctx, legacyOAuthAppPrefix+prov); err == nil && ok && len(raw) > 0 {
		var app OAuthAppConfig
		if err := json.Unmarshal(raw, &app); err == nil {
			_ = m.platform.KVPut(ctx, kvOAuthAppPrefix+prov, raw, 0)
			_ = m.platform.KVDelete(ctx, legacyOAuthAppPrefix+prov)
			return &app, nil
		}
	}
	return nil, errors.New("oauth app not configured or disabled")
}

func (m *BYOOAuthManager) StartAuth(ctx context.Context, mailboxID int64, cfg PluginConfig, req OAuthStartRequest) (*OAuthStartResult, error) {
	if len(req.RedirectURI) > maxCursorLen || tooLongOrControl(req.LoginHint, maxEmailLen) {
		return nil, errors.New("invalid oauth start request")
	}
	prov := normalizeOAuthProvider(req.Provider)
	app, err := m.GetApp(ctx, prov, cfg)
	if err != nil || !app.Enabled {
		return nil, errors.New("oauth app not configured or disabled")
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = app.RedirectURI
	}
	if err := validateOAuthRedirectURI(redirectURI); err != nil {
		return nil, err
	}
	if !validOAuthRedirectMatch(app.RedirectURI, redirectURI) {
		return nil, errors.New("redirect_uri does not match the configured oauth app")
	}

	now := m.platform.NowUnix()
	nonce := hex.EncodeToString(m.platform.RandomBytes(12))
	// PKCE S256: the verifier is bound into the HMAC-signed state so the
	// authorization code can only be exchanged by the flow that started it
	// (X-bbea6291ef).
	verifier := base64.RawURLEncoding.EncodeToString(m.platform.RandomBytes(48))
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	stateObj := oauthStatePayload{
		MailboxID:    mailboxID,
		Provider:     prov,
		RedirectURI:  redirectURI,
		Nonce:        nonce,
		IssuedAt:     now,
		ExpiresAt:    now + defaultStateTTL,
		CodeVerifier: verifier,
	}
	stateRaw, _ := json.Marshal(stateObj)
	secret, err := m.stateSecret(ctx)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(stateRaw)
	sig := mac.Sum(nil)
	stateStr := base64.RawURLEncoding.EncodeToString(stateRaw) + "." + base64.RawURLEncoding.EncodeToString(sig)

	q := url.Values{}
	q.Set("client_id", app.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("state", stateStr)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")

	var authBase string
	if prov == ProviderGmail {
		authBase = defaultGoogleAuthURL
		q.Set("scope", "https://mail.google.com/ openid email profile")
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
	} else {
		authBase = defaultMSAuthURL
		q.Set("scope", "https://graph.microsoft.com/Mail.ReadWrite https://graph.microsoft.com/Mail.Send offline_access openid email profile")
	}
	if strings.TrimSpace(req.LoginHint) != "" {
		q.Set("login_hint", strings.TrimSpace(req.LoginHint))
	}

	return &OAuthStartResult{
		AuthURL: authBase + "?" + q.Encode(),
		State:   stateStr,
	}, nil
}

func (m *BYOOAuthManager) VerifyState(ctx context.Context, mailboxID int64, stateStr string) (*oauthStatePayload, error) {
	if len(stateStr) > maxCursorLen {
		return nil, errors.New("invalid oauth state format")
	}
	parts := strings.SplitN(stateStr, ".", 2)
	if len(parts) != 2 {
		return nil, errors.New("invalid oauth state format")
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid oauth state encoding")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid oauth state signature")
	}
	secret, err := m.stateSecret(ctx)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payloadRaw)
	if !hmac.Equal(mac.Sum(nil), sig) {
		return nil, errors.New("invalid oauth state signature")
	}
	var payload oauthStatePayload
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		return nil, errors.New("invalid oauth state payload")
	}
	if payload.MailboxID != mailboxID {
		return nil, errors.New("oauth state mailbox mismatch")
	}
	if m.platform.NowUnix() > payload.ExpiresAt {
		return nil, errors.New("oauth state expired")
	}
	if strings.TrimSpace(payload.Nonce) == "" || len(payload.Nonce) > 64 {
		return nil, errors.New("oauth state missing nonce")
	}
	// Single-use claim. Host KV has no compare-and-delete, so we:
	// 1) refuse when the key is already present or the read fails,
	// 2) write a unique claim token,
	// 3) re-read and require our claim to still be there.
	// Concurrent losers observe a foreign claim and reject. A residual
	// TOCTOU window remains between the first Get and Put; without an
	// atomic CAS on the host this is best-effort single-use.
	usedKey := kvOAuthUsedStatePrefix + payload.Nonce
	if existing, used, err := m.platform.KVGet(ctx, usedKey); err != nil {
		return nil, errors.New("oauth state store unavailable")
	} else if used || len(existing) > 0 {
		return nil, errors.New("oauth state already used")
	}
	claim := m.platform.RandomBytes(16)
	if len(claim) == 0 {
		return nil, errors.New("oauth state claim failed")
	}
	if err := m.platform.KVPut(ctx, usedKey, claim, defaultStateTTL+60); err != nil {
		return nil, errors.New("oauth state store unavailable")
	}
	got, ok, err := m.platform.KVGet(ctx, usedKey)
	if err != nil || !ok || !hmac.Equal(got, claim) {
		return nil, errors.New("oauth state already used")
	}
	return &payload, nil
}

func (m *BYOOAuthManager) ExchangeCode(ctx context.Context, cfg PluginConfig, st *oauthStatePayload, code string) (*oauthTokenResponse, error) {
	if code == "" || len(code) > maxTokenLen {
		return nil, errors.New("invalid authorization code")
	}
	app, err := m.GetApp(ctx, st.Provider, cfg)
	if err != nil || !app.Enabled {
		return nil, errors.New("oauth app not configured or disabled")
	}
	tokenURL := defaultGoogleTokenURL
	if st.Provider == ProviderMSGraph {
		tokenURL = defaultMSTokenURL
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", st.RedirectURI)
	form.Set("client_id", app.ClientID)
	if app.ClientSecret != "" {
		form.Set("client_secret", app.ClientSecret)
	}
	// PKCE: the verifier must match the challenge bound to this flow's state
	// (X-bbea6291ef). Reject callbacks whose state predates PKCE.
	if strings.TrimSpace(st.CodeVerifier) == "" {
		return nil, errors.New("oauth state missing pkce verifier")
	}
	form.Set("code_verifier", st.CodeVerifier)
	return m.postTokenForm(ctx, tokenURL, form)
}

func (m *BYOOAuthManager) RefreshToken(ctx context.Context, cfg PluginConfig, prov, refreshToken string) (*oauthTokenResponse, error) {
	app, err := m.GetApp(ctx, prov, cfg)
	if err != nil || !app.Enabled {
		return nil, errors.New("oauth app not configured or disabled")
	}
	tokenURL := defaultGoogleTokenURL
	if prov == ProviderMSGraph {
		tokenURL = defaultMSTokenURL
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", app.ClientID)
	if app.ClientSecret != "" {
		form.Set("client_secret", app.ClientSecret)
	}
	return m.postTokenForm(ctx, tokenURL, form)
}

func (m *BYOOAuthManager) postTokenForm(ctx context.Context, tokenURL string, form url.Values) (*oauthTokenResponse, error) {
	resp, err := m.platform.DoHTTPRequest(ctx, plugingo.OutboundHTTPRequest{
		Method:    http.MethodPost,
		URL:       tokenURL,
		Headers:   map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"},
		BodyB64:   encodeB64([]byte(form.Encode())),
		TimeoutMS: 15000,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("oauth token http error: %s", resp.Error)
	}
	raw, err := decodeB64(resp.BodyB64)
	if err != nil {
		return nil, err
	}
	var tok oauthTokenResponse
	_ = json.Unmarshal(raw, &tok)
	if resp.Status < 200 || resp.Status >= 300 || tok.Error != "" {
		return nil, fmt.Errorf("oauth token exchange failed (%d): %s", resp.Status, safeErrText(tok.Error+" "+tok.ErrorDesc))
	}
	return &tok, nil
}

func normalizeOAuthProvider(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "gmail", "google":
		return ProviderGmail
	case "msgraph", "microsoft", "outlook":
		return ProviderMSGraph
	default:
		return ""
	}
}
