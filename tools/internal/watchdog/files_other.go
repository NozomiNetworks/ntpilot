//go:build !windows

package watchdog

import "os"

func replaceFile(source, target string) error {
	_ = os.Remove(target)
	return os.Rename(source, target)
}
