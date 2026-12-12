// Package repoformat hands the repository format version of package ark to
// cmd/ark without making it part of the ark API. Package ark sets Version
// when it is initialized. Besides the root module only cmd/ark imports it,
// which is tagged in lockstep with the root (docs/releasing.md).
package repoformat

// Version is the repository format version this build writes, 0 in a binary
// without package ark.
var Version int
