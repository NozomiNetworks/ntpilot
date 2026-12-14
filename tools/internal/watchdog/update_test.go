package watchdog

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func installDirWithBinaries(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte("installed "+name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fileRequest(content string) updateFile {
	return updateFile{
		SHA256:        fmt.Sprintf("%x", sha256.Sum256([]byte(content))),
		ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
	}
}

func TestStageUpdateWritesManifestAndVerifiesHashes(t *testing.T) {
	dir := installDirWithBinaries(t, "watchdog.exe", "winexecutor.exe")
	api := APIConfig{InstallDir: dir, TaskName: "NTPilot-Watchdog"}
	request := updateRequest{Files: map[string]updateFile{
		"watchdog.exe":    fileRequest("new watchdog"),
		"winexecutor.exe": fileRequest("new winexecutor"),
	}}

	id, stage, manifest, err := stageUpdate(api, request)
	if err != nil {
		t.Fatalf("stageUpdate() error = %v", err)
	}
	if !updateID.MatchString(id) {
		t.Fatalf("generated id %q does not match the accepted form", id)
	}
	if manifest.InstallDir != dir || manifest.TaskName != "NTPilot-Watchdog" {
		t.Fatalf("manifest = %+v", manifest)
	}
	staged, err := os.ReadFile(filepath.Join(stage, "watchdog.exe"))
	if err != nil || string(staged) != "new watchdog" {
		t.Fatalf("staged watchdog.exe = %q, %v", staged, err)
	}
	var onDisk updateManifest
	data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.Hashes["watchdog.exe"] != manifest.Hashes["watchdog.exe"] {
		t.Fatalf("manifest.json hashes = %+v", onDisk.Hashes)
	}
}

func TestStageUpdateRejectsBadInput(t *testing.T) {
	dir := installDirWithBinaries(t, "watchdog.exe")
	api := APIConfig{InstallDir: dir}
	cases := map[string]updateRequest{
		"empty":         {Files: map[string]updateFile{}},
		"unknown file":  {Files: map[string]updateFile{"evil.exe": fileRequest("x")}},
		"not installed": {Files: map[string]updateFile{"dbgeng-rest.exe": fileRequest("x")}},
		"bad base64":    {Files: map[string]updateFile{"watchdog.exe": {SHA256: "00", ContentBase64: "!!!"}}},
		"hash mismatch": {Files: map[string]updateFile{"watchdog.exe": {SHA256: "00", ContentBase64: base64.StdEncoding.EncodeToString([]byte("x"))}}},
	}
	for name, request := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := stageUpdate(api, request); err == nil {
				t.Fatal("stageUpdate() accepted an invalid request")
			}
		})
	}
}

func TestUpdateStageRejectsTraversal(t *testing.T) {
	w := New(&Config{API: APIConfig{InstallDir: `C:\lab`}})
	for _, id := range []string{"", "..", ".", "../..", `..\..`, "update-1", "20260921T101112Z-zzzzzzzzzzzz", "20260921T101112Z-0123456789ab/.."} {
		if _, err := w.updateStage(id); err == nil {
			t.Fatalf("updateStage(%q) was accepted", id)
		}
	}
	stage, err := w.updateStage("20260921T101112Z-0123456789ab")
	if err != nil {
		t.Fatalf("updateStage() rejected a generated id: %v", err)
	}
	if want := filepath.Join(`C:\lab`, "updates", "20260921T101112Z-0123456789ab"); stage != want {
		t.Fatalf("stage = %q, want %q", stage, want)
	}
}

func TestRunSelfUpdateHelperRefusesToReplayAFinishedStage(t *testing.T) {
	stage := t.TempDir()
	manifest := updateManifest{ID: "20260921T101112Z-0123456789ab", InstallDir: t.TempDir(), TaskName: "NTPilot-Watchdog"}
	data, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	writeUpdateState(stage, updateStateComplete, "")

	err := RunSelfUpdateHelper(stage, 0)
	if err == nil {
		t.Fatal("helper replayed a stage that had already been applied")
	}
	if got := err.Error(); !strings.Contains(got, "already applied") {
		t.Fatalf("error = %q, want it to report the stage was already applied", got)
	}
}

func TestActiveUpdateTracksNonTerminalStages(t *testing.T) {
	dir := t.TempDir()
	stage := func(id, state string) string {
		path := filepath.Join(dir, "updates", id)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "manifest.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if state != "" {
			writeUpdateState(path, state, "")
		}
		return path
	}

	if _, busy := activeUpdate(dir); busy {
		t.Fatal("an empty installation reported an update in flight")
	}
	stage("20260921T101112Z-000000000001", updateStateComplete)
	if _, busy := activeUpdate(dir); busy {
		t.Fatal("a finished update was reported as in flight")
	}
	stage("20260921T101113Z-000000000002", updateStateAwaiting)
	id, busy := activeUpdate(dir)
	if !busy || id != "20260921T101113Z-000000000002" {
		t.Fatalf("activeUpdate() = %q, %v; want the awaiting stage", id, busy)
	}
}

func TestActiveUpdateTreatsUnclaimedStageAsInFlight(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "updates", "20260921T101112Z-000000000001")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, busy := activeUpdate(dir); !busy {
		t.Fatal("a staged update whose helper has not started yet was ignored")
	}
}

func TestPruneUpdateStagesKeepsRecentFinishedStages(t *testing.T) {
	dir := t.TempDir()
	ids := []string{
		"20260101T000000Z-000000000001",
		"20260102T000000Z-000000000002",
		"20260103T000000Z-000000000003",
		"20260104T000000Z-000000000004",
	}
	for _, id := range ids {
		path := filepath.Join(dir, "updates", id)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		writeUpdateState(path, updateStateComplete, "")
	}
	live := filepath.Join(dir, "updates", "20260105T000000Z-000000000005")
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	writeUpdateState(live, updateStateAwaiting, "")

	pruneUpdateStages(dir, 2)

	for _, id := range ids[:2] {
		if _, err := os.Stat(filepath.Join(dir, "updates", id)); !os.IsNotExist(err) {
			t.Fatalf("stage %s survived pruning", id)
		}
	}
	for _, id := range ids[2:] {
		if _, err := os.Stat(filepath.Join(dir, "updates", id)); err != nil {
			t.Fatalf("stage %s was pruned: %v", id, err)
		}
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal("pruning removed an unfinished stage")
	}
}

func TestCreateUpdateRejectsASecondUpdate(t *testing.T) {
	dir := installDirWithBinaries(t, "watchdog.exe")
	w := New(&Config{API: APIConfig{InstallDir: dir}})
	if !w.claimUpdate() {
		t.Fatal("the first claim was refused")
	}

	body := `{"files":{"watchdog.exe":{"sha256":"","content_base64":""}}}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/updates", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	w.handleCreateUpdate(recorder, request)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusConflict)
	}
	if code := errorCode(t, recorder.Body.Bytes()); code != "UPDATE_IN_PROGRESS" {
		t.Fatalf("error code = %q, want UPDATE_IN_PROGRESS", code)
	}
}

// errorCode reads the machine-readable reason out of an error response, so a
// test cannot pass on a 409 raised for some unrelated reason.
func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("decode error response %s: %v", body, err)
	}
	return response.Error.Code
}

func TestCreateUpdateRejectsWhileAStageIsUnfinished(t *testing.T) {
	dir := installDirWithBinaries(t, "watchdog.exe")
	stage := filepath.Join(dir, "updates", "20260921T101112Z-000000000001")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeUpdateState(stage, updateStateAwaiting, "")
	w := New(&Config{API: APIConfig{InstallDir: dir}})

	content := "new watchdog"
	body := fmt.Sprintf(`{"files":{"watchdog.exe":{"sha256":%q,"content_base64":%q}}}`,
		fmt.Sprintf("%x", sha256.Sum256([]byte(content))), base64.StdEncoding.EncodeToString([]byte(content)))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/updates", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	w.handleCreateUpdate(recorder, request)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusConflict)
	}
	if code := errorCode(t, recorder.Body.Bytes()); code != "UPDATE_IN_PROGRESS" {
		t.Fatalf("error code = %q, want UPDATE_IN_PROGRESS", code)
	}
	if w.updating.Load() {
		t.Fatal("the refused request kept the update slot claimed")
	}
}

func TestAwaitHelperClaimWaitsForTheHelperToRecordItsState(t *testing.T) {
	stage := t.TempDir()
	if err := awaitHelperClaim(stage, 50*time.Millisecond); err == nil {
		t.Fatal("an unclaimed stage was treated as a running helper")
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		writeUpdateState(stage, updateStateRunning, "")
	}()
	if err := awaitHelperClaim(stage, 5*time.Second); err != nil {
		t.Fatalf("awaitHelperClaim() error = %v", err)
	}
}

func TestAbandonedStageDoesNotBlockFutureUpdates(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, "updates", "20260921T105830Z-000000000001")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(stage, "manifest.json"), old, old); err != nil {
		t.Fatal(err)
	}

	if id, busy := activeUpdate(dir); busy {
		t.Fatalf("a stage abandoned long ago still reports update %q in flight", id)
	}

	// A helper that stopped halfway must not wedge the guest either.
	writeUpdateState(stage, updateStateRunning, "")
	if err := os.Chtimes(filepath.Join(stage, "result.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, busy := activeUpdate(dir); busy {
		t.Fatal("a stale non-terminal stage still reports an update in flight")
	}

	pruneUpdateStages(dir, 0)
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("pruning left the abandoned stage behind")
	}
}
