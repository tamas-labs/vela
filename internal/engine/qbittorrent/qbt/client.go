package qbt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// defaultTimeout bounds one HTTP request, the reading of its reply
	// included.
	defaultTimeout = 10 * time.Second
	// maxJSONReply bounds a JSON reply. The torrent list of a few thousand
	// torrents is well under it.
	maxJSONReply = 8 << 20
	// maxTorrentFile bounds the .torrent file of torrents/export: the
	// largest file vela-dev reads.
	maxTorrentFile = 16 << 20
	// maxTextReply bounds a reply of plain text: a version, "Ok.", an error
	// message.
	maxTextReply = 4 << 10
	// maxErrorMessage is how much of an error reply goes in a StatusError.
	maxErrorMessage = 200
	// firstLoginWait is how long the client waits after a failed login
	// before it tries again; each further failure doubles it, up to
	// maxLoginWait. qBittorrent bans an address after a few failures
	// (five by default), for an hour by default.
	firstLoginWait = time.Minute
	maxLoginWait   = 30 * time.Minute
)

// Errors of the client, possibly wrapped; test them with errors.Is.
var (
	// ErrLoginFailed means qBittorrent refused the user name or the password.
	ErrLoginFailed = errors.New("qbittorrent refused the login: wrong user name or password")
	// ErrBanned means qBittorrent refuses every login from this address,
	// after too many failed ones.
	ErrBanned = errors.New("qbittorrent refused the login: the address is banned after too many failed logins")
	// ErrUnreachable means no answer came: qBittorrent does not run, or
	// does not answer in time.
	ErrUnreachable = errors.New("qbittorrent cannot be reached")
	// ErrUnsupportedVersion means the WebAPI is older than MinWebAPIVersion.
	ErrUnsupportedVersion = errors.New("unsupported qbittorrent version")
	// ErrReplyTooLarge means a reply was longer than the client reads.
	ErrReplyTooLarge = errors.New("qbittorrent reply too large")
	// ErrNotFound means qBittorrent has no torrent with the given hash
	// (HTTP 404).
	ErrNotFound = errors.New("torrent not found in qbittorrent")
	// ErrNotAdded means torrents/add added no torrent: it is already there,
	// or qBittorrent could not add it (HTTP 409, or "Fails." before
	// qBittorrent 5.2).
	ErrNotAdded = errors.New("qbittorrent added no torrent")
	// ErrInvalidTorrent means qBittorrent found the .torrent file invalid
	// (HTTP 415).
	ErrInvalidTorrent = errors.New("qbittorrent found the torrent file invalid")
)

// StatusError is a reply with an unexpected HTTP status. It matches
// ErrNotFound for 404, ErrNotAdded for 409 and ErrInvalidTorrent for 415.
type StatusError struct {
	// Method is the API method, e.g. torrents/add.
	Method string
	// Code is the HTTP status code.
	Code int
	// Message is the start of the reply's text, if any.
	Message string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("qbittorrent %s: HTTP %d", e.Method, e.Code)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// Is lets errors.Is match the sentinel errors of the status codes.
func (e *StatusError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Code == http.StatusNotFound
	case ErrNotAdded:
		return e.Code == http.StatusConflict
	case ErrInvalidTorrent:
		return e.Code == http.StatusUnsupportedMediaType
	}
	return false
}

// Options configures a Client.
type Options struct {
	// URL is the address of the WebUI, e.g. http://127.0.0.1:8081.
	URL string
	// Username and Password are the login of the WebUI.
	Username string
	Password string
	// Timeout bounds one request, the reading of its reply included. Zero
	// or less means 10 seconds.
	Timeout time.Duration
	// Logger receives the client's events. Nil discards them.
	Logger *slog.Logger
}

// LogValue logs the options with the password redacted: it tells only
// whether one is set.
func (o Options) LogValue() slog.Value {
	password := "unset"
	if o.Password != "" {
		password = "set"
	}
	return slog.GroupValue(
		slog.String("URL", o.URL),
		slog.String("Username", o.Username),
		slog.String("Password", password),
		slog.Duration("Timeout", o.Timeout),
	)
}

// Client is a client of the qBittorrent WebUI API. It is safe for concurrent
// use.
type Client struct {
	base     *url.URL // ends in /api/v2/
	username string
	password string
	http     *http.Client
	logger   *slog.Logger

	// Limits of the replies; the tests lower them.
	maxJSON, maxTorrent int64

	// mu guards the fields below. A login holds it, so the calls that find
	// the session expired at the same time log in once.
	mu sync.Mutex
	// loggedIn tells whether the client has a session. session counts the
	// successful logins: a call that gets 403 logs in again only if no
	// other call has done so since its request.
	loggedIn bool
	session  uint64
	// failures counts the failed logins since the last successful one;
	// until retryAt the client does not try again and returns loginErr.
	failures  int
	retryAt   time.Time
	loginErr  error
	loginWait time.Duration // the first wait after a failure
	now       func() time.Time
}

// New returns a client. It does not connect: the first call logs in. See
// Connect.
func New(opts Options) (*Client, error) {
	base, err := url.Parse(opts.URL)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent URL %q: %w", opts.URL, err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("qbittorrent URL %q is invalid, want http://host:port", opts.URL)
	}
	if base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("qbittorrent URL %q is invalid: no user, query or fragment allowed", base.Redacted())
	}
	base = base.JoinPath("api", "v2")
	base.Path += "/"

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("cookie jar: %w", err)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // the WebUI is on this machine
	transport.MaxIdleConnsPerHost = 2
	return &Client{
		base:     base,
		username: opts.Username,
		password: opts.Password,
		http: &http.Client{
			Transport: transport,
			Jar:       jar,
			Timeout:   timeout,
			// The API does not redirect; following one could send the
			// session cookie elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		logger:     logger,
		maxJSON:    maxJSONReply,
		maxTorrent: maxTorrentFile,
		loginWait:  firstLoginWait,
		now:        time.Now,
	}, nil
}

// request is one call of the API.
type request struct {
	// method is the API method under /api/v2/, e.g. torrents/info.
	method string
	// form is the body, URL-encoded, unless multipart is set.
	form url.Values
	// multipart writes the body as multipart/form-data instead.
	multipart func(*multipart.Writer) error
}

// call sends req, logged in, and returns the reply of any status but an
// expired session: on 401 or 403 it logs in again, once, and repeats the
// request. The caller closes the body.
func (c *Client) call(ctx context.Context, req request) (*http.Response, error) {
	session, err := c.ensureLogin(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, req)
	if err != nil {
		return nil, err
	}
	if !expired(resp.StatusCode) {
		return resp, nil
	}
	closeBody(resp)
	c.logger.Debug("qbittorrent session expired, logging in again", "method", req.method)
	if err := c.relogin(ctx, session); err != nil {
		return nil, err
	}
	return c.send(ctx, req)
}

// expired reports whether a status means the session is missing or has
// expired: qBittorrent answers 403, some versions 401.
func expired(code int) bool {
	return code == http.StatusForbidden || code == http.StatusUnauthorized
}

// send sends req once.
func (c *Client) send(ctx context.Context, req request) (*http.Response, error) {
	var body bytes.Buffer
	contentType := "application/x-www-form-urlencoded"
	if req.multipart != nil {
		w := multipart.NewWriter(&body)
		if err := req.multipart(w); err != nil {
			return nil, fmt.Errorf("qbittorrent %s: %w", req.method, err)
		}
		if err := w.Close(); err != nil {
			return nil, fmt.Errorf("qbittorrent %s: %w", req.method, err)
		}
		contentType = w.FormDataContentType()
	} else {
		body.WriteString(req.form.Encode())
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base.JoinPath(req.method).String(), &body)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent %s: %w", req.method, err)
	}
	httpReq.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		// The error names the URL, which holds no secret: the login sends
		// the password in the body.
		if ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", ErrUnreachable, err)
		}
		return nil, fmt.Errorf("qbittorrent %s: %w", req.method, err)
	}
	return resp, nil
}

// ensureLogin logs in unless the client is logged in, and returns the
// session.
func (c *Client) ensureLogin(ctx context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loggedIn {
		return c.session, nil
	}
	if err := c.loginLocked(ctx); err != nil {
		return 0, err
	}
	return c.session, nil
}

// relogin logs in again after a call of session found it expired, unless
// another call has logged in since.
func (c *Client) relogin(ctx context.Context, session uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loggedIn && c.session != session {
		return nil
	}
	c.loggedIn = false
	return c.loginLocked(ctx)
}

// loginLocked logs in, with mu held. After a failed login it does not try
// again until retryAt.
func (c *Client) loginLocked(ctx context.Context) error {
	if now := c.now(); now.Before(c.retryAt) {
		return fmt.Errorf("%w (not trying again for %s)", c.loginErr, c.retryAt.Sub(now).Round(time.Second))
	}
	err := c.login(ctx)
	if errors.Is(err, ErrLoginFailed) || errors.Is(err, ErrBanned) {
		// Only a refused login counts: a qBittorrent that is down is no
		// reason to wait.
		wait := c.loginWait << min(c.failures, 10)
		c.failures++
		c.retryAt = c.now().Add(min(wait, maxLoginWait))
		c.loginErr = err
		return err
	}
	if err != nil {
		return err
	}
	c.failures, c.retryAt, c.loginErr = 0, time.Time{}, nil
	c.loggedIn = true
	c.session++
	c.logger.Debug("logged in to qbittorrent", "url", c.base.Redacted())
	return nil
}

// login sends auth/login. qBittorrent 5.2 and later answer 204 or 401, the
// earlier versions 200 with "Ok." or "Fails."; 403 means the address is
// banned.
func (c *Client) login(ctx context.Context) error {
	resp, err := c.send(ctx, request{
		method: "auth/login",
		form:   url.Values{"username": {c.username}, "password": {c.password}},
	})
	if err != nil {
		return err
	}
	defer closeBody(resp)
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusOK:
		text, err := readText(resp.Body, maxTextReply)
		if err != nil {
			return fmt.Errorf("qbittorrent auth/login: %w", err)
		}
		switch text {
		case "Ok.":
			return nil
		case "Fails.":
			return ErrLoginFailed
		}
		return fmt.Errorf("qbittorrent auth/login: unexpected reply %q", sanitize(text))
	case http.StatusUnauthorized:
		return ErrLoginFailed
	case http.StatusForbidden:
		return ErrBanned
	}
	// The reply of a login is not quoted: nothing of the request goes in an
	// error.
	return &StatusError{Method: "auth/login", Code: resp.StatusCode}
}

// Logout ends the session and closes the idle connections. The next call
// logs in again.
func (c *Client) Logout(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.http.CloseIdleConnections()
	if !c.loggedIn {
		return nil
	}
	c.loggedIn = false
	resp, err := c.send(ctx, request{method: "auth/logout"})
	if err != nil {
		return err
	}
	defer closeBody(resp)
	if resp.StatusCode/100 != 2 && !expired(resp.StatusCode) {
		return statusError("auth/logout", resp)
	}
	return nil
}

// do sends req and checks that the reply is a success. The caller closes the
// body.
func (c *Client) do(ctx context.Context, req request) (*http.Response, error) {
	resp, err := c.call(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer closeBody(resp)
		return nil, statusError(req.method, resp)
	}
	return resp, nil
}

// post sends req and discards the reply.
func (c *Client) post(ctx context.Context, req request) error {
	resp, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	closeBody(resp)
	return nil
}

// getText sends req and returns the reply as trimmed text.
func (c *Client) getText(ctx context.Context, req request) (string, error) {
	resp, err := c.do(ctx, req)
	if err != nil {
		return "", err
	}
	defer closeBody(resp)
	text, err := readText(resp.Body, maxTextReply)
	if err != nil {
		return "", fmt.Errorf("qbittorrent %s: %w", req.method, err)
	}
	return text, nil
}

// getJSON sends req and decodes the JSON reply into v.
func (c *Client) getJSON(ctx context.Context, req request, v any) error {
	resp, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	defer closeBody(resp)
	if err := decodeJSON(&limitReader{r: resp.Body, n: c.maxJSON}, v); err != nil {
		return fmt.Errorf("qbittorrent %s: %w", req.method, err)
	}
	return nil
}

// statusError builds the error of a reply with an unexpected status, with
// the start of its text.
func statusError(method string, resp *http.Response) error {
	text, _ := readText(resp.Body, maxTextReply) // the status says enough without it
	if len(text) > maxErrorMessage {
		text = text[:maxErrorMessage] + "…"
	}
	return &StatusError{Method: method, Code: resp.StatusCode, Message: sanitize(text)}
}

// readText reads at most limit bytes of text and trims it.
func readText(r io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(&limitReader{r: r, n: limit})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// sanitize keeps a reply's text on one line, for a log or an error.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// closeBody reads a little of what is left of the body, so the connection
// can be reused, and closes it.
func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTextReply)) // only to reuse the connection
	_ = resp.Body.Close()                                               // read only: a close error loses nothing
}

// limitReader reads at most n bytes of r, and fails with ErrReplyTooLarge
// if r has more.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		var one [1]byte
		k, err := l.r.Read(one[:])
		if k > 0 {
			return 0, ErrReplyTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	k, err := l.r.Read(p)
	l.n -= int64(k)
	return k, err
}
