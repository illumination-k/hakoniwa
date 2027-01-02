package archive

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// finishWriteback makes sure that the change times in dir are final. Btrfs sets
// them again when it writes files to the disk, which can be long after the last
// program wrote to them. Other file systems are left alone, as this writes
// everything that they have in memory, not only dir.
func finishWriteback(dir string) error {
	root, err := os.Open(dir) //nolint:gosec // named by the caller
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &fs); err != nil {
		return fmt.Errorf("archive: statfs %s: %w", dir, err)
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		return nil
	}
	if err := unix.Syncfs(int(root.Fd())); err != nil {
		return fmt.Errorf("archive: syncfs %s: %w", dir, err)
	}
	return nil
}
