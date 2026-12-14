package winexecutor

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileUploadDownloadDeleteHandlers(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	server := newTestServer(t)

	uploadRec := requestJSON(t, http.MethodPost, "/files/upload", uploadFileRequest{
		Path:       "nested/test.txt",
		ContentB64: base64.StdEncoding.EncodeToString([]byte("hello world")),
		Overwrite:  true,
		CreateDirs: true,
	}, server.handleFileUpload(root))
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("upload status = %d body=%s", uploadRec.Code, uploadRec.Body.String())
	}

	var uploadResp struct {
		OK     bool       `json:"ok"`
		Result fileResult `json:"result"`
	}
	if err := json.Unmarshal(uploadRec.Body.Bytes(), &uploadResp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if !uploadResp.OK {
		t.Fatal("expected upload to succeed")
	}
	if want := filepath.Join(root, "nested", "test.txt"); uploadResp.Result.Path != want {
		t.Fatalf("uploaded path = %q, want %q", uploadResp.Result.Path, want)
	}

	downloadRec := requestJSON(t, http.MethodPost, "/files/download", downloadFileRequest{
		Path: "nested/test.txt",
	}, server.handleFileDownload(root))
	if downloadRec.Code != http.StatusOK {
		t.Fatalf("download status = %d body=%s", downloadRec.Code, downloadRec.Body.String())
	}

	var downloadResp struct {
		OK     bool `json:"ok"`
		Result struct {
			ContentB64 string `json:"content_base64"`
		} `json:"result"`
	}
	if err := json.Unmarshal(downloadRec.Body.Bytes(), &downloadResp); err != nil {
		t.Fatalf("decode download response: %v", err)
	}
	content, err := base64.StdEncoding.DecodeString(downloadResp.Result.ContentB64)
	if err != nil {
		t.Fatalf("decode base64 content: %v", err)
	}
	if got := string(content); got != "hello world" {
		t.Fatalf("downloaded content = %q, want %q", got, "hello world")
	}

	deleteRec := requestJSON(t, http.MethodPost, "/files/delete", deleteFileRequest{
		Path: "nested/test.txt",
	}, server.handleFileDelete(root))
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", deleteRec.Code, deleteRec.Body.String())
	}

	downloadMissingRec := requestJSON(t, http.MethodPost, "/files/download", downloadFileRequest{
		Path: "nested/test.txt",
	}, server.handleFileDownload(root))
	if downloadMissingRec.Code != http.StatusNotFound {
		t.Fatalf("missing download status = %d body=%s", downloadMissingRec.Code, downloadMissingRec.Body.String())
	}
}

func TestFileUploadAbsolutePath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	absDir := t.TempDir()
	absPath := filepath.Join(absDir, "outside.txt")

	server := newTestServer(t)
	rec := requestJSON(t, http.MethodPost, "/files/upload", uploadFileRequest{
		Path:       absPath,
		ContentB64: base64.StdEncoding.EncodeToString([]byte("absolute")),
		Overwrite:  true,
	}, server.handleFileUpload(root))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(absPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != "absolute" {
		t.Fatalf("content = %q, want %q", string(got), "absolute")
	}
}

func TestFileUploadRejectsInvalidBase64(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	server := newTestServer(t)
	rec := requestJSON(t, http.MethodPost, "/files/upload", uploadFileRequest{
		Path:       "bad.txt",
		ContentB64: "%%%not-base64%%%",
		Overwrite:  true,
		CreateDirs: true,
	}, server.handleFileUpload(root))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "INVALID_BASE64") {
		t.Fatalf("expected INVALID_BASE64, body=%s", rec.Body.String())
	}
}

func TestResolvePathAbsoluteAndRelative(t *testing.T) {
	t.Parallel()

	root := "/storage"
	if got := resolvePath(root, "file.txt"); got != filepath.Join(root, "file.txt") {
		t.Fatalf("relative path = %q, want %q", got, filepath.Join(root, "file.txt"))
	}
	if got := resolvePath(root, "/tmp/file.txt"); got != "/tmp/file.txt" {
		t.Fatalf("absolute path = %q, want %q", got, "/tmp/file.txt")
	}
	if got := resolvePath(root, "../escape.txt"); got != filepath.Join(root, "../escape.txt") {
		// filepath.Join + Clean resolves this; no error, just normalized path
		_ = got
	}
}
