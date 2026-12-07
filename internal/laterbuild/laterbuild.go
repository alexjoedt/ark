// Package laterbuild stands in for a later build of ark: it marks a context
// under which the core stores what version 1 keeps for its successors and
// never writes itself. Only the writer of the format fixture and the tests
// use it, so the stored fixture holds what a later build would leave in a
// repository. Nothing outside this module can import it.
package laterbuild

import "context"

type entryExtra struct{}

// WithEntryExtra returns a context under which a backup stores extra[path] as
// the extra field of the tree entry its source yields under path, however
// the two spell the path.
func WithEntryExtra(ctx context.Context, extra map[string]map[string][]byte) context.Context {
	return context.WithValue(ctx, entryExtra{}, extra)
}

// EntryExtra returns the extra fields ctx asks for, by path: nil unless ctx
// comes from WithEntryExtra.
func EntryExtra(ctx context.Context) map[string]map[string][]byte {
	extra, _ := ctx.Value(entryExtra{}).(map[string]map[string][]byte)
	return extra
}
