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
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	c := &http.Client{Timeout: 5 * time.Minute}
	if rt != nil && rt.HTTPClient() != nil {
		c = &http.Client{Transport: rt.HTTPClient().Transport, Timeout: 5 * time.Minute}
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
		if rid, err := s.uploadToToolbox(ctx, userID, id, filename, mimeType, localPath); err == nil && rid != "" {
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
		DownloadURL: fmt.Sprintf("/api/mineclaw/artifacts/%s", id),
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
		art.DownloadURL = fmt.Sprintf("/api/mineclaw/artifacts/%s", art.ID)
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

func decodeArtifactFilename(raw, fallback string) string {
	if raw == "" {
		return fallback
	}
	if unesc, err := url.QueryUnescape(raw); err == nil && strings.TrimSpace(unesc) != "" {
		return filepath.Base(unesc)
	}
	return filepath.Base(raw)
}

func (s *Store) downloadFromToolbox(ctx context.Context, userID int64, artifactID string) (*Artifact, error) {
	dlURL := fmt.Sprintf("%s/api/mineclaw/worker/artifacts/%s", s.runtime.ServerURL(), artifactID)

	// Probe with HEAD to discover size, filename, and HTTP Range support.
	var totalSize int64
	var supportsRange bool
	var filename, mimeType string
	if headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, dlURL, nil); err == nil {
		for k, v := range s.runtime.AuthHeaders() {
			headReq.Header.Set(k, v)
		}
		if headResp, err := s.client.Do(headReq); err == nil {
			_ = headResp.Body.Close()
			if headResp.StatusCode >= 200 && headResp.StatusCode < 300 {
				if cl, perr := strconv.ParseInt(headResp.Header.Get("Content-Length"), 10, 64); perr == nil && cl > 0 {
					totalSize = cl
				}
				supportsRange = strings.Contains(strings.ToLower(headResp.Header.Get("Accept-Ranges")), "bytes")
				filename = decodeArtifactFilename(headResp.Header.Get("X-Artifact-Filename"), "")
				mimeType = headResp.Header.Get("Content-Type")
			}
		}
	}

	dir := s.artifactDir(userID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	var destPath string
	var n int64

	if supportsRange && totalSize >= (1<<20) && totalSize <= (100<<20) {
		if filename == "" {
			filename = artifactID + ".bin"
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		destPath = filepath.Join(dir, artifactID+"_"+filepath.Base(filename))
		if err := s.downloadRanged(ctx, dlURL, destPath, totalSize); err != nil {
			_ = os.Remove(destPath)
			return nil, err
		}
		n = totalSize
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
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
		if filename == "" {
			filename = decodeArtifactFilename(resp.Header.Get("X-Artifact-Filename"), artifactID+".bin")
		}
		if mimeType == "" {
			mimeType = resp.Header.Get("Content-Type")
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
		}
		destPath = filepath.Join(dir, artifactID+"_"+filepath.Base(filename))
		f, err := os.Create(destPath)
		if err != nil {
			return nil, err
		}
		var copyErr error
		n, copyErr = io.Copy(f, io.LimitReader(resp.Body, 100<<20))
		_ = f.Close()
		if copyErr != nil {
			_ = os.Remove(destPath)
			return nil, copyErr
		}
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
		DownloadURL: fmt.Sprintf("/api/mineclaw/artifacts/%s", artifactID),
		CreatedAt:   store.NowRFC3339(),
	}
	_, _ = s.db.Exec(ctx,
		`INSERT OR REPLACE INTO artifacts(id, user_id, filename, mime_type, size_bytes, local_path, remote_id, source, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		art.ID, art.UserID, art.Filename, art.MimeType, art.SizeBytes, art.LocalPath, art.RemoteID, art.Source, art.CreatedAt)
	return art, nil
}

func (s *Store) downloadRanged(ctx context.Context, dlURL, destPath string, totalSize int64) error {
	f, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(totalSize); err != nil {
		return err
	}

	const chunkSize int64 = 1 << 20 // 1 MB per range chunk
	const workers = 6

	type chunk struct {
		start int64
		end   int64
	}
	var chunks []chunk
	for off := int64(0); off < totalSize; off += chunkSize {
		end := off + chunkSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		chunks = append(chunks, chunk{start: off, end: end})
	}

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan chunk, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)

	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range ch {
				if dlCtx.Err() != nil {
					return
				}
				var lastErr error
				for attempt := 0; attempt < 3; attempt++ {
					if dlCtx.Err() != nil {
						return
					}
					req, reqErr := http.NewRequestWithContext(dlCtx, http.MethodGet, dlURL, nil)
					if reqErr != nil {
						lastErr = reqErr
						break
					}
					for k, v := range s.runtime.AuthHeaders() {
						req.Header.Set(k, v)
					}
					req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c.start, c.end))
					resp, doErr := s.client.Do(req)
					if doErr != nil {
						lastErr = doErr
						continue
					}
					data, readErr := io.ReadAll(io.LimitReader(resp.Body, chunkSize+1024))
					_ = resp.Body.Close()
					if readErr != nil {
						lastErr = readErr
						continue
					}
					if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
						lastErr = fmt.Errorf("range HTTP %d", resp.StatusCode)
						continue
					}
					expected := c.end - c.start + 1
					if int64(len(data)) != expected {
						lastErr = fmt.Errorf("range short read: got %d want %d", len(data), expected)
						continue
					}
					if _, werr := f.WriteAt(data, c.start); werr != nil {
						lastErr = werr
						break
					}
					lastErr = nil
					break
				}
				if lastErr != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = lastErr
						cancel()
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func (s *Store) uploadToToolbox(ctx context.Context, userID int64, artifactID, filename, mimeType, localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("user_id", fmt.Sprintf("%d", userID))
	_ = mw.WriteField("mime_type", mimeType)
	if artifactID != "" {
		_ = mw.WriteField("artifact_id", artifactID)
	}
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

	uploadURL := fmt.Sprintf("%s/api/mineclaw/worker/artifacts", s.runtime.ServerURL())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, &buf)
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
		Artifact   struct {
			ID string `json:"id"`
		} `json:"artifact"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if parsed.Artifact.ID != "" {
		return parsed.Artifact.ID, nil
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
