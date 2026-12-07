//go:build unix

package secure

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestHardenProcessRestrictsNewFiles(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })

	HardenProcess()
	path := filepath.Join(t.TempDir(), "created")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("new file mode = %04o, want 0600", got)
	}
}
