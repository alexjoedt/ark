// Package debugnode lets ark debug node dump a stored tree node without the
// dump becoming part of the ark API, whose shape it may change in any
// release. Package ark sets Dump when it is initialized. Besides the root
// module only cmd/ark imports it, which is tagged in lockstep with the root
// (docs/releasing.md): a change here must keep cmd/ark building.
package debugnode

import (
	"errors"
	"io/fs"
)

// Dump returns the stored tree node of the directory dir ("." for the
// snapshot root) of fsys, an *ark.SnapshotFS, decoded as indented JSON. For
// the root of a snapshot that stores its root directory the object also
// holds that entry as "root". dir is a slash-separated path of stored names
// and may hold bytes that are not UTF-8; a name, link target, xattr name or
// extra key that is not valid UTF-8 keeps its bytes in a sibling *_raw field
// as base64. It is the one reader that shows the extra field of an entry.
// In a binary without package ark it returns an error.
var Dump = func(fs.FS, string) ([]byte, error) {
	return nil, errors.New("debugnode: package ark is not linked")
}
