//go:build !windows

package watchdog

func launchUpdateHelper(stage string, manifest updateManifest, parentPID int) error {
	return errNoUpdateSupport
}

func runSelfUpdateHelper(stage string, parentPID int, manifest updateManifest) error {
	return errNoUpdateSupport
}

func verifyWatchdogTask(string) error { return errNoUpdateSupport }

func discardUpdateTask(string) {}

func sweepOrphanUpdateTasks(string) {}
