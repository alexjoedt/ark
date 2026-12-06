// Package laterbuild stands in for a later build of ark: it marks a context
// under which the core stores what version 1 reserves for its successors. Only
// the writer of the format fixture and the tests that write the fixture again
// use it, so the stored fixture holds what a later build would leave in a
// repository. Nothing outside this module can import it.
package laterbuild

import "context"

type reservedXattrs struct{}

// WithReservedXattrs returns a context under which a backup stores the
// extended attributes under ark.ReservedXattrPrefix that its source yields.
func WithReservedXattrs(ctx context.Context) context.Context {
	return context.WithValue(ctx, reservedXattrs{}, true)
}

// StoresReservedXattrs reports whether ctx comes from WithReservedXattrs.
func StoresReservedXattrs(ctx context.Context) bool {
	stores, _ := ctx.Value(reservedXattrs{}).(bool)
	return stores
}
