// Package debugnode lets ark debug node dump a stored tree node without the
// dump becoming part of the ark API, whose shape it may change in any
// release. Package ark sets Dump when it is initialized. Nothing outside this
// module can import it.
package debugnode

import "io/fs"

// Dump returns the stored tree node of the directory dir ("." for the
// snapshot root) of fsys, an *ark.SnapshotFS, decoded as indented JSON. For
// the root of a snapshot that stores its root directory the object also
// holds that entry as "root". dir is a slash-separated path of stored names
// and may hold bytes that are not UTF-8; a name, link target, xattr name or
// extra key that is not valid UTF-8 keeps its bytes in a sibling *_raw field
// as base64. It is the one reader that shows the extra field of an entry.
var Dump func(fsys fs.FS, dir string) ([]byte, error)
