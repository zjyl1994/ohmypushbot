//go:build unix

package secure

import "syscall"

// HardenProcess restricts newly created files and directories to the service
// user. It must run before the service opens its database or credentials.
func HardenProcess() {
	syscall.Umask(0o077)
}
