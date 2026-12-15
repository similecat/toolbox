package artifacts

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mineclaw/internal/mesh"
	"mineclaw/internal/store"
)

// Artifact represents a staged or generated file linked to a user.
type Artifact struct {
	ID          string `json:"id"`
	UserID      int64  `json:"user_id"`
	Filename    string `json:"filename"`
	MimeType    string `json:"mime_type"`
	SizeBytes   int64  `json:"size_bytes"`
	LocalPath   string `json:"local_path,omitempty"`
	RemoteID    string `json:"remote_id,omitempty"`
	Source      string `json:"source"` // "user" or "mineclaw"
	DownloadURL string `json:"download_url,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// Store manages local artifact caching and upload/download synchronization with Toolbox web server.
type Store struct {
	db      *store.DB
	dataDir string
	runtime *mesh.Runtime
	client  *http.Client
}

// NewStore creates an artifact store. runtime may be nil in offline unit tests.
func NewStore(db *store.DB, dataDir string, rt *mesh.Runtime) *Store {
	c := &http.Client{Timeout: 120 * time.Second}
	if rt != nil && rt.HTTPClient() != nil {
		c = &http.Client{Transport: rt.HTTPClient().Transport, Timeout: 120 * time.Second}
	}
	return &Store{db: db, dataDir: dataDir, runtime: rt, client: c}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "art_" + hex.EncodeToString(b)
}

func (s *Store) artifactDir(userID int64) string {
	return filepath.Join(s.dataDir, "artifacts", fmt.Sprintf("%d", userID))
}

// RegisterLocal saves an existing local file as an artifact and optionally uploads it to Toolbox.
func (s *Store) RegisterLocal(ctx context.Context, userID int64, filename, mimeType, localPath, source string) (*Artifact, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("artifacts: stat %q: %w", localPath, err)
	}
	if mimeType == "" {
		mimeType = mime.TypeByExtension(filepath.Ext(filename))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
	}
	if source == "" {
		source = "mineclaw"
	}

	id := newID()
	remoteID := ""
	if s.runtime != nil && source == "mineclaw" {
		if rid, err := s.uploadToToolbox(ctx, userID, filename, mimeType, localPath); err == nil && rid != "" {
			remoteID = rid
			id = rid
		}
	}

	dir := s.artifactDir(userID)
	_ = os.MkdirAll(dir, 0o755)
	destPath := filepath.Join(dir, id+"_"+filepath.Base(filename))
	if filepath.Clean(localPath) != filepath.Clean(destPath) {
		if err := copyFile(localPath, destPath); err != nil {
			return nil, err
		}
	}

	art := &Artifact{
		ID:          id,
		UserID:      userID,
		Filename:    filepath.Base(filename),
		MimeType:    mimeType,
		SizeBytes:   info.Size(),
		LocalPath:   destPath,
		RemoteID:    remoteID,
		Source:      source,
		DownloadURL: fmt.Sprintf("/api/mineclaw/artifacts/%s/download", id),
		CreatedAt:   store.NowRFC3339(),
	}
	_, err = s.db.Exec(ctx,
		`INSERT OR REPLACE INTO artifacts(id, user_id, filename, mime_type, size_bytes, local_path, remote_id, source, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		art.ID, art.UserID, art.Filename, art.MimeType, art.SizeBytes, art.LocalPath, art.RemoteID, art.Source, art.CreatedAt)
	if err != nil {
		return nil, err
	}
	return art, nil
}

// Get retrieves an artifact's metadata and ensures the file is present locally (downloading from Toolbox if needed).
func (s *Store) Get(ctx context.Context, userID int64, artifactID string) (*Artifact, error) {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return nil, errors.New("artifact_id is required")
	}

	var art Artifact
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT id, user_id, filename, mime_type, size_bytes, local_path, remote_id, source, created_at FROM artifacts WHERE id = ?`,
		artifactID).Scan(&art.ID, &art.UserID, &art.Filename, &art.MimeType, &art.SizeBytes, &art.LocalPath, &art.RemoteID, &art.Source, &art.CreatedAt)
	if err == nil {
		if art.UserID != userID {
			return nil, fmt.Errorf("forbidden: artifact %q belongs to another user", artifactID)
		}
		art.DownloadURL = fmt.Sprintf("/api/mineclaw/artifacts/%s/download", art.ID)
		if art.LocalPath != "" {
			if _, statErr := os.Stat(art.LocalPath); statErr == nil {
				return &art, nil
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if s.runtime == nil {
		return nil, fmt.Errorf("artifact %q not found locally", artifactID)
	}
	return s.downloadFromToolbox(ctx, userID, artifactID)
}

func (s *Store) downloadFromToolbox(ctx context.Context, userID int64, artifactID string) (*Artifact, error) {
	url := fmt.Sprintf("%s/api/mineclaw/worker/artifacts/%s", s.runtime.ServerURL(), artifactID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range s.runtime.AuthHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("artifacts: download %q failed: %w", artifactID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("artifacts: download %q HTTP %d: %s", artifactID, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	filename := resp.Header.Get("X-Artifact-Filename")
	if filename == "" {
		filename = artifactID + ".bin"
	}
	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	dir := s.artifactDir(userID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	destPath := filepath.Join(dir, artifactID+"_"+filepath.Base(filename))
	f, err := os.Create(destPath)
	if err != nil {
		return nil, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, 100<<20))
	_ = f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return nil, copyErr
	}

	art := &Artifact{
		ID:          artifactID,
		UserID:      userID,
		Filename:    filepath.Base(filename),
		MimeType:    mimeType,
		SizeBytes:   n,
		LocalPath:   destPath,
		RemoteID:    artifactID,
		Source:      "user",
		DownloadURL: fmt.Sprintf("/api/mineclaw/artifacts/%s/download", artifactID),
		CreatedAt:   store.NowRFC3339(),
	}
	_, _ = s.db.Exec(ctx,
		`INSERT OR REPLACE INTO artifacts(id, user_id, filename, mime_type, size_bytes, local_path, remote_id, source, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		art.ID, art.UserID, art.Filename, art.MimeType, art.SizeBytes, art.LocalPath, art.RemoteID, art.Source, art.CreatedAt)
	return art, nil
}

func (s *Store) uploadToToolbox(ctx context.Context, userID int64, filename, mimeType, localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("user_id", fmt.Sprintf("%d", userID))
	_ = mw.WriteField("mime_type", mimeType)
	part, err := mw.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/api/mineclaw/worker/artifacts", s.runtime.ServerURL())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for k, v := range s.runtime.AuthHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		ArtifactID string `json:"artifact_id"`
		ID         string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if parsed.ArtifactID != "" {
		return parsed.ArtifactID, nil
	}
	return parsed.ID, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
