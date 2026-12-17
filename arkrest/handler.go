// Package arkrest serves an [ark.Backend] over HTTP and reaches one that is
// served so.
//
// [New] returns the client, a [Backend] that sends each call to a [Handler].
// Whatever answers without the mark of the handler, such as a proxy or another
// server, gives an error and never a missing object.
//
// [Handler] translates requests below /v1 into calls on the backend it was
// given. It stores nothing, never needs the repository password and does no
// authentication: whoever reaches the handler can read, replace and delete
// every object, so the caller puts its own check in front of it.
package arkrest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alexjoedt/ark"
)

const (
	// headerVersion is on every answer of the handler, so that a client can
	// tell one from an answer of a proxy or another server.
	headerVersion = "Ark-Rest"
	protocol      = "1"
	// headerError carries the code of a failure. The status alone does not
	// say it, and a HEAD answer has no body.
	headerError = "Ark-Rest-Error"
	// headerKey names a Sync, the same for every attempt of it.
	headerKey = "Idempotency-Key"
	// headerFailed counts the failed Syncs of the served backend, on the answer
	// to a PUT, a DELETE and a Sync.
	headerFailed = "Ark-Rest-Failed-Syncs"

	pathObjects = "/v1/objects/"
	pathSync    = "/v1/sync"
	pathEmpty   = "/v1/empty"
	pathTemp    = "/v1/leftovers/temp"
	pathAside   = "/v1/leftovers/aside"

	// minPiece and maxPiece bound the buffer between the body of a Get and the
	// client. A remote backend answers each read with a round trip, and an
	// object that fits is read whole before the answer starts.
	minPiece = 32 << 10
	maxPiece = 2 << 20

	// beatEvery is how often a stream sends an empty line. A walk over all
	// shards of a remote store takes minutes without an entry, and proxies give
	// up on a silent server, many after 60 seconds.
	beatEvery = 15 * time.Second
)

// failure is an error answer. The text goes to the client and never holds
// anything the served backend said.
type failure struct {
	status int
	code   string
	text   string
}

var (
	failBadRequest  = failure{http.StatusBadRequest, "bad_request", "the Range header is not bytes=<first>-<last>"}
	failInvalidName = failure{http.StatusBadRequest, "invalid_name", "the object name is not valid"}
	failUnknownType = failure{http.StatusBadRequest, "unknown_type", "this server does not know the object type"}
	// failRefused is reserved: the handler sends it nowhere yet.
	failRefused      = failure{http.StatusForbidden, "refused", "the server does not allow this operation"}
	failNotFound     = failure{http.StatusNotFound, "not_found", "no such object"}
	failUnknownRoute = failure{http.StatusNotFound, "unknown_route", "this server has no such route"}
	failBadMethod    = failure{http.StatusMethodNotAllowed, "bad_method", "the route does not take this method"}
	failShortObject  = failure{
		http.StatusRequestedRangeNotSatisfiable, "short_object", "the range ends past the object",
	}
	failUnsupported = failure{
		http.StatusNotImplemented, "unsupported", "the served backend does not have this operation",
	}
	failInternal = failure{
		http.StatusInternalServerError, "internal", "the request failed, the log of the server says why",
	}
	// failPermanent is not a 5xx, which a client would repeat.
	failPermanent = failure{
		http.StatusConflict, "permanent",
		"the storage of the server failed and a repeat would not help, the log of the server says why",
	}
)

// entry is one line of a listing.
type entry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// listingEnd is the last line of a listing. Without it the listing was cut or
// failed; a failed one ends with {"error":"<code>"}.
const listingEnd = `{"end":true}` + "\n"

var (
	errResized    = errors.New("the object changed its size while it was read")
	errSyncFailed = errors.New("sync failed and may have lost changes that were acknowledged")
)

// HandlerOption configures [Handler].
type HandlerOption func(*handler)

// WithLogger sets the logger for the failures of the served backend, whose
// text never reaches a client. Each is logged as an error with the context of
// the request; a request the client cut off is logged at the debug level. The
// default discards them.
func WithLogger(l *slog.Logger) HandlerOption {
	return func(h *handler) {
		if l != nil {
			h.logger = l
		}
	}
}

type handler struct {
	backend ark.Backend
	types   map[string]ark.HandleType
	logger  *slog.Logger

	mu sync.Mutex // guards the fields below
	// syncs holds the latest Syncs by their key, keys the order they came in.
	syncs map[string]*syncCall
	keys  []string

	// syncing is read-locked while a Sync of the backend runs. One that succeeded
	// locks it once, so that the failure of each that ran beside it is counted in
	// failed.
	syncing sync.RWMutex
	failed  atomic.Int64
}

// syncCall is one Sync of a client, which may send it several times.
type syncCall struct {
	mu     sync.Mutex // held while an attempt runs
	failed bool
}

// maxSyncs is how many Syncs the handler remembers. A client repeats one
// within minutes.
const maxSyncs = 1024

// Handler returns an [http.Handler] that serves b. Its routes start at /v1;
// mount it below a path with [http.StripPrefix], without a trailing slash in
// the prefix. It does no authentication and does not close b. A listing and the
// removal of temporary files send a line at least every 15 seconds; a proxy in
// front needs a read timeout above that, and one that outlasts a Sync, which is
// silent until it is done.
//
// Use one handler for all requests: it remembers a failed Sync, so that a
// client that lost the answer and asks again does not get a success.
func Handler(b ark.Backend, opts ...HandlerOption) http.Handler {
	h := &handler{
		backend: b,
		types:   map[string]ark.HandleType{},
		syncs:   map[string]*syncCall{},
		logger:  slog.New(slog.DiscardHandler),
	}
	for t := ark.ConfigFile; t.String() != ark.UnknownNamespace; t++ {
		h.types[t.String()] = t
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// ServeHTTP routes by hand: [http.ServeMux] would answer an unknown route, a
// wrong method and an uncleaned path itself, without the Ark-Rest header.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(headerVersion, protocol)
	w.Header().Set("Cache-Control", "no-store")

	path := r.URL.EscapedPath()
	switch path {
	case pathSync:
		if allow(w, r, http.MethodPost) {
			h.done(w, r, h.sync(w, r))
		}
		return
	case pathEmpty:
		if allow(w, r, http.MethodGet) {
			h.empty(w, r)
		}
		return
	case pathTemp:
		if allow(w, r, http.MethodDelete) {
			h.removeTemp(w, r)
		}
		return
	case pathAside:
		if allow(w, r, http.MethodGet) {
			h.listAside(w, r)
		}
		return
	}
	object, ok := strings.CutPrefix(path, pathObjects)
	if !ok {
		refuse(w, failUnknownRoute)
		return
	}

	// Everything below the type is the name, so a name with a slash, escaped
	// or not, is refused as a name.
	namespace, escaped, isObject := strings.Cut(object, "/")
	if isObject {
		ok = allow(w, r, http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete)
	} else {
		ok = allow(w, r, http.MethodGet)
	}
	if !ok {
		return
	}
	t, ok := h.types[namespace]
	if !ok {
		refuse(w, failUnknownType)
		return
	}
	if !isObject {
		h.list(w, r, t)
		return
	}
	name, err := url.PathUnescape(escaped)
	if err != nil || ark.CheckName(name) != nil {
		refuse(w, failInvalidName)
		return
	}

	obj := ark.Handle{Type: t, Name: name}
	switch r.Method {
	case http.MethodPut:
		h.countFailed(w)
		h.put(w, r, obj)
	case http.MethodDelete:
		h.countFailed(w)
		h.done(w, r, h.backend.Delete(r.Context(), obj))
	case http.MethodHead:
		h.head(w, r, obj)
	default:
		if r.Header.Get("Range") != "" {
			h.getRange(w, r, obj)
		} else {
			h.get(w, r, obj)
		}
	}
}

// sync runs Sync of the served backend and lets a failed one stay failed. The
// system reports the loss of written data only once, so a second syncfs returns
// success; a client whose connection broke during the first would take that for
// its answer. A repeat waits until the attempt before it is done. The lost data
// may be that of another client, whose own Sync then succeeds; the count of the
// failed ones tells it.
func (h *handler) sync(w http.ResponseWriter, r *http.Request) error {
	call := &syncCall{}
	if key := r.Header.Get(headerKey); key != "" {
		call = h.syncCall(key)
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.failed {
		return errSyncFailed
	}
	err := h.countedSync(r.Context())
	if err == nil {
		h.syncing.Lock()
		defer h.syncing.Unlock()
		h.countFailed(w)
		return nil
	}
	if canceled(err) {
		return err
	}
	call.failed = true
	return fmt.Errorf("%w: %w", errSyncFailed, err)
}

// countedSync runs Sync of the served backend and counts a failure.
func (h *handler) countedSync(ctx context.Context) error {
	h.syncing.RLock()
	defer h.syncing.RUnlock()
	err := h.backend.Sync(ctx)
	if err != nil && !canceled(err) {
		h.failed.Add(1)
	}
	return err //nolint:wrapcheck // logged with the request
}

func canceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// countFailed sets the count of the failed Syncs. A change takes it before it
// reaches the backend: a Sync that fails meanwhile may have lost it.
func (h *handler) countFailed(w http.ResponseWriter) {
	w.Header().Set(headerFailed, strconv.FormatInt(h.failed.Load(), 10))
}

// syncCall returns the Sync with the given key, a new one for a new key.
func (h *handler) syncCall(key string) *syncCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	call, ok := h.syncs[key]
	if !ok {
		if len(h.keys) == maxSyncs {
			delete(h.syncs, h.keys[0])
			h.keys = h.keys[1:]
		}
		call = &syncCall{}
		h.syncs[key] = call
		h.keys = append(h.keys, key)
	}
	return call
}

func (h *handler) put(w http.ResponseWriter, r *http.Request, obj ark.Handle) {
	body := &source{r: r.Body}
	err := h.backend.Put(r.Context(), obj, body)
	if err != nil && body.err != nil {
		h.log(r, err, true)
		refuse(w, failInternal)
		return
	}
	h.done(w, r, err)
}

func (h *handler) head(w http.ResponseWriter, r *http.Request, obj ark.Handle) {
	info, err := h.backend.Stat(r.Context(), obj)
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	objectHeader(w, info.Size)
}

func (h *handler) get(w http.ResponseWriter, r *http.Request, obj ark.Handle) {
	// The length tells a client behind an HTTP/1.0 proxy that a body was cut;
	// the end of a chunked one gets lost there.
	info, err := h.backend.Stat(r.Context(), obj)
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	body, err := h.backend.Get(r.Context(), obj)
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	defer body.Close()

	src := &source{r: body}
	buf := bufio.NewReaderSize(src, int(max(min(info.Size, maxPiece-1)+1, minPiece)))
	whole, err := buf.Peek(buf.Size())
	if errors.Is(err, io.EOF) {
		// What was read counts, not the Stat: a lock is replaced in place
		// while its holder refreshes it, with another size.
		objectHeader(w, int64(len(whole)))
		if _, err := w.Write(whole); err != nil { //nolint:gosec // stored bytes, sent as application/octet-stream
			h.log(r, err, true)
		}
		return
	}
	if err != nil {
		h.failRead(w, r, err)
		return
	}

	objectHeader(w, info.Size)
	if err := send(w, buf, info.Size); err != nil {
		h.log(r, err, src.err == nil && !errors.Is(err, errResized))
		panic(http.ErrAbortHandler)
	}
}

// send writes the object of the given size that r holds. The last byte leaves
// only once r has ended behind it: an object replaced by a longer one after
// its size was read must not look complete.
func send(w io.Writer, r io.Reader, size int64) error {
	last := min(size, 1)
	if _, err := io.CopyN(w, r, size-last); err != nil {
		if errors.Is(err, io.EOF) {
			return errResized
		}
		return err
	}
	tail, err := io.ReadAll(io.LimitReader(r, 2))
	if err != nil {
		return err
	}
	if int64(len(tail)) != last {
		return errResized
	}
	_, err = w.Write(tail)
	return err
}

func (h *handler) getRange(w http.ResponseWriter, r *http.Request, obj ark.Handle) {
	offset, length, ok := parseRange(r.Header.Get("Range"))
	if !ok {
		refuse(w, failBadRequest)
		return
	}
	buf, err := h.backend.GetRange(r.Context(), obj, offset, length)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// A connection to the store that was cut fails with the same error, and
		// a client takes short_object for damage: only the size tells.
		info, statErr := h.backend.Stat(r.Context(), obj)
		if statErr == nil && length > info.Size-offset {
			refuse(w, failShortObject)
			return
		}
		err = errors.Join(err, statErr)
	}
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	objectHeader(w, int64(len(buf)))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", offset, offset+length-1))
	w.WriteHeader(http.StatusPartialContent)
	if _, err := w.Write(buf); err != nil { //nolint:gosec // stored bytes, sent as application/octet-stream
		h.log(r, err, true)
	}
}

// parseRange reads the one form the protocol has, bytes=<first>-<last>.
func parseRange(s string) (offset, length int64, ok bool) {
	s, ok = strings.CutPrefix(s, "bytes=")
	if !ok {
		return 0, 0, false
	}
	from, to, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	first, err := strconv.ParseUint(from, 10, 63)
	if err != nil {
		return 0, 0, false
	}
	last, err := strconv.ParseUint(to, 10, 63)
	if err != nil || last < first || last-first+1 > 1<<63-1 {
		return 0, 0, false
	}
	return int64(first), int64(last - first + 1), true
}

// emptyAnswer is the body of the answer to /v1/empty.
type emptyAnswer struct {
	Empty *bool `json:"empty"`
}

// empty answers whether the served backend holds nothing, or 501 for a backend
// that cannot tell.
func (h *handler) empty(w http.ResponseWriter, r *http.Request) {
	e, ok := h.backend.(interface {
		Empty(ctx context.Context) (bool, error)
	})
	if !ok {
		refuse(w, failUnsupported)
		return
	}
	empty, err := e.Empty(r.Context())
	if errors.Is(err, errors.ErrUnsupported) {
		refuse(w, failUnsupported)
		return
	}
	if err != nil {
		h.done(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(emptyAnswer{&empty}); err != nil {
		h.log(r, err, true)
	}
}

// removeTemp answers with an empty listing, whose end line says that the files
// are removed.
func (h *handler) removeTemp(w http.ResponseWriter, r *http.Request) {
	l, ok := h.backend.(ark.Leftovers)
	if !ok {
		refuse(w, failUnsupported)
		return
	}
	h.stream(w, r, func(func(entry) error) error { return l.RemoveTemp(r.Context()) })
}

// listAside lists the paths of the aside files, each as the name of a line.
func (h *handler) listAside(w http.ResponseWriter, r *http.Request) {
	l, ok := h.backend.(ark.Leftovers)
	if !ok {
		refuse(w, failUnsupported)
		return
	}
	h.stream(w, r, func(emit func(entry) error) error {
		return l.ListAside(r.Context(), func(path string) error { return emit(entry{Name: path}) })
	})
}

func (h *handler) list(w http.ResponseWriter, r *http.Request, t ark.HandleType) {
	h.stream(w, r, func(emit func(entry) error) error {
		return h.backend.List(r.Context(), t, func(info ark.BlobInfo) error {
			return emit(entry{Name: info.Name, Size: info.Size})
		})
	})
}

// stream writes one JSON object per line and the end line behind the last one,
// and an empty line every beatEvery while each runs. An error before the first
// line of either kind has an answer of its own; a later one shows as an error
// line in place of the end line.
func (h *handler) stream(w http.ResponseWriter, r *http.Request, each func(emit func(entry) error) error) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	var mu sync.Mutex // guards w, started and werr while the beat runs
	started := false
	var werr error
	enc := json.NewEncoder(w)
	stop := every(beatEvery, func() {
		mu.Lock()
		defer mu.Unlock()
		started = true
		if _, err := io.WriteString(w, "\n"); err == nil {
			_ = http.NewResponseController(w).Flush() // a writer without Flush sends it later
		}
	})
	defer stop()
	err := each(func(e entry) error {
		mu.Lock()
		defer mu.Unlock()
		started = true
		werr = enc.Encode(e)
		return werr
	})
	stop()
	switch {
	case err != nil && started:
		h.log(r, err, werr != nil)
		if werr == nil {
			_, _ = fmt.Fprintf(w, "{\"error\":%q}\n", failureOf(err).code)
		}
	case err != nil:
		h.done(w, r, err)
	default:
		if _, err := io.WriteString(w, listingEnd); err != nil {
			h.log(r, err, true)
		}
	}
}

// every calls f each d until stop is called, which waits for a running f and
// may be called again.
func every(d time.Duration, f func()) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				f()
			}
		}
	})
	return sync.OnceFunc(func() {
		close(done)
		wg.Wait()
	})
}

// done answers a call that returns nothing but err.
func (h *handler) done(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ark.ErrInvalidName):
		refuse(w, failInvalidName)
	default:
		h.log(r, err, false)
		refuse(w, failureOf(err))
	}
}

// failureOf returns the answer to a call that failed with err: failPermanent
// for what stays until somebody repairs it, such as a missing permission, a
// read-only or a broken disk, and for a failed Sync.
func failureOf(err error) failure {
	for _, target := range []error{errSyncFailed, errPermanent, fs.ErrPermission, syscall.EROFS, syscall.EIO} {
		if errors.Is(err, target) {
			return failPermanent
		}
	}
	return failInternal
}

// failRead answers a failed read of one object, the only calls whose error can
// mean that the object is missing.
func (h *handler) failRead(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ark.ErrObjectNotFound) {
		refuse(w, failNotFound)
		return
	}
	h.done(w, r, err)
}

// log records a failed request. One the client cut off or cancelled is no
// failure of the served backend.
func (h *handler) log(r *http.Request, err error, byClient bool) {
	level := slog.LevelError
	if byClient || r.Context().Err() != nil && errors.Is(err, context.Canceled) {
		level = slog.LevelDebug
	}
	h.logger.Log(r.Context(), level, "arkrest: request failed", "method", r.Method, "path", r.URL.Path, "err", err)
}

// allow reports whether the request has one of the methods and answers it
// otherwise.
func allow(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	refuse(w, failBadMethod)
	return false
}

func refuse(w http.ResponseWriter, f failure) {
	w.Header().Set(headerError, f.code)
	http.Error(w, f.text, f.status)
}

func objectHeader(w http.ResponseWriter, size int64) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
}

// source passes r through untouched and remembers the error it failed with,
// which tells a broken reader from a failure on the other side of the copy.
type source struct {
	r   io.Reader
	err error
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}
