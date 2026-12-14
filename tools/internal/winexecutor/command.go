package winexecutor

import "strings"

// cmdCommandLine returns the command-line portion that must be handed directly
// to cmd.exe. cmd.exe does not use the C-runtime/CommandLineToArgvW quoting
// rules used by os/exec on Windows: in particular, it treats \" as a literal
// backslash followed by a quote. Keep everything after /c or /k byte-for-byte
// (apart from joining separately supplied command fragments with spaces).
func cmdCommandLine(command []string) (string, bool) {
	if len(command) < 3 || !isCmdExecutable(command[0]) {
		return "", false
	}

	for i := 1; i < len(command)-1; i++ {
		if strings.EqualFold(command[i], "/c") || strings.EqualFold(command[i], "/k") {
			return strings.Join(command[1:], " "), true
		}
	}
	return "", false
}

func isCmdExecutable(name string) bool {
	name = strings.TrimRight(name, `/\`)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return strings.EqualFold(name, "cmd") || strings.EqualFold(name, "cmd.exe")
}
