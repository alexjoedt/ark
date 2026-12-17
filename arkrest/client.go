package arkrest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexjoedt/ark"
)

// Compile-time check that *Backend satisfies ark.Backend.
var (
	_ ark.Backend   = (*Backend)(nil)
	_ ark.Leftovers = (*Backend)(nil)
)

// ErrRefused is the error of every method when the server answers 401 or 403:
// it does not take the token or the client certificate, or does not allow the
// request. The status is in the text. A proxy in front of the handler counts
// like the handler itself. When the handler took the token and refuses the
// operation, the error wraps [fs.ErrPermission] too.
var ErrRefused = errors.New("arkrest: access refused")

// Config describes how to reach a [Handler].
type Config struct {
	// BaseURL is the http or https URL the handler is mounted at, without the
	// /v1 of its routes. It takes a path and one trailing slash, but no user,
	// password, query or fragment.
	BaseURL string
	// Client sends the requests, for a client certificate or a proxy of the
	// caller's choice. The backend works on a copy that follows no redirect,
	// so a CheckRedirect has no effect; everything else is the caller's, such
	// as a Timeout, which a Sync may exceed. It ends one request, which then
	// counts as failed and is sent again. A core with a high concurrency
	// needs a transport with as many idle connections per host. Nil takes a
	// client of the backend's own.
	Client *http.Client
	// Token goes with every request as a bearer token. Over plain HTTP anyone
	// on the way can read it. Empty sends none.
	Token string
}

// Backend implements [ark.Backend] with requests to a [Handler]. All methods
// are safe for concurrent use.
//
// A request that meets a broken connection, an answer that was cut off, a 429
// or a 5xx other than 501 is sent again, up to ten times in all with about 75
// seconds of waiting, so that a server can restart meanwhile. Until the server
// has answered once it is five times and about 8 seconds, so that a wrong
// address fails soon. A change is not sent again after the host slept for more
// than a few minutes, since others may have taken over a lock it was made
// under. The context of the call ends the waiting.
//
// A server that loses its power can lose objects it has acknowledged. Sync
// therefore looks at those stored since the last one when the client had to
// connect anew meanwhile, and fails if one is not as it was left. Every later
// Sync of the same Backend fails as well, since it cannot tell whose objects
// they were, until the Backend deletes the last lock it stored: every operation
// that could rely on them is over then. The same holds once a Sync of any client
// failed on the server after a change of this one, since the storage may report
// a lost write to one Sync only. The server forgets such a failure when it
// restarts: a Backend that changed nothing in between does not learn of it.
type Backend struct {
	client *http.Client
	// own is the transport New made, nil when the client is the caller's.
	own   *http.Transport
	host  string
	base  string
	token string
	// firstWait is the pause before the second attempt; each later one doubles.
	firstWait time.Duration
	// answered is set by the first answer with the mark of the handler.
	answered atomic.Bool
	// wall is the wall clock, which goes on while the host is suspended.
	wall func() time.Time

	// restarts counts what a restart of the server shows by: new connections
	// and temporary failures. It may count too much.
	restarts atomic.Int64
	mu       sync.Mutex // guards unsynced and locks
	// unsynced holds the changes the server acknowledged since the last Sync.
	unsynced map[ark.Handle]change
	// locks names the locks this Backend stored and did not delete yet.
	locks map[string]struct{}
}

// change is what an acknowledged Put or Delete left behind.
type change struct {
	size     int64  // of the object, or -1 when it was deleted
	restarts int64  // counted before the request was sent
	failed   string // the failed Syncs the server had counted before the change
}

// New returns a Backend for the handler at cfg.BaseURL. It sends no request,
// so a wrong URL or token shows up at the first call.
func New(cfg Config) (*Backend, error) {
	u, err := url.Parse(cfg.BaseURL)
	// The errors name no part of the URL, which may hold a password.
	switch {
	case err != nil:
		return nil, errors.New("arkrest: BaseURL is not a valid URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("arkrest: BaseURL does not start with http:// or https://")
	case u.Hostname() == "":
		return nil, errors.New("arkrest: BaseURL has no host")
	case u.User != nil:
		return nil, errors.New("arkrest: BaseURL takes no user or password")
	case strings.ContainsAny(cfg.BaseURL, "?#"):
		return nil, errors.New("arkrest: BaseURL takes no query and no fragment")
	}
	if strings.ContainsFunc(cfg.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errors.New("arkrest: Token holds a space, a line break or another character a header cannot carry")
	}

	b := &Backend{
		client:    &http.Client{},
		host:      u.Host,
		firstWait: 500 * time.Millisecond,
		wall:      func() time.Time { return time.Now().Round(0) },
		unsynced:  map[ark.Handle]change{},
		locks:     map[string]struct{}{},
		// URL.String escapes the zone of an IPv6 address again.
		base:  (&url.URL{Scheme: u.Scheme, Host: u.Host}).String() + strings.TrimSuffix(u.EscapedPath(), "/"),
		token: cfg.Token,
	}
	if cfg.Client != nil {
		*b.client = *cfg.Client
	} else {
		b.own = newTransport()
		b.client.Transport = b.own
	}
	// Go would repeat a redirected PUT as a GET and take its 200 for the answer.
	b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	next := b.client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	b.client.Transport = checkLocation{next}
	return b, nil
}

var errInvalidTarget = errors.New("redirect to an invalid address, which is not followed")

// checkLocation fails a redirect whose target is no valid URL. net/http parses
// the target before it asks CheckRedirect, and its error quotes all of it,
// which may hold a password or a session.
type checkLocation struct{ next http.RoundTripper }

func (c checkLocation) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil || resp.StatusCode/100 != 3 {
		return resp, err
	}
	if _, err := req.URL.Parse(resp.Header.Get("Location")); err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("answer %d %s is a %w",
			resp.StatusCode, http.StatusText(resp.StatusCode), errInvalidTarget)
	}
	return resp, nil
}

// newTransport returns the transport for a caller without one. It has no
// response timeout, since a Sync may stay silent for minutes. The keep-alive
// probes find a peer that vanished while nothing is in flight; dialControl
// bounds the wait for one that no longer acknowledges what was sent, where the
// system can. A dialer of its own leaves HTTP/2 off: each request then has its
// connection, and a broken one fails only one.
func newTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout: 30 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: 15 * time.Second, Interval: 15 * time.Second, Count: 3,
		},
		Control: dialControl,
	}
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		// The core runs WithConcurrency+2 operations at once, and several calls
		// add up. No more connections idle than were in use at one time.
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
	}
}

// request is one call of the protocol.
type request struct {
	op     string // names the call in errors
	method string
	path   string // escaped, below the base URL
	rng    string
	key    string // the same for every attempt of a Sync
	body   []byte
	status int   // the one status that means success
	limit  int64 // the most bytes the body of the answer may have
	// complete returns an error for an answer that was cut off although the
	// connection did not show it. Nil takes every answer.
	complete func(answer) error
}

// changes reports whether r may store or remove an object.
func (r request) changes() bool { return r.method == http.MethodPut || r.method == http.MethodDelete }

// answer is a successful answer, read to its end. size is its Content-Length,
// or -1, and failed the count of failed Syncs.
type answer struct {
	body   []byte
	size   int64
	failed string
}

// objectRequest returns the request for the object h, or an error for a done
// ctx and for a name that is none.
func objectRequest(ctx context.Context, op, method string, h ark.Handle, status int) (request, error) {
	if err := ctx.Err(); err != nil {
		return request{}, fmt.Errorf("arkrest: %s: %w", op, err)
	}
	if err := ark.CheckName(h.Name); err != nil {
		return request{}, fmt.Errorf("arkrest: %s: %w", op, err)
	}
	return request{
		op:     op + " " + h.Type.String() + "/" + h.Name,
		method: method,
		path:   pathObjects + h.Type.String() + "/" + url.PathEscape(h.Name),
		status: status,
	}, nil
}

const (
	maxAttempts = 10
	// firstAttempts is the most attempts for a server that never answered.
	firstAttempts = 5
	// firstTime ends the attempts for such a server as well: those that fail
	// at once need 8 seconds, but an address that drops packets takes the whole
	// dial timeout each time.
	firstTime = 10 * time.Second
	maxWait   = 15 * time.Second
	// maxSleep is how long the host may have been suspended for a change to be
	// sent again. The core gives its lock up 7.5 minutes before others take it
	// for stale, but notices a suspend only at the next tick of its watch.
	maxSleep = 5 * time.Minute
)

// temporaryError marks a failure of one attempt that the next one may not meet.
type temporaryError struct{ error }

func (e temporaryError) Unwrap() error { return e.error }

// do sends r and reads the answer to its end, again after a temporary failure.
func (b *Backend) do(ctx context.Context, r request) (answer, error) {
	start, wall := time.Now(), b.wall()
	for attempt := 1; ; attempt++ {
		a, err := b.send(ctx, r)
		if err == nil {
			return a, nil
		}
		if _, ok := errors.AsType[temporaryError](err); ok {
			b.restarts.Add(1)
			if b.mayRepeat(attempt, time.Since(start)) && b.pause(ctx, attempt) {
				// The monotonic clock and the timer of the pause stop in a suspend.
				slept := b.wall().Sub(wall) - time.Since(start)
				if !r.changes() || slept < maxSleep {
					continue
				}
				err = fmt.Errorf("%w, not sent again since the host slept for %v", err, slept.Round(time.Second))
			}
		}
		if attempt > 1 {
			err = fmt.Errorf("%w (attempt %d)", err, attempt)
		}
		// net/http may report the cause of a cancelled context in place of its error.
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		return answer{}, b.wrap(r, err)
	}
}

// mayRepeat reports whether another attempt may follow the given failed one,
// with took since the start of the first.
func (b *Backend) mayRepeat(attempt int, took time.Duration) bool {
	if b.answered.Load() {
		return attempt < maxAttempts
	}
	return attempt < firstAttempts && took < firstTime
}

// pause waits after the given failed attempt and reports false once ctx is
// done. Up to a tenth is taken off at random, so that clients that lost the
// same server do not all return at the same moment.
func (b *Backend) pause(ctx context.Context, attempt int) bool {
	wait := min(b.firstWait<<(attempt-1), maxWait)
	wait -= mrand.N(wait/10 + 1) //nolint:gosec // no secret
	select {
	case <-ctx.Done():
	case <-time.After(wait):
	}
	return ctx.Err() == nil
}

func (b *Backend) wrap(r request, err error) error {
	return fmt.Errorf("arkrest: %s at %s: %w", r.op, b.host, err)
}

// send is one attempt of r.
func (b *Backend) send(ctx context.Context, r request) (answer, error) {
	if r.changes() {
		var cancel context.CancelFunc
		ctx, cancel = outlive(ctx)
		defer cancel()
	}
	// net/http repeats a read on its own, so a failure alone does not show every
	// restart.
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) {
		if !c.Reused {
			b.restarts.Add(1)
		}
	}})
	//nolint:gosec // the host is the caller's BaseURL, the path is escaped
	req, err := http.NewRequestWithContext(ctx, r.method, b.base+r.path, bytes.NewReader(r.body))
	if err != nil {
		return answer{}, err
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	if r.rng != "" {
		req.Header.Set("Range", r.rng)
	}
	// A compressed answer would lose the Content-Length that shows a cut.
	req.Header.Set("Accept-Encoding", "identity")
	// The key also lets net/http send a Sync again when it met a pooled
	// connection the server had just closed. A PUT or DELETE has none, so that
	// only do repeats it, which knows whether the host slept.
	if r.key != "" {
		req.Header.Set(headerKey, r.key)
	}

	resp, err := b.client.Do(req) //nolint:gosec // as above
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err // the operation and the host are named by wrap
		}
		if errors.Is(err, errInvalidTarget) {
			return answer{}, err
		}
		return answer{}, temporaryError{cut(err)}
	}
	defer resp.Body.Close()
	if resp.Header.Get(headerVersion) == protocol {
		b.answered.Store(true)
	}

	if err := check(resp, r.status); err != nil {
		// A short rest is read, so that the connection can be used again.
		_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
		if s := resp.StatusCode; s == http.StatusTooManyRequests || s >= 500 && s != http.StatusNotImplemented {
			err = temporaryError{err}
		}
		return answer{}, err
	}
	if r.method == http.MethodHead {
		return answer{size: resp.ContentLength}, nil
	}
	if resp.ContentLength > r.limit {
		return answer{}, fmt.Errorf("the answer has %d bytes, at most %d are read", resp.ContentLength, r.limit)
	}
	var body bytes.Buffer
	body.Grow(int(min(max(resp.ContentLength, 0), maxGrow)) + bytes.MinRead)
	if _, err := body.ReadFrom(io.LimitReader(resp.Body, r.limit+1)); err != nil {
		return answer{}, temporaryError{cut(fmt.Errorf("the answer broke off after %d bytes: %w", body.Len(), err))}
	}
	if int64(body.Len()) > r.limit {
		return answer{}, fmt.Errorf("the answer has more than the %d bytes that are read", r.limit)
	}
	a := answer{body: body.Bytes(), size: resp.ContentLength, failed: resp.Header.Get(headerFailed)}
	if r.complete != nil {
		if err := r.complete(a); errors.Is(err, errPermanent) {
			return answer{}, err
		} else if err != nil {
			return answer{}, temporaryError{err}
		}
	}
	return a, nil
}

// cancelGrace is how long a Put or Delete waits for its answer once its
// context is done.
const cancelGrace = 10 * time.Second

// outlive returns a context that ends cancelGrace after ctx. The server may
// finish a request that was cut off, so a Put that returned at once could still
// store its object after a later Delete of it, a released lock for one.
func outlive(ctx context.Context) (context.Context, context.CancelFunc) {
	long, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(cancelGrace):
			cancel(context.Cause(ctx))
		case <-long.Done():
		}
	})
	return long, func() {
		stop()
		cancel(nil)
	}
}

// maxGrow bounds the memory taken on the word of a Content-Length alone.
const maxGrow = 64 << 20

const (
	// maxKeyListing bounds the listing of the key files, which the core reads
	// before it knows the repository. It takes at most 1000 of them.
	maxKeyListing = 1 << 20
	// unlimited leaves room for the byte that shows an answer past its limit.
	unlimited = math.MaxInt64 - 1
)

// maxObject returns the most bytes Get takes for an object of type t. The
// values lie well above the maxima of docs/format.md: the core judges an object
// that is past its own, and this only keeps a server from filling the memory.
func maxObject(t ark.HandleType) int64 {
	switch t {
	case ark.ConfigFile, ark.KeyFile, ark.LockFile:
		return 1 << 20
	case ark.SnapshotFile:
		return 8 << 20
	case ark.DataIndexFile, ark.TreeIndexFile:
		return 128 << 20
	case ark.BlobFile, ark.TreeFile, ark.DataPackFile, ark.TreePackFile, ark.LostPackFile:
		// The core never reads these whole.
	}
	return unlimited
}

// cut takes [io.EOF] and [io.ErrUnexpectedEOF] out of the chain of a transport
// error: the first reads as the end of an object, and the second from GetRange
// as a range past it, which is damage to the repository.
func cut(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New(err.Error())
	}
	return err
}

// errPermanent is a failure of the served backend that a repeat would meet
// again.
var errPermanent = errors.New(failPermanent.text)

// check returns an error unless the handler answered with the status want. An
// answer without the mark of the handler comes from something else and says
// nothing about an object, whatever its status. A refusal and a redirect count
// without the mark, since a proxy in front of the handler may send them.
func check(resp *http.Response, want int) error {
	status := fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	marked := resp.Header.Get(headerVersion) == protocol
	code := resp.Header.Get(headerError)
	if marked && resp.StatusCode == failRefused.status && code == failRefused.code {
		return fmt.Errorf("%w: %s, %s: %w", ErrRefused, status, failRefused.text, fs.ErrPermission)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: %s", ErrRefused, status)
	}
	if to, err := resp.Location(); err == nil && resp.StatusCode/100 == 3 {
		// Scheme and host only: the rest may hold a password or a session.
		return fmt.Errorf("answer %s is a redirect to %s://%s, which is not followed", status, to.Scheme, to.Host)
	}
	if !marked {
		return fmt.Errorf("answer %s has no %s header and is not from an arkrest handler", status, headerVersion)
	}
	if resp.StatusCode == want && code == "" {
		return nil
	}
	if resp.StatusCode == failPermanent.status && code == failPermanent.code {
		return errPermanent
	}
	for f, err := range map[failure]error{
		failNotFound:    ark.ErrObjectNotFound,
		failInvalidName: ark.ErrInvalidName,
		failShortObject: io.ErrUnexpectedEOF,
		failUnsupported: errors.ErrUnsupported,
	} {
		if resp.StatusCode == f.status && code == f.code {
			return fmt.Errorf("%s: %w", f.text, err)
		}
	}
	return fmt.Errorf("the server answered %s, code %q", status, code)
}

// Put reads r to its end and stores it with one request that carries the
// length. The object is held in memory until the server has stored it. Once ctx
// is done, Put waits up to 10 seconds for the answer, so that the server does
// not store the object after Put has returned; Delete does the same.
func (b *Backend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	req, err := objectRequest(ctx, "put", http.MethodPut, h, http.StatusNoContent)
	if err != nil {
		return err
	}
	if req.body, err = io.ReadAll(r); err != nil {
		return fmt.Errorf("arkrest: %s: read source: %w", req.op, err)
	}
	return b.change(ctx, h, req, int64(len(req.body)))
}

// change sends the Put or Delete req of h, which leaves an object of the given
// size, or none for -1, and remembers it for the next Sync. A lock and a
// deleted pack are left out: no Sync need follow them, and neither harms when
// it is lost. The Delete of the last own lock ends the last operation, whether
// it succeeds or not, and what that left without a Sync is forgotten: others may
// change it from then on.
func (b *Backend) change(ctx context.Context, h ark.Handle, req request, size int64) error {
	b.mu.Lock()
	delete(b.unsynced, h)
	if h.Type == ark.LockFile {
		if _, own := b.locks[h.Name]; size >= 0 {
			b.locks[h.Name] = struct{}{}
		} else if own {
			delete(b.locks, h.Name)
			if len(b.locks) == 0 {
				clear(b.unsynced)
			}
		}
	}
	b.mu.Unlock()
	c := change{size: size, restarts: b.restarts.Load()}
	a, err := b.do(ctx, req)
	if err != nil {
		return err
	}
	c.failed = a.failed
	if h.Type == ark.LockFile || size < 0 && (h.Type == ark.DataPackFile || h.Type == ark.TreePackFile) {
		return nil
	}
	b.mu.Lock()
	b.unsynced[h] = c
	b.mu.Unlock()
	return nil
}

// Get reads the whole object into memory before it returns, so a broken
// connection fails here and not at a read. It refuses a config, key or lock
// object of more than 1 MiB, a snapshot of more than 8 MiB and an index of more
// than 128 MiB, each more than a valid repository holds.
func (b *Backend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	req, err := objectRequest(ctx, "get", http.MethodGet, h, http.StatusOK)
	if err != nil {
		return nil, err
	}
	req.limit = maxObject(h.Type)
	a, err := b.do(ctx, req)
	if err != nil {
		return nil, err
	}
	if int64(len(a.body)) != a.size {
		return nil, b.wrap(req, fmt.Errorf("got %d bytes with a Content-Length of %d", len(a.body), a.size))
	}
	return io.NopCloser(bytes.NewReader(a.body)), nil
}

// GetRange reads length bytes at offset with one request.
func (b *Backend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	req, err := objectRequest(ctx, "get range", http.MethodGet, h, http.StatusPartialContent)
	if err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("arkrest: %s: invalid range offset %d length %d", req.op, offset, length)
	}
	if length == 0 || offset > math.MaxInt64-length {
		// No Range header can ask for these; the size settles them.
		info, err := b.Stat(ctx, h)
		if err != nil {
			return nil, err
		}
		if offset > info.Size || length > info.Size-offset {
			return nil, b.wrap(req, fmt.Errorf("offset %d length %d past size %d: %w",
				offset, length, info.Size, io.ErrUnexpectedEOF))
		}
		return []byte{}, nil
	}
	req.limit = length
	req.rng = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	req.complete = func(a answer) error {
		if int64(len(a.body)) != length {
			return fmt.Errorf("got %d bytes for a range of %d", len(a.body), length)
		}
		return nil
	}
	a, err := b.do(ctx, req)
	return a.body, err
}

// Exists reports whether an object is stored under h.
func (b *Backend) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	_, err := b.Stat(ctx, h)
	if errors.Is(err, ark.ErrObjectNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Delete removes the object under h.
func (b *Backend) Delete(ctx context.Context, h ark.Handle) error {
	req, err := objectRequest(ctx, "delete", http.MethodDelete, h, http.StatusNoContent)
	if err != nil {
		return err
	}
	return b.change(ctx, h, req, -1)
}

// Sync returns once Sync of the served backend has returned. When the client
// had to connect anew since the last Sync, it then checks the size of each
// object stored since and that each one deleted is gone.
func (b *Backend) Sync(ctx context.Context) error {
	b.mu.Lock()
	unsynced := maps.Clone(b.unsynced)
	b.mu.Unlock()
	req := request{
		op: "sync", method: http.MethodPost, path: pathSync, status: http.StatusNoContent, key: rand.Text(),
	}
	a, err := b.do(ctx, req)
	if err != nil {
		return err
	}
	for h, c := range unsynced {
		if c.failed != a.failed {
			return b.wrap(req, fmt.Errorf("a Sync failed on the server since %s/%s was changed and may have lost it, "+
				"start the operation over", h.Type, h.Name))
		}
	}
	restarts := b.restarts.Load()
	for h, c := range unsynced {
		if c.restarts != restarts {
			if err := b.verify(ctx, req, h, c); err != nil {
				return err
			}
		}
		b.mu.Lock()
		if b.unsynced[h] == c {
			delete(b.unsynced, h)
		}
		b.mu.Unlock()
	}
	return nil
}

// verify returns an error when the object under h is not as c left it. A crash
// of the server may have taken c back although the server acknowledged it, and
// the Sync of the new process knows nothing of that.
func (b *Backend) verify(ctx context.Context, sync request, h ark.Handle, c change) error {
	size := int64(-1)
	info, err := b.Stat(ctx, h)
	switch {
	case err == nil:
		size = info.Size
	case !errors.Is(err, ark.ErrObjectNotFound):
		return err
	}
	b.mu.Lock()
	now, ok := b.unsynced[h] // none or another when a later change is under way
	b.mu.Unlock()
	if size == c.size || !ok || now != c {
		return nil
	}
	return b.wrap(sync, fmt.Errorf("the server lost an acknowledged change of %s/%s, start the operation over",
		h.Type, h.Name))
}

// List reads the whole listing before it calls fn for the first time, so fn
// never sees a part of one that was cut. It passes over a name ark.CheckName
// refuses.
func (b *Backend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	req := request{
		op: "list " + t.String(), method: http.MethodGet, path: pathObjects + t.String(), status: http.StatusOK,
		limit: unlimited,
	}
	if t == ark.KeyFile {
		req.limit = maxKeyListing
	}
	entries, err := b.listing(ctx, req)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if ark.CheckName(e.Name) != nil {
			continue
		}
		if err := fn(ark.BlobInfo(e)); err != nil {
			return err
		}
	}
	return nil
}

// RemoveTemp asks the served backend to delete its temporary files. A server
// whose backend has none has nothing to remove, and it is no error.
func (b *Backend) RemoveTemp(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arkrest: remove temp: %w", err)
	}
	req := request{
		op: "remove temp", method: http.MethodDelete, path: pathTemp, status: http.StatusOK, limit: 1 << 20,
	}
	req.complete = func(a answer) error {
		if _, err := parseListing(a.body); errors.Is(err, errPermanent) {
			return err
		} else if err != nil {
			return errors.New("the answer has no end line, the log of the server may say why")
		}
		return nil
	}
	_, err := b.do(ctx, req)
	if errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}

// asidePath matches <namespace>/.ark-old-<name>, with a shard dir in between or
// not, for a name ark.CheckName accepts. Check prints the path inside a shell
// command, so it takes no character that means something to a shell or a
// terminal.
var asidePath = regexp.MustCompile(`^[a-z]+/([A-Za-z0-9_-][A-Za-z0-9._-]/)?\.ark-old-[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// ListAside reads the whole list of the aside files of the served backend
// before it calls fn for the first time, so fn never sees a part of one that
// was cut. A server whose backend has none lists none. A path that is not that
// of an aside file never reaches fn and gives an error behind the last one.
func (b *Backend) ListAside(ctx context.Context, fn func(path string) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arkrest: list aside: %w", err)
	}
	req := request{
		op: "list aside", method: http.MethodGet, path: pathAside, status: http.StatusOK, limit: unlimited,
	}
	entries, err := b.listing(ctx, req)
	if errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return err
	}
	refused := 0
	for _, e := range entries {
		if !asidePath.MatchString(e.Name) {
			refused++
			continue
		}
		if err := fn(e.Name); err != nil {
			return err
		}
	}
	if refused > 0 {
		return b.wrap(req, fmt.Errorf("%d of %d paths are not those of aside files", refused, len(entries)))
	}
	return nil
}

// Empty reports whether the served backend holds nothing. A server whose
// backend cannot tell answers with an error that wraps [errors.ErrUnsupported].
func (b *Backend) Empty(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("arkrest: empty: %w", err)
	}
	req := request{op: "empty", method: http.MethodGet, path: pathEmpty, status: http.StatusOK, limit: 1 << 10}
	a, err := b.do(ctx, req)
	if err != nil {
		return false, err
	}
	var got emptyAnswer
	if err := json.Unmarshal(a.body, &got); err != nil || got.Empty == nil {
		return false, b.wrap(req, errors.New("the answer does not say whether the repository is empty"))
	}
	return *got.Empty, nil
}

// listing sends r and returns the lines of the answer.
func (b *Backend) listing(ctx context.Context, r request) ([]entry, error) {
	var entries []entry
	r.complete = func(a answer) (err error) {
		entries, err = parseListing(a.body)
		return err
	}
	_, err := b.do(ctx, r)
	return entries, err
}

// parseListing returns the lines of a listing, or an error when its end line
// is missing or it ends with an error line.
func parseListing(body []byte) ([]entry, error) {
	var infos []entry
	for dec := json.NewDecoder(bytes.NewReader(body)); ; {
		var line struct {
			entry

			End   bool   `json:"end"`
			Error string `json:"error"`
		}
		if err := dec.Decode(&line); err != nil {
			return nil, cut(fmt.Errorf("the listing broke off after %d objects: %w", len(infos), err))
		}
		switch line.Error {
		case "":
		case failPermanent.code:
			return nil, errPermanent
		default:
			return nil, fmt.Errorf("the listing failed on the server after %d objects, code %q", len(infos), line.Error)
		}
		if line.End {
			return infos, nil
		}
		infos = append(infos, line.entry)
	}
}

// Stat returns the name and size of the object under h.
func (b *Backend) Stat(ctx context.Context, h ark.Handle) (ark.BlobInfo, error) {
	req, err := objectRequest(ctx, "stat", http.MethodHead, h, http.StatusOK)
	if err != nil {
		return ark.BlobInfo{}, err
	}
	a, err := b.do(ctx, req)
	if err != nil {
		return ark.BlobInfo{}, err
	}
	if a.size < 0 {
		return ark.BlobInfo{}, b.wrap(req, errors.New("the answer has no Content-Length"))
	}
	return ark.BlobInfo{Name: h.Name, Size: a.size}, nil
}

// Close frees the connections of the backend's own client and leaves one given
// in [Config] alone. It is safe to call more than once; calls after Close open
// new connections.
func (b *Backend) Close() error {
	if b.own != nil {
		b.own.CloseIdleConnections()
	}
	return nil
}
