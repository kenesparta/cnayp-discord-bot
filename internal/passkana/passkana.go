// Package passkana loads an app's parameters from passkana, the owner's vault
// (personal-infra §5.23), the way passkana's own vault-client loads them for its
// Rust services (passkana.app, crates/vault-client, FR-0012): one GET of
// /v1/apps/<app>/params from the vault's Function URL, signed with Signature
// Version 4 for the service "lambda" with the execution role's credentials, in
// at most three bounded attempts.
//
// It is written on the standard library and internal/awsapi, as the rest of the
// bot is. It knows nothing about Discord. What it loads stays in memory: it is
// never written to a file, to the environment or to a log line, and every way
// of printing it is redacted.
package passkana

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kenesparta/cnayp-discord-bot/internal/awsapi"
)

// The bounds of a load, vault-client's own: at most three requests, each
// within two seconds, all within seven.
const (
	maxAttempts    = 3
	attemptTimeout = 2 * time.Second
	totalTimeout   = 7 * time.Second
	// firstWait is the longest wait before the second attempt. It doubles
	// before each later one, and a wait is drawn between its half and whole.
	firstWait = 250 * time.Millisecond
	// maxBody caps what is read of an answer. A batch of one app is a few
	// hundred bytes; a body past this is not the vault's.
	maxBody = 1 << 20
)

const (
	service       = "lambda"
	mediaJSON     = "application/json"
	mediaProblem  = "application/problem+json"
	headerRequest = "X-Request-Id"
)

// An Endpoint is the address of the vault: an https Function URL, and the
// region it is signed for.
type Endpoint struct {
	base   *url.URL
	region string
}

// ParseEndpoint accepts exactly https://<id>.lambda-url.<region>.on.aws, with
// or without a trailing slash, and refuses anything else, as vault-client does:
// an address that is not a vault's is never called.
func ParseEndpoint(raw string) (Endpoint, error) {
	invalid := func(reason string) (Endpoint, error) {
		return Endpoint{}, fmt.Errorf("passkana: the address is not the URL of a vault: %s", reason)
	}
	if raw == "" {
		return invalid("it is empty")
	}
	if len(raw) > 255 {
		return invalid("it has more than 255 characters")
	}
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		return invalid("it does not start with https://")
	}
	host := strings.TrimSuffix(rest, "/")
	for _, mark := range []struct{ char, reason string }{
		{"@", "it names a user"}, {"?", "it has a query"}, {"#", "it has a fragment"},
		{"/", "it has a path"}, {":", "it has a port"},
	} {
		if strings.Contains(host, mark.char) {
			return invalid(mark.reason)
		}
	}
	labels := strings.Split(host, ".")
	if len(labels) != 5 || labels[1] != "lambda-url" || labels[3] != "on" || labels[4] != "aws" ||
		!isLabel(labels[0], false) || !isLabel(labels[2], true) {
		return invalid("its host is not <id>.lambda-url.<region>.on.aws")
	}
	return Endpoint{base: &url.URL{Scheme: "https", Host: host}, region: labels[2]}, nil
}

// Region is the region the vault's requests are signed for.
func (e Endpoint) Region() string { return e.region }

// isLabel reports whether s is a non-empty run of lower-case letters and
// digits, and of hyphens when dashes is set.
func isLabel(s string, dashes bool) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case 'a' <= r && r <= 'z', '0' <= r && r <= '9':
		case dashes && r == '-':
		default:
			return false
		}
	}
	return true
}

// A Client loads parameters from one vault with one set of credentials.
type Client struct {
	endpoint Endpoint
	creds    awsapi.Credentials
	http     *http.Client
	logger   *slog.Logger
	// The bounds of one attempt and of the whole load.
	attemptTimeout, totalTimeout time.Duration
	// The clock, the draw of a wait and the wait itself, which a test replaces.
	now    func() time.Time
	jitter func(time.Duration) time.Duration
	sleep  func(context.Context, time.Duration) error
}

// New returns a client of the vault at endpoint that signs with creds: on
// Lambda, the execution role's.
func New(endpoint Endpoint, creds awsapi.Credentials, logger *slog.Logger) *Client {
	return &Client{
		endpoint: endpoint,
		creds:    creds,
		http: &http.Client{
			// An answer of the vault is never a redirect; one is not followed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		logger:         logger,
		attemptTimeout: attemptTimeout,
		totalTimeout:   totalTimeout,
		now:            time.Now,
		jitter:         halfToWhole,
		sleep:          sleep,
	}
}

// Load reads every parameter the vault's schema declares for app, in one
// signed batch get, and tries again only what vault-client tries again:
//
//   - a code under auth. or param. never;
//   - service.rate_limited, after the delay the vault asks for when that fits;
//   - any other answer of the vault with a 5xx, key.unavailable included;
//   - no answer in time, no connection, or AWS's own 5xx or 429.
//
// The error is an *Error, whose Code is the stable code of the last failure, or
// client.timeout when it got no answer of the vault. An answer that names a
// required parameter with no value fails with param.missing_required.
func (c *Client) Load(ctx context.Context, app string) (Parameters, error) {
	if !isApp(app) {
		return Parameters{}, &Error{Code: "param.undeclared", text: "the name is not an app's"}
	}
	if c.creds.AccessKeyID == "" || c.creds.SecretAccessKey == "" {
		return Parameters{}, &Error{Code: "auth.session_expired", text: "the process has no AWS credentials"}
	}

	started := c.now()
	deadline := started.Add(c.totalTimeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var last *failure
	for made := 1; made <= maxAttempts; made++ {
		params, fail := c.attempt(ctx, app)
		if fail == nil {
			if len(params.missing) > 0 {
				return Parameters{}, &Error{
					Code:      "param.missing_required",
					RequestID: params.requestID,
					text:      "the vault holds no value for " + strings.Join(params.missing, ", "),
				}
			}
			c.logger.Info("loaded the parameters of the app",
				"app", app, "profile", "prod", "parameters", len(params.values),
				"unset", params.unset, "attempts", made, "request_id", params.requestID)
			return params, nil
		}
		last = fail

		wait, again := fail.next(made, c.jitter)
		if !again || made == maxAttempts || c.now().Add(wait).After(deadline) {
			break
		}
		c.logger.Warn("an attempt to load the parameters failed, and another one follows",
			"app", app, "attempt", made, "failure", fail.name(), "wait_ms", wait.Milliseconds(),
			"request_id", fail.requestID)
		if err := c.sleep(ctx, wait); err != nil {
			break
		}
	}
	return Parameters{}, last.final()
}

// attempt sends one signed request and reads its answer.
func (c *Client) attempt(ctx context.Context, app string) (Parameters, *failure) {
	ctx, cancel := context.WithTimeout(ctx, c.attemptTimeout)
	defer cancel()

	target := *c.endpoint.base
	target.Path = "/v1/apps/" + app + "/params"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return Parameters{}, &failure{kind: notSent}
	}
	awsapi.Sign(req, nil, c.creds, c.endpoint.region, service, c.now())

	resp, err := c.http.Do(req)
	if err != nil {
		// Neither the request nor its URL may reach the text: the URL is the
		// vault's, and the transport's error says nothing an operator needs.
		if ctx.Err() != nil {
			return Parameters{}, &failure{kind: noAnswer}
		}
		return Parameters{}, &failure{kind: notSent}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Parameters{}, &failure{kind: noAnswer}
	}
	requestID := resp.Header.Get(headerRequest)
	if len(body) > maxBody {
		return Parameters{}, &failure{kind: notTheVault, status: resp.StatusCode}
	}

	if resp.StatusCode == http.StatusOK && hasMediaType(resp, mediaJSON) {
		params, ok := batch(body, app)
		if !ok {
			return Parameters{}, &failure{kind: notTheVault, status: resp.StatusCode}
		}
		params.requestID = requestID
		return params, nil
	}
	return Parameters{}, refusal(resp, body, requestID)
}

// refusal sorts an answer that is not a batch: a problem document of the vault
// with its code, then AWS's own answers by their status.
func refusal(resp *http.Response, body []byte, requestID string) *failure {
	if resp.StatusCode >= 400 && hasMediaType(resp, mediaProblem) {
		var problem struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && isCode(problem.Code) {
			return &failure{
				kind: refused, status: resp.StatusCode, code: problem.Code,
				text: shortText(problem.Detail), requestID: requestID,
				retryAfter: retryAfter(resp.Header.Get("Retry-After")),
			}
		}
	}
	switch {
	case resp.StatusCode == http.StatusForbidden &&
		strings.HasPrefix(resp.Header.Get("X-Amzn-Errortype"), "ExpiredToken"):
		return &failure{kind: refused, status: resp.StatusCode, code: "auth.session_expired",
			text: "AWS refused the session as expired"}
	case resp.StatusCode == http.StatusForbidden:
		return &failure{kind: refused, status: resp.StatusCode, code: "auth.unauthenticated",
			text: "AWS refused the signature or the role"}
	case resp.StatusCode == http.StatusTooManyRequests:
		return &failure{kind: busy, status: resp.StatusCode}
	default:
		return &failure{kind: notTheVault, status: resp.StatusCode}
	}
}

// batch reads the answer of a batch get of app. Anything that does not have
// the batch's shape is not the vault's answer.
func batch(body []byte, app string) (Parameters, bool) {
	var reply struct {
		App        string `json:"app"`
		Parameters []struct {
			Path    string           `json:"path"`
			Secret  bool             `json:"secret"`
			Source  string           `json:"source"`
			Version *uint32          `json:"version"`
			Value   *string          `json:"value"`
			Items   *json.RawMessage `json:"items"`
		} `json:"parameters"`
		MissingRequired []string `json:"missing_required"`
	}
	if json.Unmarshal(body, &reply) != nil || reply.App != app || reply.Parameters == nil {
		return Parameters{}, false
	}

	params := Parameters{app: app, values: map[string]value{}, missing: reply.MissingRequired}
	prefix := "/" + app + "/"
	for _, p := range reply.Parameters {
		// A path is /<owner>/<app>/<key>; the key is what a caller asks for.
		at := strings.Index(p.Path, prefix)
		if at < 0 || p.Path[0] != '/' || at+len(prefix) == len(p.Path) {
			return Parameters{}, false
		}
		key := p.Path[at+len(prefix):]
		switch {
		case p.Source == "stored" && p.Version != nil && p.Value != nil,
			p.Source == "default" && p.Version == nil && p.Value != nil:
			params.values[key] = value{kind: held(p.Secret, p.Items != nil), text: *p.Value}
		case p.Source == "unset" && p.Version == nil && p.Value == nil:
			params.values[key] = value{kind: held(p.Secret, p.Items != nil), unset: true}
			params.unset++
		default:
			return Parameters{}, false
		}
	}
	return params, true
}

// held is the type of a value itself, which is the stored version's and may
// not be the declared one: a list has items, and a secret that is no list is
// secure.
func held(secret, items bool) string {
	switch {
	case items:
		return "string_list"
	case secret:
		return "secure"
	default:
		return "string"
	}
}

// Parameters are what one load read for one app.
type Parameters struct {
	app       string
	values    map[string]value
	unset     int
	missing   []string
	requestID string
}

type value struct {
	kind  string
	text  string
	unset bool
}

// Secure returns the value of the secure parameter key, the name vault.yaml
// gives it below the app (DISCORD_TOKEN). A lookup that cannot be answered is
// an error, never a default: param.undeclared for a key the schema does not
// declare, param.type_mismatch for a parameter that is not secure, and
// param.not_found for one with no value.
func (p Parameters) Secure(key string) (string, error) {
	v, ok := p.values[key]
	switch {
	case !ok:
		return "", &Error{Code: "param.undeclared", text: "the schema declares no " + key + " for " + p.app}
	case v.kind != "secure":
		return "", &Error{Code: "param.type_mismatch", text: key + " is a " + v.kind + ", not secure"}
	case v.unset:
		return "", &Error{Code: "param.not_found", text: key + " has no value"}
	}
	return v.text, nil
}

// RequestID is the vault's ID of the read, which names its audit entry.
func (p Parameters) RequestID() string { return p.requestID }

// String keeps the values out of fmt's %v and %s.
func (p Parameters) String() string { return "passkana.Parameters{" + p.app + ", redacted}" }

// GoString keeps the values out of fmt's %#v.
func (p Parameters) GoString() string { return p.String() }

// LogValue keeps the values out of slog.
func (p Parameters) LogValue() slog.Value { return slog.StringValue(p.String()) }

// An Error is a load or a lookup that failed. It never carries a value.
type Error struct {
	// Code is vault-client's stable code: auth.forbidden, param.missing_required,
	// client.timeout, and so on.
	Code string
	// Status is the HTTP status of the last answer, or 0 without one.
	Status int
	// RequestID is the vault's ID of the request, when the vault answered.
	RequestID string
	text      string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("passkana: " + e.Code + ": " + e.text)
	if e.RequestID != "" {
		b.WriteString(" (request " + e.RequestID + ")")
	}
	return b.String()
}

type failureKind int

const (
	// refused is an answer with a code: the vault's, or AWS's 403.
	refused failureKind = iota
	// busy is AWS's own 429 in front of the vault.
	busy
	// notSent is a request that never reached the vault.
	notSent
	// noAnswer is an attempt that ran out of time.
	noAnswer
	// notTheVault is an answer that is not the vault's.
	notTheVault
)

// A failure is how one attempt failed.
type failure struct {
	kind       failureKind
	status     int
	code       string
	text       string
	requestID  string
	retryAfter time.Duration
}

// next says whether the attempt numbered made is followed by another, and the
// wait before it.
func (f *failure) next(made int, jitter func(time.Duration) time.Duration) (time.Duration, bool) {
	wait := jitter(firstWait << (made - 1))
	switch f.kind {
	case refused:
		switch {
		case strings.HasPrefix(f.code, "auth.") || strings.HasPrefix(f.code, "param."):
			return 0, false
		case f.code == "service.rate_limited":
			return max(wait, f.retryAfter), true
		default:
			return wait, f.status >= 500 && f.status <= 599
		}
	case busy, notSent, noAnswer:
		return wait, true
	default:
		return wait, f.gotNoAnswer()
	}
}

// gotNoAnswer reports whether the attempt got no answer of the vault: no
// connection, no answer in time, or AWS's own 5xx in front of it.
func (f *failure) gotNoAnswer() bool {
	switch f.kind {
	case notSent, noAnswer:
		return true
	case notTheVault:
		return f.status >= 500 && f.status <= 599
	default:
		return false
	}
}

// name is what a log line calls the failure: its code, or fixed words.
func (f *failure) name() string {
	switch f.kind {
	case refused:
		return f.code
	case busy:
		return "service.rate_limited"
	case notSent:
		return "no connection"
	case noAnswer:
		return "no answer in time"
	default:
		if f.gotNoAnswer() {
			return "platform error " + strconv.Itoa(f.status)
		}
		return "what answered is not the vault"
	}
}

// final is the error a load ends with after its last failure.
func (f *failure) final() *Error {
	switch {
	case f.kind == refused:
		text := f.text
		if text == "" {
			text = "the vault refused the request"
		}
		return &Error{Code: f.code, Status: f.status, RequestID: f.requestID, text: text}
	case f.kind == busy:
		return &Error{Code: "service.rate_limited", Status: f.status,
			text: "the vault is serving as many requests as it can"}
	case f.gotNoAnswer():
		return &Error{Code: "client.timeout", Status: f.status,
			text: "no answer of the vault after the last attempt: " + f.name()}
	default:
		return &Error{Code: "service.unreachable", Status: f.status,
			text: "what answered is not the vault: HTTP " + strconv.Itoa(f.status)}
	}
}

func hasMediaType(resp *http.Response, want string) bool {
	got, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && got == want
}

// isApp reports whether name can be an app of the vault: lower-case letters,
// digits and underscores, starting with a letter.
func isApp(name string) bool {
	if name == "" || len(name) > 64 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, r := range name {
		switch {
		case 'a' <= r && r <= 'z', '0' <= r && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// isCode reports whether s has the shape of a stable code: two or more
// dot-separated runs of lower-case letters and underscores.
func isCode(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(s) > 64 {
		return false
	}
	for _, part := range parts {
		if !isLabel(strings.ReplaceAll(part, "_", "a"), false) {
			return false
		}
	}
	return true
}

// shortText keeps a text of the vault to one line of at most 512 characters.
func shortText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 512 {
		return string(r[:512])
	}
	return s
}

// retryAfter reads a Retry-After of whole seconds, capped at an hour.
func retryAfter(raw string) time.Duration {
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(min(seconds, 3600)) * time.Second
}

// halfToWhole draws a wait between the half and the whole of d.
func halfToWhole(d time.Duration) time.Duration {
	half := d / 2
	return half + rand.N(half+1)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
