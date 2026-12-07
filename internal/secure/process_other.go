//go:build !unix

package secure

// HardenProcess is a no-op where syscall.Umask is unavailable. The service
// still chmods its database files explicitly.
func HardenProcess() {}
