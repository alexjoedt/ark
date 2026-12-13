// Package arkmem implements ark.Backend in memory.
//
// Objects live in a map keyed by "<namespace>/<name>", where the namespace is
// ark.HandleType.String(). Nothing is persisted; a Backend starts empty and is
// discarded with its process. It exists for unit tests and examples that need
// a repository without a filesystem.
package arkmem

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/alexjoedt/ark"
)

// Compile-time check that *Backend satisfies ark.Backend.
var _ ark.Backend = (*Backend)(nil)

// Backend implements ark.Backend backed by a map. It is safe for concurrent
// use; the zero value is not, use New.
type Backend struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

// New creates an empty in-memory backend.
func New() *Backend {
	return &Backend{objects: make(map[string][]byte)}
}

// key maps a handle to its map key. It refuses the names [ark.CheckName]
// refuses, as every backend does.
func key(h ark.Handle) (string, error) {
	ns := h.Type.String()
	if ns == ark.UnknownNamespace {
		return "", fmt.Errorf("arkmem: unknown handle type %d", h.Type)
	}
	if err := ark.CheckName(h.Name); err != nil {
		return "", fmt.Errorf("arkmem: %s: %w", ns, err)
	}
	return ns + "/" + h.Name, nil
}

// Put reads r fully and stores it under h, replacing any existing object.
// The store is only updated once the read succeeded, so a failed Put leaves
// the previous object in place and no reader observes a partial one.
func (b *Backend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k, err := key(h)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("arkmem: read %s: %w", h.Name, err)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[k] = data
	return nil
}

// Get returns a reader over a copy of the object stored under h.
func (b *Backend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k, err := key(h)
	if err != nil {
		return nil, err
	}

	b.mu.RLock()
	data, ok := b.objects[k]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ark.ErrObjectNotFound, h.Name)
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), nil
}

// GetRange returns a copy of length bytes of the object stored under h,
// starting at offset.
func (b *Backend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k, err := key(h)
	if err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("arkmem: invalid range %d+%d of %s", offset, length, h.Name)
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	data, ok := b.objects[k]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ark.ErrObjectNotFound, h.Name)
	}
	if offset > int64(len(data)) || length > int64(len(data))-offset {
		return nil, fmt.Errorf("arkmem: range %d+%d of %s (%d bytes): %w",
			offset, length, h.Name, len(data), io.ErrUnexpectedEOF)
	}
	return bytes.Clone(data[offset : offset+length]), nil
}

// Exists reports whether the object identified by h is present.
func (b *Backend) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	k, err := key(h)
	if err != nil {
		return false, err
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	_, ok := b.objects[k]
	return ok, nil
}

// Delete removes the object identified by h. A missing object is not an error.
func (b *Backend) Delete(ctx context.Context, h ark.Handle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k, err := key(h)
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, k)
	return nil
}

// List calls fn for every object in the namespace of t.
// An empty namespace is not an error.
func (b *Backend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ns := t.String()
	if ns == ark.UnknownNamespace {
		return fmt.Errorf("arkmem: unknown handle type %d", t)
	}
	prefix := ns + "/"

	// Snapshot the namespace so fn may call back into the backend.
	b.mu.RLock()
	infos := make([]ark.BlobInfo, 0, len(b.objects))
	for k, data := range b.objects {
		name, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		infos = append(infos, ark.BlobInfo{Name: name, Size: int64(len(data))})
	}
	b.mu.RUnlock()

	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

// Stat returns metadata for the object stored under h.
func (b *Backend) Stat(ctx context.Context, h ark.Handle) (ark.BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return ark.BlobInfo{}, err
	}
	k, err := key(h)
	if err != nil {
		return ark.BlobInfo{}, err
	}

	b.mu.RLock()
	data, ok := b.objects[k]
	b.mu.RUnlock()
	if !ok {
		return ark.BlobInfo{}, fmt.Errorf("%w: %s", ark.ErrObjectNotFound, h.Name)
	}
	return ark.BlobInfo{Name: h.Name, Size: int64(len(data))}, nil
}

// Sync is a no-op: memory has no stable storage to reach.
func (b *Backend) Sync(ctx context.Context) error { return ctx.Err() }

// Close drops every stored object. The backend stays usable and is empty
// afterwards.
func (b *Backend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects = make(map[string][]byte)
	return nil
}
