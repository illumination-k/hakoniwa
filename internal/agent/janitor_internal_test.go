package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func TestVolumeError(t *testing.T) {
	t.Parallel()
	for errno, want := range map[syscall.Errno]bool{
		syscall.EIO: true, syscall.ESTALE: true, syscall.Errno(121): true,
		syscall.EACCES: false, syscall.ENOSPC: false, syscall.ENOTDIR: false,
	} {
		// What os.Root returns, and archive.Create when it reads a file.
		cause := fmt.Errorf("archive: read x: %w", &fs.PathError{Op: "statat", Path: "x", Err: errno})
		err := volumeError(cause)
		failure, ok := errors.AsType[*agentapi.Error](err)
		if ok != want || ok && (failure.Code != agentapi.CodeIO || failure.Message != cause.Error()) {
			t.Errorf("%v: error = %#v, want CodeIO: %t", errno, err, want)
		}
	}
	if err := volumeError(nil); err != nil {
		t.Error(err)
	}
	if err := volumeError(tooLarge("x")); err.(*agentapi.Error).Code != agentapi.CodeTooLarge { //nolint:errcheck,errorlint,forcetypeassert // as it is
		t.Errorf("error = %v", err)
	}
}
