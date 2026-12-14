package winexecutor

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	return &Server{
		jobs:      NewJobManager(1024),
		startedAt: time.Now().UTC(),
	}
}

func requestJSON(t *testing.T, method, target string, body interface{}, handler http.Handler) *httptest.ResponseRecorder {
	t.Helper()

	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode request body: %v", err)
		}
	}

	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func shellCommand(command string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/C", command}
	}
	return []string{"sh", "-c", command}
}

func shellPrint(text string) []string {
	if runtime.GOOS == "windows" {
		return shellCommand("echo " + text)
	}
	return shellCommand("printf '" + strings.ReplaceAll(text, "'", "'\"'\"'") + "'")
}

func shellSleep(seconds int) []string {
	if runtime.GOOS == "windows" {
		return []string{"powershell", "-NoProfile", "-Command", "Start-Sleep -Seconds " + strconv.Itoa(seconds)}
	}
	return []string{"sleep", strconv.Itoa(seconds)}
}
