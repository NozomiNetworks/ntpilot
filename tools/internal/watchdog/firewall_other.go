//go:build !windows

package watchdog

func syncServiceFirewall(Service) error      { return nil }
func syncManagementFirewall(APIConfig) error { return nil }
