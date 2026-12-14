package winexecutor

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

type uploadFileRequest struct {
	Path       string `json:"path"`
	ContentB64 string `json:"content_base64"`
	Overwrite  bool   `json:"overwrite"`
	CreateDirs bool   `json:"create_dirs"`
}

type downloadFileRequest struct {
	Path string `json:"path"`
}

type deleteFileRequest struct {
	Path      string `json:"path"`
	MissingOK bool   `json:"missing_ok"`
}

type fileResult struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (s *Server) handleFileUpload(storageRoot string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req uploadFileRequest
		if err := httpjson.Decode(r, &req); err != nil {
			httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}

		dstPath := resolvePath(storageRoot, req.Path)

		if req.CreateDirs {
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				httpjson.WriteError(w, http.StatusInternalServerError, "MKDIR_FAILED", err.Error())
				return
			}
		}

		if !req.Overwrite {
			if _, err := os.Stat(dstPath); err == nil {
				httpjson.WriteError(w, http.StatusConflict, "FILE_EXISTS", "destination file already exists")
				return
			}
		}

		content, err := base64.StdEncoding.DecodeString(req.ContentB64)
		if err != nil {
			httpjson.WriteError(w, http.StatusBadRequest, "INVALID_BASE64", err.Error())
			return
		}

		tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".winexecutor-upload-*")
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, "WRITE_FAILED", err.Error())
			return
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if err := tmp.Chmod(0o644); err == nil {
			_, err = tmp.Write(content)
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(tmpPath, dstPath)
		}
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, "WRITE_FAILED", err.Error())
			return
		}

		httpjson.Write(w, http.StatusOK, fileResult{
			Path:   dstPath,
			Size:   int64(len(content)),
			SHA256: sha256Hex(content),
		})
	}
}

func (s *Server) handleFileDownload(storageRoot string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req downloadFileRequest
		if err := httpjson.Decode(r, &req); err != nil {
			httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}

		path := resolvePath(storageRoot, req.Path)

		content, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				httpjson.WriteError(w, http.StatusNotFound, "FILE_NOT_FOUND", err.Error())
				return
			}
			httpjson.WriteError(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
			return
		}

		httpjson.Write(w, http.StatusOK, struct {
			Path       string `json:"path"`
			ContentB64 string `json:"content_base64"`
			Size       int64  `json:"size"`
			SHA256     string `json:"sha256"`
		}{
			Path:       path,
			ContentB64: base64.StdEncoding.EncodeToString(content),
			Size:       int64(len(content)),
			SHA256:     sha256Hex(content),
		})
	}
}

func (s *Server) handleFileDelete(storageRoot string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req deleteFileRequest
		if err := httpjson.Decode(r, &req); err != nil {
			httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}

		path := resolvePath(storageRoot, req.Path)

		if err := os.Remove(path); err != nil {
			if req.MissingOK && errors.Is(err, os.ErrNotExist) {
				httpjson.Write(w, http.StatusOK, struct {
					Path    string `json:"path"`
					Deleted bool   `json:"deleted"`
				}{Path: path, Deleted: false})
				return
			}
			if errors.Is(err, os.ErrNotExist) {
				httpjson.WriteError(w, http.StatusNotFound, "FILE_NOT_FOUND", err.Error())
				return
			}
			httpjson.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
			return
		}

		httpjson.Write(w, http.StatusOK, struct {
			Path    string `json:"path"`
			Deleted bool   `json:"deleted"`
		}{Path: path, Deleted: true})
	}
}

// resolvePath returns the absolute path for a requested file path.
// Absolute paths are used as-is; relative paths are resolved against
// the storage root.
func resolvePath(root, requested string) string {
	if requested == "" {
		return root
	}
	cleaned := filepath.Clean(strings.ReplaceAll(requested, "\\", string(filepath.Separator)))
	if filepath.IsAbs(cleaned) {
		return cleaned
	}
	return filepath.Join(root, cleaned)
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
