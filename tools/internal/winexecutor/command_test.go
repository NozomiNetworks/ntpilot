package winexecutor

import "testing"

func TestCmdCommandLinePreservesEmbeddedQuotes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command []string
		want    string
	}{
		{
			name:    "InstallShield argument",
			command: []string{"cmd", "/c", `setup.exe /s /v"/qn REBOOT=ReallySuppress"`},
			want:    `/c setup.exe /s /v"/qn REBOOT=ReallySuppress"`,
		},
		{
			name:    "findstr patterns",
			command: []string{"cmd", "/c", `tasklist | findstr /i "setup msiexec"`},
			want:    `/c tasklist | findstr /i "setup msiexec"`,
		},
		{
			name:    "full executable path and switches",
			command: []string{`C:\Windows\System32\cmd.exe`, "/d", "/s", "/C", `netstat -ano | findstr "19590 19541"`},
			want:    `/d /s /C netstat -ano | findstr "19590 19541"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := cmdCommandLine(tt.command)
			if !ok {
				t.Fatal("cmdCommandLine did not recognize cmd.exe /c")
			}
			if got != tt.want {
				t.Fatalf("cmdCommandLine() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCmdCommandLineLeavesStructuredCommandsAlone(t *testing.T) {
	t.Parallel()

	tests := [][]string{
		{"powershell.exe", "-NoProfile", "-Command", `Write-Output "hello world"`},
		{"setup.exe", "/s", `/v"/qn REBOOT=ReallySuppress"`},
		{"cmd.exe", "/c"},
	}
	for _, command := range tests {
		if got, ok := cmdCommandLine(command); ok {
			t.Fatalf("cmdCommandLine(%q) = %q, true; want false", command, got)
		}
	}
}
