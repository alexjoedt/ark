package arkrest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexjoedt/ark"
)

// Compile-time check that *Backend satisfies ark.Backend.
var _ ark.Backend = (*Backend)(nil)

// Config describes how to reach a [Handler].
type Config struct {
	// BaseURL is the http or https URL the handler is mounted at, without the
	// /v1 of its routes. It takes a path and one trailing slash, but no user,
	// password, query or fragment.
	BaseURL string
	// Client sends the requests, for a client certificate or a proxy of the
	// caller's choice. The backend works on a copy that follows no redirect,
	// so a CheckRedirect has no effect; everything else is the caller's, such
	// as a Timeout, which a Sync may exceed. A core with a high concurrency
	// needs a transport with as many idle connections per host. Nil takes a
	// client of the backend's own.
	Client *http.Client
	// Token goes with every request as a bearer token. Over plain HTTP anyone
	// on the way can read it. Empty sends none.
	Token string
}

// Backend implements [ark.Backend] with requests to a [Handler]. All methods
// are safe for concurrent use.
type Backend struct {
	client *http.Client
	// own is the transport New made, nil when the client is the caller's.
	own   *http.Transport
	host  string
	base  string
	token string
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
		client: &http.Client{},
		host:   u.Host,
		base:   u.Scheme + "://" + u.Host + strings.TrimSuffix(u.EscapedPath(), "/"),
		token:  cfg.Token,
	}
	if cfg.Client != nil {
		*b.client = *cfg.Client
	} else {
		b.own = newTransport()
		b.client.Transport = b.own
	}
	// Go would repeat a redirected PUT as a GET and take its 200 for the answer.
	b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return b, nil
}

// newTransport returns the transport for a caller without one. It has no
// response timeout, since a Sync may stay silent for minutes; the keep-alive
// probes find a peer that vanished. A dialer of its own leaves HTTP/2 off:
// each request then has its connection, and a broken one fails only one.
func newTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout: 30 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: 15 * time.Second, Interval: 15 * time.Second, Count: 3,
		},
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
	body   []byte
	status int // the one status that means success
}

// answer is a successful answer, read to its end. size is its Content-Length,
// or -1.
type answer struct {
	body []byte
	size int64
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

// do sends r and reads the answer to its end.
func (b *Backend) do(ctx context.Context, r request) (answer, error) {
	a, err := b.send(ctx, r)
	if err == nil {
		return a, nil
	}
	// net/http may report the cause of a cancelled context in place of its error.
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = fmt.Errorf("%w: %w", ctxErr, err)
	}
	return answer{}, b.wrap(r, err)
}

func (b *Backend) wrap(r request, err error) error {
	return fmt.Errorf("arkrest: %s at %s: %w", r.op, b.host, err)
}

func (b *Backend) send(ctx context.Context, r request) (answer, error) {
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

	resp, err := b.client.Do(req) //nolint:gosec // as above
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err // the operation and the host are named by wrap
		}
		return answer{}, cut(err)
	}
	defer resp.Body.Close()

	if err := check(resp, r.status); err != nil {
		// A short rest is read, so that the connection can be used again.
		_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
		return answer{}, err
	}
	var body bytes.Buffer
	if r.method != http.MethodHead {
		body.Grow(int(min(max(resp.ContentLength, 0), maxGrow)) + bytes.MinRead)
	}
	if _, err := body.ReadFrom(resp.Body); err != nil {
		return answer{}, cut(fmt.Errorf("the answer broke off after %d bytes: %w", body.Len(), err))
	}
	return answer{body: body.Bytes(), size: resp.ContentLength}, nil
}

// maxGrow bounds the memory taken on the word of a Content-Length alone.
const maxGrow = 64 << 20

// cut takes [io.EOF] and [io.ErrUnexpectedEOF] out of the chain of a transport
// error: the first reads as the end of an object, and the second from GetRange
// as a range past it, which is damage to the repository.
func cut(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New(err.Error())
	}
	return err
}

// check returns an error unless the handler answered with the status want. An
// answer without the mark of the handler comes from something else and says
// nothing about an object, whatever its status.
func check(resp *http.Response, want int) error {
	status := fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	if resp.Header.Get(headerVersion) != protocol {
		return fmt.Errorf("answer %s has no %s header and is not from an arkrest handler", status, headerVersion)
	}
	code := resp.Header.Get(headerError)
	if resp.StatusCode == want && code == "" {
		return nil
	}
	for f, err := range map[failure]error{
		failNotFound:    ark.ErrObjectNotFound,
		failInvalidName: ark.ErrInvalidName,
		failShortObject: io.ErrUnexpectedEOF,
	} {
		if resp.StatusCode == f.status && code == f.code {
			return fmt.Errorf("%s: %w", f.text, err)
		}
	}
	return fmt.Errorf("the server answered %s, code %q", status, code)
}

// Put reads r to its end and stores it with one request that carries the
// length. The object is held in memory until the server has stored it.
func (b *Backend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	req, err := objectRequest(ctx, "put", http.MethodPut, h, http.StatusNoContent)
	if err != nil {
		return err
	}
	if req.body, err = io.ReadAll(r); err != nil {
		return fmt.Errorf("arkrest: %s: read source: %w", req.op, err)
	}
	_, err = b.do(ctx, req)
	return err
}

// Get reads the whole object into memory before it returns, so a broken
// connection fails here and not at a read.
func (b *Backend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	req, err := objectRequest(ctx, "get", http.MethodGet, h, http.StatusOK)
	if err != nil {
		return nil, err
	}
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
	req.rng = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	a, err := b.do(ctx, req)
	if err != nil {
		return nil, err
	}
	if int64(len(a.body)) != length {
		return nil, b.wrap(req, fmt.Errorf("got %d bytes for a range of %d", len(a.body), length))
	}
	return a.body, nil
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
	_, err = b.do(ctx, req)
	return err
}

// Sync returns once Sync of the served backend has returned.
func (b *Backend) Sync(ctx context.Context) error {
	_, err := b.do(ctx, request{op: "sync", method: http.MethodPost, path: pathSync, status: http.StatusNoContent})
	return err
}

// List reads the whole listing before it calls fn for the first time, so fn
// never sees a part of one that was cut. It passes over a name ark.CheckName
// refuses.
func (b *Backend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	req := request{
		op: "list " + t.String(), method: http.MethodGet, path: pathObjects + t.String(), status: http.StatusOK,
	}
	a, err := b.do(ctx, req)
	if err != nil {
		return err
	}
	infos, err := parseListing(a.body)
	if err != nil {
		return b.wrap(req, err)
	}
	for _, info := range infos {
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

// parseListing returns the objects of a listing, or an error when its end line
// is missing.
func parseListing(body []byte) ([]ark.BlobInfo, error) {
	var infos []ark.BlobInfo
	for dec := json.NewDecoder(bytes.NewReader(body)); ; {
		var line struct {
			entry

			End bool `json:"end"`
		}
		if err := dec.Decode(&line); err != nil {
			return nil, cut(fmt.Errorf("the listing broke off after %d objects: %w", len(infos), err))
		}
		if line.End {
			return infos, nil
		}
		if ark.CheckName(line.Name) == nil {
			infos = append(infos, ark.BlobInfo(line.entry))
		}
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
