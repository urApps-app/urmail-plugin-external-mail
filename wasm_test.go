package main_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bushixiucai/urmail/internal/platform/ssrf"
	"github.com/bushixiucai/urmail/internal/pluginhost"
	"github.com/bushixiucai/urmail/internal/services/integration/plugin"
	plugingo "github.com/bushixiucai/urmail/sdk/plugin-go"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type testKVStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *testKVStore) Get(_ context.Context, _, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *testKVStore) Put(_ context.Context, _, key string, val []byte, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string][]byte)
	}
	s.data[key] = append([]byte(nil), val...)
	return nil
}

func (s *testKVStore) Delete(_ context.Context, _, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

func (s *testKVStore) List(_ context.Context, _, prefix string, _ int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.data {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func TestManifestV2Valid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	m, err := plugin.ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if m.ID != "external-mail" || m.Version != "1.1.0" || m.Publisher != "urmail-official" || m.MinHostVersion != "1.0.0" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if m.Wasm == nil || m.Wasm.MemoryMaxMB != 64 || m.Wasm.CallTimeoutMS != 60000 || m.Wasm.MaxInstances != 8 {
		t.Fatalf("unexpected wasm config: %+v", m.Wasm)
	}
	if len(m.Ticks) != 1 || m.Ticks[0].Name != "sync_external_mail" {
		t.Fatalf("unexpected ticks: %+v", m.Ticks)
	}
	if len(m.Actions) != 1 || m.Actions[0].ID != "sync_now" {
		t.Fatalf("unexpected actions: %+v", m.Actions)
	}
}

func TestWASMCompileAndHostLoad(t *testing.T) {
	outWasm := filepath.Join(t.TempDir(), "external-mail.wasm")
	cmd := exec.CommandContext(context.Background(), "go", "build", "-buildmode=c-shared", "-o", outWasm, ".")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile external-mail wasip1: %v\n%s", err, string(out))
	}
	wasmBytes, err := os.ReadFile(outWasm)
	if err != nil {
		t.Fatalf("read wasm: %v", err)
	}
	manifestRaw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m pluginhost.ManifestV2
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	contents := &pluginhost.URPlugContents{
		ManifestRaw: manifestRaw,
		Manifest:    m,
		WasmBytes:   wasmBytes,
		StaticFiles: map[string]pluginhost.StaticFile{},
		I18nFiles:   map[string][]byte{},
	}

	cert := generateSelfSignedCert(t, "smtp.example.com")
	var smtpReceived strings.Builder

	kv := &testKVStore{}
	rt, err := pluginhost.NewPluginRuntime(context.Background(), pluginhost.PluginSpec{
		PluginID:                 "external-mail",
		Version:                  m.Version,
		Enabled:                  true,
		Contents:                 contents,
		ApprovedHosts:            []string{"*"},
		ApprovedHostCapabilities: []string{"core:api@1", "core:kv@1", "net:http@1", "net:imap_smtp@1"},
		GatewayURL:               "http://gateway.local",
		TokenProvider:            pluginhost.StaticTokenProvider{AccessToken: "tok"},
		KVStore:                  kv,
		SSRFGuard: &ssrf.Guard{
			AllowHTTP: true,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			},
		},
		MailTLSConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only
		MailDialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			c, s := net.Pipe()
			if strings.HasSuffix(addr, ":465") {
				go serveMockSMTP(tls.Server(s, &tls.Config{Certificates: []tls.Certificate{cert}}), &smtpReceived)
			} else {
				go serveMockIMAP(s)
			}
			return c, nil
		},
		GatewayClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/plugin/v1/self/config" {
					body := `{"plugin_id":"external-mail","config":{"sync_interval_seconds":300,"sync_window_days":90}}`
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
			}),
		},
		OutboundClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token":
					return jsonHTTPResp(http.StatusOK, `{"access_token":"gmail-tok","refresh_token":"gmail-ref","expires_in":3600}`), nil
				case r.URL.Host == "gmail.googleapis.com" && r.URL.Path == "/gmail/v1/users/me/labels":
					return jsonHTTPResp(http.StatusOK, `{"labels":[{"id":"INBOX","name":"INBOX","messagesTotal":1,"messagesUnread":1}]}`), nil
				case r.URL.Host == "gmail.googleapis.com" && strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages") && !strings.Contains(r.URL.Path, "/messages/"):
					return jsonHTTPResp(http.StatusOK, `{"messages":[{"id":"gm-1"}]}`), nil
				case r.URL.Host == "gmail.googleapis.com" && strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/gm-1"):
					return jsonHTTPResp(http.StatusOK, `{"id":"gm-1","threadId":"th-1","labelIds":["INBOX","UNREAD"],"snippet":"Hi Gmail","internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Gmail Hello"},{"name":"From","value":"boss@gmail.com"}]}}`), nil
				case r.URL.Host == "gmail.googleapis.com" && r.URL.Path == "/gmail/v1/users/me/profile":
					return jsonHTTPResp(http.StatusOK, `{"emailAddress":"wasm@gmail.com","historyId":"101"}`), nil
				case r.URL.Host == "gmail.googleapis.com" && r.URL.Path == "/gmail/v1/users/me/history":
					return jsonHTTPResp(http.StatusOK, `{"history":[{"messagesAdded":[{"message":{"id":"gm-1"}}]}],"historyId":"102"}`), nil
				case r.URL.Host == "graph.microsoft.com" && strings.HasPrefix(r.URL.Path, "/v1.0/me/mailFolders"):
					return jsonHTTPResp(http.StatusOK, `{"value":[{"id":"inbox-id","displayName":"Inbox","totalItemCount":1,"unreadItemCount":0}]}`), nil
				default:
					return jsonHTTPResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}
	defer rt.Close(context.Background())

	callHTTP := func(method, path string, mailboxID string, body any) (int, map[string]any) {
		var b64 string
		if body != nil {
			raw, _ := json.Marshal(body)
			b64 = base64.StdEncoding.EncodeToString(raw)
		}
		hdrs := map[string]string{"Content-Type": "application/json"}
		if mailboxID != "" {
			hdrs["X-Urmail-Mailbox-ID"] = mailboxID
		}
		in, _ := json.Marshal(plugingo.HTTPRequest{
			Method:  method,
			Path:    path,
			Headers: hdrs,
			BodyB64: b64,
		})
		outRaw, err := rt.Call(context.Background(), "handle_http", in, 0)
		if err != nil {
			t.Fatalf("handle_http %s %s: %v", method, path, err)
		}
		var resp plugingo.HTTPResponse
		if err := json.Unmarshal(outRaw, &resp); err != nil {
			t.Fatalf("unmarshal HTTPResponse: %v", err)
		}
		decoded, _ := base64.StdEncoding.DecodeString(resp.BodyB64)
		var parsed map[string]any
		_ = json.Unmarshal(decoded, &parsed)
		return resp.Status, parsed
	}

	// 0. Status endpoint
	st, statusBody := callHTTP("GET", "/v1/external/status", "", nil)
	if st != 200 || statusBody["enabled"] != true || statusBody["allow_user_binding"] != true {
		t.Fatalf("GET /v1/external/status failed: %d %v", st, statusBody)
	}

	// 1. BYO OAuth App setup + Start + Callback (Gmail)
	st, _ = callHTTP("PUT", "/v1/external/oauth/apps", "", map[string]any{
		"provider":      "gmail",
		"client_id":     "cid-1",
		"client_secret": "csec-1",
		"redirect_uri":  "https://mail.example.com/api/v1/oauth/external/callback",
		"enabled":       true,
	})
	if st != 200 {
		t.Fatalf("PUT oauth/apps expected 200, got %d", st)
	}
	st, startBody := callHTTP("POST", "/v1/external/oauth/start", "7", map[string]any{"provider": "gmail"})
	if st != 200 || startBody["state"] == "" {
		t.Fatalf("POST oauth/start failed: %d %v", st, startBody)
	}
	st, cbBody := callHTTP("POST", "/v1/external/oauth/callback", "7", map[string]any{
		"code":  "auth-code-1",
		"state": startBody["state"],
	})
	if st != 200 {
		t.Fatalf("POST oauth/callback failed: %d %v", st, cbBody)
	}
	gmailAcctID := cbBody["account"].(map[string]any)["id"].(string)

	// 2. Gmail ListFolders + Sync
	st, foldersBody := callHTTP("GET", "/v1/external/accounts/"+gmailAcctID+"/folders", "7", nil)
	if st != 200 || len(foldersBody["folders"].([]any)) != 1 {
		t.Fatalf("Gmail ListFolders failed: %d %v", st, foldersBody)
	}
	st, syncBody := callHTTP("POST", "/v1/external/accounts/"+gmailAcctID+"/sync", "7", nil)
	if st != 200 || syncBody["synced"].(float64) != 1 {
		t.Fatalf("Gmail Sync failed: %d %v", st, syncBody)
	}

	// 3. MSGraph account + ListFolders
	st, msBody := callHTTP("POST", "/v1/external/accounts", "7", map[string]any{
		"provider":     "msgraph",
		"email":        "user@outlook.com",
		"access_token": "ms-tok",
	})
	if st != 201 {
		t.Fatalf("POST msgraph account failed: %d %v", st, msBody)
	}
	msAcctID := msBody["account"].(map[string]any)["id"].(string)
	st, msFolders := callHTTP("GET", "/v1/external/accounts/"+msAcctID+"/folders", "7", nil)
	if st != 200 || len(msFolders["folders"].([]any)) != 1 {
		t.Fatalf("MSGraph ListFolders failed: %d %v", st, msFolders)
	}

	// 4. Generic IMAP/SMTP account + Sync + Send + Body Cache
	st, imapBody := callHTTP("POST", "/v1/external/accounts", "7", map[string]any{
		"provider":      "generic_imap_smtp",
		"email":         "alice@example.com",
		"imap_host":     "imap.example.com",
		"imap_port":     143,
		"imap_tls_mode": "plain",
		"smtp_host":     "smtp.example.com",
		"smtp_port":     465,
		"smtp_tls_mode": "tls",
		"username":      "alice@example.com",
		"password":      "pw",
	})
	if st != 201 {
		t.Fatalf("POST imap account failed: %d %v", st, imapBody)
	}
	imapAcctID := imapBody["account"].(map[string]any)["id"].(string)

	st, _ = callHTTP("POST", "/v1/external/accounts/"+imapAcctID+"/sync", "7", nil)
	if st != 200 {
		t.Fatalf("IMAP sync failed: %d", st)
	}
	st, msgBody := callHTTP("GET", "/v1/external/accounts/"+imapAcctID+"/messages/INBOX%3A42", "7", nil)
	if st != 200 || msgBody["cached"] != false {
		t.Fatalf("IMAP GetMessage failed: %d %v", st, msgBody)
	}
	st, msgBody2 := callHTTP("GET", "/v1/external/accounts/"+imapAcctID+"/messages/INBOX%3A42", "7", nil)
	if st != 200 || msgBody2["cached"] != true {
		t.Fatalf("expected cached=true on second GetMessage, got %d %v", st, msgBody2)
	}

	st, _ = callHTTP("POST", "/v1/external/accounts/"+imapAcctID+"/send", "7", map[string]any{
		"to":        []string{"bob@example.com"},
		"subject":   "Hello from WASM",
		"text_body": "Body via pluginhost SMTP",
	})
	if st != 200 {
		t.Fatalf("SMTP send failed: %d", st)
	}

	// 5. Unified Inbox across Gmail + IMAP
	st, unified := callHTTP("GET", "/v1/external/unified-inbox", "7", nil)
	if st != 200 || unified["total"].(float64) < 2 {
		t.Fatalf("UnifiedInbox expected >=2 messages, got %d %v", st, unified)
	}
	// Capability-relative path /status also works
	st, capStatus := callHTTP("GET", "/status", "", nil)
	if st != 200 || capStatus["enabled"] != true {
		t.Fatalf("GET /status failed: %d %v", st, capStatus)
	}

	// 6. OnTick + OnAction
	tickRaw, err := rt.Call(context.Background(), "on_tick", []byte(`{"tick_name":"sync_external_mail","now_unix":1700000000}`), 0)
	if err != nil {
		t.Fatalf("on_tick: %v", err)
	}
	var tickResp plugingo.TickResponse
	if err := json.Unmarshal(tickRaw, &tickResp); err != nil || !tickResp.OK {
		t.Fatalf("unexpected on_tick: %s err=%v", string(tickRaw), err)
	}

	actRaw, err := rt.Call(context.Background(), "on_action", []byte(`{"action_id":"sync_now"}`), 0)
	if err != nil {
		t.Fatalf("on_action: %v", err)
	}
	var actResp plugingo.ActionResponse
	if err := json.Unmarshal(actRaw, &actResp); err != nil || !actResp.OK {
		t.Fatalf("unexpected on_action: %s err=%v", string(actRaw), err)
	}
}

func jsonHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
}

func generateSelfSignedCert(t *testing.T, dnsName string) tls.Certificate {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}

func serveMockIMAP(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = fmt.Fprintf(conn, "* OK Mock IMAP\r\n")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 2)
		if len(parts) < 2 {
			continue
		}
		tag, cmd := parts[0], parts[1]
		upper := strings.ToUpper(cmd)
		switch {
		case upper == "CAPABILITY":
			_, _ = fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 UIDPLUS\r\n%s OK CAPABILITY\r\n", tag)
		case strings.HasPrefix(upper, "LOGIN "):
			_, _ = fmt.Fprintf(conn, "%s OK LOGIN\r\n", tag)
		case strings.HasPrefix(upper, "SELECT "):
			_, _ = fmt.Fprintf(conn, "* 1 EXISTS\r\n* OK [UIDVALIDITY 100]\r\n%s OK SELECT\r\n", tag)
		case strings.HasPrefix(upper, "UID SEARCH "):
			_, _ = fmt.Fprintf(conn, "* SEARCH 42\r\n%s OK SEARCH\r\n", tag)
		case strings.HasPrefix(upper, "UID FETCH ") && strings.Contains(upper, "BODY.PEEK[HEADER]"):
			hdr := "Subject: IMAP Hello\r\nFrom: sender@example.com\r\n\r\n"
			_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID 42 FLAGS () RFC822.SIZE %d BODY[HEADER] {%d}\r\n%s)\r\n%s OK FETCH\r\n", len(hdr), len(hdr), hdr, tag)
		case strings.HasPrefix(upper, "UID FETCH ") && strings.Contains(upper, "BODY.PEEK[]"):
			full := "Subject: IMAP Hello\r\nFrom: sender@example.com\r\n\r\nIMAP Body"
			_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID 42 FLAGS (\\Seen) RFC822.SIZE %d BODY[] {%d}\r\n%s)\r\n%s OK FETCH\r\n", len(full), len(full), full, tag)
		case upper == "LOGOUT":
			_, _ = fmt.Fprintf(conn, "* BYE\r\n%s OK LOGOUT\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s OK\r\n", tag)
		}
	}
}

func serveMockSMTP(conn net.Conn, dataOut *strings.Builder) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = fmt.Fprintf(conn, "220 mock.smtp.local ESMTP\r\n")
	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if inData {
			if trimmed == "." {
				inData = false
				_, _ = fmt.Fprintf(conn, "250 2.0.0 OK\r\n")
				continue
			}
			dataOut.WriteString(line)
			continue
		}
		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, "EHLO "), strings.HasPrefix(upper, "HELO "):
			_, _ = fmt.Fprintf(conn, "250-mock.smtp.local\r\n250 AUTH PLAIN\r\n")
		case strings.HasPrefix(upper, "AUTH PLAIN "):
			_, _ = fmt.Fprintf(conn, "235 2.7.0 OK\r\n")
		case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
			_, _ = fmt.Fprintf(conn, "250 OK\r\n")
		case upper == "DATA":
			inData = true
			_, _ = fmt.Fprintf(conn, "354 End data\r\n")
		case upper == "QUIT":
			_, _ = fmt.Fprintf(conn, "221 Bye\r\n")
			return
		default:
			_, _ = fmt.Fprintf(conn, "250 OK\r\n")
		}
	}
}
