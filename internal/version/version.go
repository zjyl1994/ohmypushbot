// Package version carries build metadata injected at link time.
package version

// Revision identifies the source revision of the running binary. The
// Makefile injects it via -ldflags -X; "unknown" means the binary was
// built without build information.
var Revision = "unknown"
