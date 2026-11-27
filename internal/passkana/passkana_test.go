package passkana

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenesparta/cnayp-discord-bot/internal/awsapi"
)

const (
	app = "cnayp_discord_bot"
	// marker stands for the token: a text that must never be shown.
	marker = "MTIz.MARKER-7f3a9c.discord-token"
)

var creds = awsapi.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", SessionToken: "session"}

// An answer the fake vault gives, in order, one per request.
type answer struct {
	status  int
	media   string
	body    string
	headers map[string]string
	// stall holds the request until the client gives up on it.
	stall bool
}

func batchOf(appName string, missing []string, params ...map[string]any) string {
	if missing == nil {
		missing = []string{}
	}
	body, _ := json.Marshal(map[string]any{"app": appName, "parameters": params, "missing_required": missing})
	return string(body)
}

func token() map[string]any {
	return map[string]any{
		"path": "/kenesparta/cnayp_discord_bot/DISCORD_TOKEN", "env": "DISCORD_TOKEN", "type": "secure",
		"required": true, "secret": true, "source": "stored", "version": 3, "value": marker,
	}
}

func ok(params ...map[string]any) answer {
	return answer{status: 200, media: mediaJSON, body: batchOf(app, nil, params...),
		headers: map[string]string{headerRequest: "req-1"}}
}

func problem(status int, code string) answer {
	return answer{status: status, media: mediaProblem,
		body:    fmt.Sprintf(`{"type":"about:blank","title":"t","status":%d,"code":%q,"detail":"the vault says no"}`, status, code),
		headers: map[string]string{headerRequest: "req-9"}}
}

// vault serves answers in order and records every request it was sent.
type vault struct {
	server   *httptest.Server
	answers  []answer
	mu       sync.Mutex
	requests []*http.Request
	served   atomic.Int32
}

func newVault(t *testing.T, answers ...answer) *vault {
	t.Helper()
	v := &vault{answers: answers}
	v.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(v.served.Add(1)) - 1
		v.mu.Lock()
		v.requests = append(v.requests, r.Clone(context.Background()))
		v.mu.Unlock()
		if n >= len(v.answers) {
			t.Errorf("request %d was not expected", n+1)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		a := v.answers[n]
		if a.stall {
			<-r.Context().Done()
			return
		}
		for name, value := range a.headers {
			w.Header().Set(name, value)
		}
		if a.media != "" {
			w.Header().Set("Content-Type", a.media)
		}
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(v.server.Close)
	return v
}

// client points a client at the fake vault, with no real waits, and returns
// it with the log it writes and the waits it asked for.
func (v *vault) client(t *testing.T) (*Client, *bytes.Buffer, *[]time.Duration) {
	t.Helper()
	base, err := url.Parse(v.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	c := New(Endpoint{base: base, region: "us-east-1"}, creds, slog.New(slog.NewJSONHandler(&log, nil)))
	c.attemptTimeout = 50 * time.Millisecond
	c.totalTimeout = 2 * time.Second
	c.jitter = func(d time.Duration) time.Duration { return d }
	waits := &[]time.Duration{}
	c.sleep = func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return nil
	}
	return c, &log, waits
}

func TestLoadReadsTheTokenInOneSignedRequest(t *testing.T) {
	v := newVault(t, ok(token()))
	c, log, _ := v.client(t)

	params, err := c.Load(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	got, err := params.Secure("DISCORD_TOKEN")
	if err != nil || got != marker {
		t.Fatalf("Secure() = %q, %v", got, err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.requests) != 1 {
		t.Fatalf("%d requests, want 1", len(v.requests))
	}
	r := v.requests[0]
	if r.Method != http.MethodGet || r.URL.Path != "/v1/apps/cnayp_discord_bot/params" || r.URL.RawQuery != "" {
		t.Errorf("request = %s %s", r.Method, r.URL)
	}
	auth := r.Header.Get("Authorization")
	day := time.Now().UTC().Format("20060102")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/"+day+"/us-east-1/lambda/aws4_request") {
		t.Errorf("Authorization = %q, want a signature for the service lambda", auth)
	}
	if r.Header.Get("X-Amz-Security-Token") != "session" {
		t.Error("the session token was not sent")
	}
	if r.Header.Get("Content-Type") != "" {
		t.Error("a request with no body sent a Content-Type")
	}

	line := log.String()
	for _, want := range []string{`"msg":"loaded the parameters of the app"`, `"app":"cnayp_discord_bot"`,
		`"profile":"prod"`, `"attempts":1`, `"request_id":"req-1"`} {
		if !strings.Contains(line, want) {
			t.Errorf("log %s lacks %s", line, want)
		}
	}
	if params.RequestID() != "req-1" {
		t.Errorf("RequestID() = %q", params.RequestID())
	}
}

func TestLoadTriesAgainWhatVaultClientTriesAgain(t *testing.T) {
	plain := func(status int) answer { return answer{status: status, media: "text/plain", body: "nope"} }
	tests := []struct {
		name     string
		answers  []answer
		requests int
		// code is the error's code; empty means the load succeeds.
		code  string
		waits []time.Duration
	}{
		{name: "a locked instance, then an answer", answers: []answer{problem(503, "key.unavailable"), ok(token())},
			requests: 2, waits: []time.Duration{250 * time.Millisecond}},
		{name: "AWS's own 5xx, then an answer", answers: []answer{plain(502), ok(token())}, requests: 2},
		{name: "no answer in time, twice, then an answer",
			answers: []answer{{stall: true}, {stall: true}, ok(token())}, requests: 3,
			waits: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond}},
		{name: "AWS's 5xx three times", answers: []answer{plain(500), plain(500), plain(500)},
			requests: 3, code: "client.timeout"},
		{name: "AWS busy three times", answers: []answer{plain(429), plain(429), plain(429)},
			requests: 3, code: "service.rate_limited"},
		{name: "rate limited with a delay", requests: 2, waits: []time.Duration{time.Second}, answers: []answer{
			{status: 429, media: mediaProblem, body: `{"code":"service.rate_limited"}`, headers: map[string]string{"Retry-After": "1"}},
			ok(token()),
		}},
		{name: "a refusal of the policy", answers: []answer{problem(403, "auth.forbidden")}, requests: 1, code: "auth.forbidden"},
		{name: "an app the schema lacks", answers: []answer{problem(404, "param.undeclared")}, requests: 1, code: "param.undeclared"},
		{name: "a vault 4xx with another code", answers: []answer{problem(400, "request.invalid")}, requests: 1, code: "request.invalid"},
		{name: "AWS refuses the signature", answers: []answer{plain(403)}, requests: 1, code: "auth.unauthenticated"},
		{name: "AWS refuses an expired session", requests: 1, code: "auth.session_expired", answers: []answer{
			{status: 403, media: "application/json", body: "{}", headers: map[string]string{"X-Amzn-Errortype": "ExpiredTokenException:"}},
		}},
		{name: "a page that is not the vault", answers: []answer{{status: 200, media: "text/html", body: "<html>"}},
			requests: 1, code: "service.unreachable"},
		{name: "a redirect is not followed", requests: 1, code: "service.unreachable", answers: []answer{
			{status: 302, headers: map[string]string{"Location": "https://example.com/"}},
		}},
		{name: "the batch of another app", answers: []answer{{status: 200, media: mediaJSON, body: batchOf("budget", nil, token())}},
			requests: 1, code: "service.unreachable"},
		{name: "a required parameter with no value", requests: 1, code: "param.missing_required", answers: []answer{
			{status: 200, media: mediaJSON, body: batchOf(app, []string{"/kenesparta/cnayp_discord_bot/DISCORD_TOKEN"}, map[string]any{
				"path": "/kenesparta/cnayp_discord_bot/DISCORD_TOKEN", "type": "secure", "required": true,
				"secret": true, "source": "unset",
			})},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newVault(t, tt.answers...)
			c, _, waits := v.client(t)
			params, err := c.Load(context.Background(), app)
			if got := int(v.served.Load()); got != tt.requests {
				t.Errorf("%d requests, want %d", got, tt.requests)
			}
			if tt.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := params.Secure("DISCORD_TOKEN"); err != nil {
					t.Error(err)
				}
			} else {
				var e *Error
				if !errors.As(err, &e) || e.Code != tt.code {
					t.Fatalf("err = %v, want code %s", err, tt.code)
				}
			}
			if tt.waits != nil && fmt.Sprint(*waits) != fmt.Sprint(tt.waits) {
				t.Errorf("waits = %v, want %v", *waits, tt.waits)
			}
		})
	}
}

func TestLoadSendsNothingWithoutCredentialsOrAnApp(t *testing.T) {
	v := newVault(t)
	c, _, _ := v.client(t)
	if _, err := c.Load(context.Background(), "Not An App"); !strings.Contains(fmt.Sprint(err), "param.undeclared") {
		t.Errorf("err = %v", err)
	}
	c.creds = awsapi.Credentials{}
	if _, err := c.Load(context.Background(), app); !strings.Contains(fmt.Sprint(err), "auth.session_expired") {
		t.Errorf("err = %v", err)
	}
	if v.served.Load() != 0 {
		t.Errorf("%d requests sent", v.served.Load())
	}
}

func TestLoadStopsAtTheTotalBound(t *testing.T) {
	v := newVault(t, answer{stall: true}, answer{stall: true}, answer{stall: true})
	c, _, _ := v.client(t)
	c.sleep = sleep
	c.totalTimeout = 80 * time.Millisecond
	start := time.Now()
	_, err := c.Load(context.Background(), app)
	if !strings.Contains(fmt.Sprint(err), "client.timeout") {
		t.Errorf("err = %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the load took %v past its bound", took)
	}
}

func TestSecureAnswersOnlyASecureValue(t *testing.T) {
	v := newVault(t, ok(token(),
		map[string]any{"path": "/kenesparta/cnayp_discord_bot/GUILD", "type": "string", "required": false,
			"secret": false, "source": "default", "value": "1"},
		map[string]any{"path": "/kenesparta/cnayp_discord_bot/SPARE", "type": "secure", "required": false,
			"secret": true, "source": "unset"},
	))
	c, log, _ := v.client(t)
	params, err := c.Load(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), `"unset":1`) || !strings.Contains(log.String(), `"parameters":3`) {
		t.Errorf("log = %s", log)
	}
	for key, code := range map[string]string{"GUILD": "param.type_mismatch", "SPARE": "param.not_found", "OTHER": "param.undeclared"} {
		if _, err := params.Secure(key); !strings.Contains(fmt.Sprint(err), code) {
			t.Errorf("Secure(%s) = %v, want %s", key, err, code)
		}
	}
}

// TestNothingPrintsTheToken is the guard: no way of printing what a load
// holds, nor any error or log line, may carry the value.
func TestNothingPrintsTheToken(t *testing.T) {
	v := newVault(t, ok(token()))
	c, log, _ := v.client(t)
	params, err := c.Load(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	var printed bytes.Buffer
	fmt.Fprintf(&printed, "%v %+v %#v %s", params, params, params, params)
	slog.New(slog.NewJSONHandler(&printed, nil)).Info("x", "params", params)
	for _, key := range []string{"GUILD", "OTHER"} {
		_, err := params.Secure(key)
		fmt.Fprint(&printed, err)
	}
	if strings.Contains(printed.String()+log.String(), marker) {
		t.Errorf("the token was printed: %s %s", printed.String(), log.String())
	}
}

func TestParseEndpoint(t *testing.T) {
	good := "https://m45s53drwlncuq3ebhcvs2ws7i0lranh.lambda-url.us-east-1.on.aws/"
	e, err := ParseEndpoint(good)
	if err != nil || e.Region() != "us-east-1" || e.base.String() != strings.TrimSuffix(good, "/") {
		t.Fatalf("ParseEndpoint(%q) = %+v, %v", good, e, err)
	}
	if _, err := ParseEndpoint(strings.TrimSuffix(good, "/")); err != nil {
		t.Errorf("without the slash: %v", err)
	}
	for _, bad := range []string{
		"", "http://abc.lambda-url.us-east-1.on.aws", "https://abc.lambda-url.us-east-1.on.aws/v1",
		"https://abc.lambda-url.us-east-1.on.aws:443", "https://user@abc.lambda-url.us-east-1.on.aws",
		"https://abc.lambda-url.us-east-1.on.aws?x=1", "https://abc.example.com", "https://ABC.lambda-url.us-east-1.on.aws",
		"https://abc.lambda-url.us-east-1.on.aws.evil.com",
	} {
		if _, err := ParseEndpoint(bad); err == nil {
			t.Errorf("ParseEndpoint(%q) accepted it", bad)
		}
	}
}
