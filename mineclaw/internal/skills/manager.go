package skills

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/store"
)

// BuiltinExecutor executes a built-in Go tool.
type BuiltinExecutor func(ctx context.Context, userID int64, args map[string]any) (any, error)

// SkillRecord represents an installed skill in SQLite and memory.
type SkillRecord struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Runtime     string   `json:"runtime"`
	SourceURL   string   `json:"source_url"`
	InstallDir  string   `json:"install_dir"`
	Checksum    string   `json:"checksum"`
	Enabled     bool     `json:"enabled"`
	IsBuiltin   bool     `json:"is_builtin"`
	Manifest    Manifest `json:"manifest"`
	InstalledAt string   `json:"installed_at"`
	UpdatedAt   string   `json:"updated_at"`
}

// Manager manages skill installation, updates, toggling, uninstallation, and execution.
type Manager struct {
	db      *store.DB
	cfgMgr  *config.Manager
	dataDir string

	mu               sync.RWMutex
	skills           map[string]*SkillRecord
	toolToSkill      map[string]string
	builtinExecutors map[string]BuiltinExecutor
}

// NewManager creates a Skill Manager and loads persisted external skills from SQLite.
func NewManager(db *store.DB, cfgMgr *config.Manager, dataDir string) (*Manager, error) {
	m := &Manager{
		db:               db,
		cfgMgr:           cfgMgr,
		dataDir:          dataDir,
		skills:           make(map[string]*SkillRecord),
		toolToSkill:      make(map[string]string),
		builtinExecutors: make(map[string]BuiltinExecutor),
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "skills"), 0o755); err != nil {
		return nil, err
	}
	if err := m.loadFromDB(context.Background()); err != nil {
		return nil, err
	}
	return m, nil
}

// RegisterBuiltin registers a compiled-in Go skill and its tool executors.
func (m *Manager) RegisterBuiltin(manifest Manifest, executors map[string]BuiltinExecutor) error {
	manifest.Runtime = "builtin"
	if err := manifest.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	enabled := true
	if existing, ok := m.skills[manifest.Name]; ok {
		enabled = existing.Enabled
	}
	now := store.NowRFC3339()
	rec := &SkillRecord{
		Name:        manifest.Name,
		Version:     manifest.Version,
		Description: manifest.Description,
		Runtime:     "builtin",
		Enabled:     enabled,
		IsBuiltin:   true,
		Manifest:    manifest,
		InstalledAt: now,
		UpdatedAt:   now,
	}
	m.skills[manifest.Name] = rec
	for toolName, fn := range executors {
		m.builtinExecutors[toolName] = fn
	}
	m.rebuildToolIndexLocked()
	_ = m.persistRecord(context.Background(), rec)
	return nil
}

func (m *Manager) loadFromDB(ctx context.Context) error {
	rows, err := m.db.SQL().QueryContext(ctx,
		`SELECT name, version, description, runtime, source_url, install_dir, checksum, enabled, is_builtin, manifest_json, installed_at, updated_at FROM skills`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	for rows.Next() {
		var r SkillRecord
		var enabled, builtin int
		var mJSON string
		if err := rows.Scan(&r.Name, &r.Version, &r.Description, &r.Runtime, &r.SourceURL, &r.InstallDir, &r.Checksum, &enabled, &builtin, &mJSON, &r.InstalledAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.Enabled = enabled == 1
		r.IsBuiltin = builtin == 1
		_ = json.Unmarshal([]byte(mJSON), &r.Manifest)
		if !r.IsBuiltin && r.InstallDir != "" {
			if loaded, err := LoadManifest(r.InstallDir); err == nil {
				r.Manifest = *loaded
			}
		}
		m.skills[r.Name] = &r
	}
	m.rebuildToolIndexLocked()
	return rows.Err()
}

func (m *Manager) rebuildToolIndexLocked() {
	m.toolToSkill = make(map[string]string)
	for name, rec := range m.skills {
		if !rec.Enabled {
			continue
		}
		for _, t := range rec.Manifest.Tools {
			m.toolToSkill[t.Name] = name
		}
	}
}

func (m *Manager) persistRecord(ctx context.Context, r *SkillRecord) error {
	mJSON, _ := json.Marshal(r.Manifest)
	en, bi := 0, 0
	if r.Enabled {
		en = 1
	}
	if r.IsBuiltin {
		bi = 1
	}
	_, err := m.db.Exec(ctx,
		`INSERT INTO skills(name, version, description, runtime, source_url, install_dir, checksum, enabled, is_builtin, manifest_json, installed_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET version=excluded.version, description=excluded.description, runtime=excluded.runtime,
		 source_url=excluded.source_url, install_dir=excluded.install_dir, checksum=excluded.checksum, enabled=excluded.enabled,
		 manifest_json=excluded.manifest_json, updated_at=excluded.updated_at`,
		r.Name, r.Version, r.Description, r.Runtime, r.SourceURL, r.InstallDir, r.Checksum, en, bi, string(mJSON), r.InstalledAt, r.UpdatedAt)
	return err
}

// Install installs a skill from a local directory, .zip/.tar.gz file or URL, or git URL.
func (m *Manager) Install(ctx context.Context, source string) (*SkillRecord, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("skills: source is required")
	}

	tmpDir, err := os.MkdirTemp(filepath.Join(m.dataDir, "skills"), ".staging-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	if err := fetchSourceToDir(ctx, source, tmpDir); err != nil {
		return nil, err
	}
	skillRoot := locateManifestDir(tmpDir)
	manifest, err := LoadManifest(skillRoot)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.skills[manifest.Name]; ok {
		return nil, fmt.Errorf("skills: skill %q is already installed (version %s); use update instead", manifest.Name, existing.Version)
	}
	// Check tool name collisions across all installed skills.
	for _, t := range manifest.Tools {
		for sName, rec := range m.skills {
			for _, et := range rec.Manifest.Tools {
				if et.Name == t.Name {
					return nil, fmt.Errorf("skills: tool %q collides with existing skill %q", t.Name, sName)
				}
			}
		}
	}

	destDir := filepath.Join(m.dataDir, "skills", manifest.Name)
	_ = os.RemoveAll(destDir)
	if err := copyDir(skillRoot, destDir); err != nil {
		_ = os.RemoveAll(destDir)
		return nil, fmt.Errorf("skills: copy into %q: %w", destDir, err)
	}

	checksum := computeDirChecksum(destDir)
	now := store.NowRFC3339()
	rec := &SkillRecord{
		Name:        manifest.Name,
		Version:     manifest.Version,
		Description: manifest.Description,
		Runtime:     manifest.Runtime,
		SourceURL:   source,
		InstallDir:  destDir,
		Checksum:    checksum,
		Enabled:     true,
		IsBuiltin:   false,
		Manifest:    *manifest,
		InstalledAt: now,
		UpdatedAt:   now,
	}
	if err := m.persistRecord(ctx, rec); err != nil {
		_ = os.RemoveAll(destDir)
		return nil, err
	}
	m.skills[manifest.Name] = rec
	m.rebuildToolIndexLocked()
	return rec, nil
}

// Update atomically updates an installed external skill with rollback on failure.
func (m *Manager) Update(ctx context.Context, name, newSource string) (*SkillRecord, error) {
	m.mu.Lock()
	existing, ok := m.skills[name]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("skills: skill %q not found", name)
	}
	if existing.IsBuiltin {
		m.mu.Unlock()
		return nil, fmt.Errorf("skills: builtin skill %q cannot be externally updated", name)
	}
	src := strings.TrimSpace(newSource)
	if src == "" {
		src = existing.SourceURL
	}
	m.mu.Unlock()

	tmpDir, err := os.MkdirTemp(filepath.Join(m.dataDir, "skills"), ".update-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	if err := fetchSourceToDir(ctx, src, tmpDir); err != nil {
		return nil, err
	}
	skillRoot := locateManifestDir(tmpDir)
	manifest, err := LoadManifest(skillRoot)
	if err != nil {
		return nil, fmt.Errorf("skills: update validation failed (rolled back): %w", err)
	}
	if manifest.Name != name {
		return nil, fmt.Errorf("skills: update manifest name %q does not match %q", manifest.Name, name)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	destDir := filepath.Join(m.dataDir, "skills", name)
	backupDir := filepath.Join(m.dataDir, "skills", ".backup-"+name)
	_ = os.RemoveAll(backupDir)

	if err := os.Rename(destDir, backupDir); err != nil {
		return nil, fmt.Errorf("skills: backup existing dir: %w", err)
	}
	if err := copyDir(skillRoot, destDir); err != nil {
		_ = os.RemoveAll(destDir)
		_ = os.Rename(backupDir, destDir)
		return nil, fmt.Errorf("skills: swap failed (rolled back): %w", err)
	}
	_ = os.RemoveAll(backupDir)

	existing.Version = manifest.Version
	existing.Description = manifest.Description
	existing.Runtime = manifest.Runtime
	existing.SourceURL = src
	existing.Checksum = computeDirChecksum(destDir)
	existing.Manifest = *manifest
	existing.UpdatedAt = store.NowRFC3339()

	if err := m.persistRecord(ctx, existing); err != nil {
		return nil, err
	}
	m.rebuildToolIndexLocked()
	return existing, nil
}

// Uninstall removes an external skill's files, DB record, and registered tools.
func (m *Manager) Uninstall(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.skills[name]
	if !ok {
		return fmt.Errorf("skills: skill %q not found", name)
	}
	if rec.IsBuiltin {
		return fmt.Errorf("skills: builtin skill %q cannot be uninstalled (disable it instead)", name)
	}
	if rec.InstallDir != "" {
		_ = os.RemoveAll(rec.InstallDir)
	}
	if _, err := m.db.Exec(ctx, `DELETE FROM skills WHERE name = ?`, name); err != nil {
		return err
	}
	delete(m.skills, name)
	m.rebuildToolIndexLocked()
	return nil
}

// SetEnabled enables or disables a skill and hot-reloads active tools.
func (m *Manager) SetEnabled(ctx context.Context, name string, enabled bool) (*SkillRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.skills[name]
	if !ok {
		return nil, fmt.Errorf("skills: skill %q not found", name)
	}
	rec.Enabled = enabled
	rec.UpdatedAt = store.NowRFC3339()
	if err := m.persistRecord(ctx, rec); err != nil {
		return nil, err
	}
	m.rebuildToolIndexLocked()
	return rec, nil
}

// List returns all installed skills sorted by name.
func (m *Manager) List() []SkillRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]SkillRecord, 0, len(m.skills))
	for _, r := range m.skills {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ActiveToolDefinitions returns OpenAI tool definitions for all enabled skills.
func (m *Manager) ActiveToolDefinitions() []llm.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var tools []llm.Tool
	for _, rec := range m.skills {
		if !rec.Enabled {
			continue
		}
		for _, t := range rec.Manifest.Tools {
			tools = append(tools, llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Function.Name < tools[j].Function.Name })
	return tools
}

// ActiveInstructions returns concatenated SKILL.md instructions for enabled skills.
func (m *Manager) ActiveInstructions() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var parts []string
	for _, rec := range m.skills {
		if rec.Enabled && rec.Manifest.Instructions != "" {
			parts = append(parts, fmt.Sprintf("### Skill: %s\n%s", rec.Name, rec.Manifest.Instructions))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n\n")
}

// ExecuteTool dispatches a tool call to the owning enabled skill.
func (m *Manager) ExecuteTool(ctx context.Context, userID int64, toolName string, args map[string]any) (any, bool, error) {
	m.mu.RLock()
	skillName, ok := m.toolToSkill[toolName]
	if !ok {
		m.mu.RUnlock()
		return nil, false, nil
	}
	rec := m.skills[skillName]
	builtinFn := m.builtinExecutors[toolName]
	m.mu.RUnlock()

	if rec.IsBuiltin || rec.Runtime == "builtin" {
		if builtinFn == nil {
			return nil, true, fmt.Errorf("skills: builtin executor missing for %q", toolName)
		}
		res, err := builtinFn(ctx, userID, args)
		return res, true, err
	}

	// Load declared config keys for external skill.
	skillCfg := map[string]string{}
	if m.cfgMgr != nil {
		for _, cf := range rec.Manifest.ConfigSchema {
			val, err := m.cfgMgr.GetInternal(ctx, userID, "skills."+rec.Name+"."+cf.Key)
			if err == nil && val != "" {
				skillCfg[cf.Key] = val
			}
		}
	}
	res, err := RunExternalSkill(ctx, m.dataDir, rec.InstallDir, &rec.Manifest, toolName, userID, args, skillCfg)
	return res, true, err
}

// ManagementTools returns chat-accessible tools for skill lifecycle management.
func (m *Manager) ManagementTools() []config.ToolSpec {
	return []config.ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "skill_list",
					Description: "List all installed Mineclaw skills, their status, version, and tools.",
					Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
				},
			},
			Execute: func(_ context.Context, _ int64, _ bool, _ map[string]any) (any, error) {
				return map[string]any{"skills": m.List()}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "skill_install",
					Description: "Install a new Mineclaw skill from a local directory, .zip/.tar.gz archive, or Git URL.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"source": map[string]any{"type": "string", "description": "Local path, archive URL/path, or git repo URL"},
						},
						"required": []string{"source"},
					},
				},
			},
			Execute: func(ctx context.Context, _ int64, _ bool, args map[string]any) (any, error) {
				src, _ := args["source"].(string)
				return m.Install(ctx, src)
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "skill_update",
					Description: "Update an installed external skill to its latest version (with automatic rollback on failure).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name":   map[string]any{"type": "string"},
							"source": map[string]any{"type": "string", "description": "Optional new source path/URL"},
						},
						"required": []string{"name"},
					},
				},
			},
			Execute: func(ctx context.Context, _ int64, _ bool, args map[string]any) (any, error) {
				name, _ := args["name"].(string)
				src, _ := args["source"].(string)
				return m.Update(ctx, name, src)
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "skill_uninstall",
					Description: "Uninstall an external Mineclaw skill.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name": map[string]any{"type": "string"},
						},
						"required": []string{"name"},
					},
				},
			},
			Execute: func(ctx context.Context, _ int64, _ bool, args map[string]any) (any, error) {
				name, _ := args["name"].(string)
				if err := m.Uninstall(ctx, name); err != nil {
					return nil, err
				}
				return map[string]any{"uninstalled": true, "name": name}, nil
			},
		},
	}
}

// ---- Source fetching helpers ----

func fetchSourceToDir(ctx context.Context, source, destDir string) error {
	// 1. Local path (directory or archive)
	if st, err := os.Stat(source); err == nil {
		if st.IsDir() {
			return copyDir(source, destDir)
		}
		lower := strings.ToLower(source)
		if strings.HasSuffix(lower, ".zip") {
			return extractZip(source, destDir)
		}
		if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
			return extractTarGz(source, destDir)
		}
		return fmt.Errorf("skills: unsupported local file format %q", source)
	}

	// 2. HTTP(S) archive download
	lower := strings.ToLower(source)
	if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) &&
		(strings.HasSuffix(lower, ".zip") || strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("skills: download HTTP %d", resp.StatusCode)
		}
		tmpFile, err := os.CreateTemp(destDir, "archive-*")
		if err != nil {
			return err
		}
		tmpName := tmpFile.Name()
		_, err = io.Copy(tmpFile, io.LimitReader(resp.Body, 50<<20))
		_ = tmpFile.Close()
		defer os.Remove(tmpName)
		if err != nil {
			return err
		}
		if strings.HasSuffix(lower, ".zip") {
			return extractZip(tmpName, destDir)
		}
		return extractTarGz(tmpName, destDir)
	}

	// 3. Git repository URL
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "git@") {
		cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", source, destDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("skills: git clone failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = os.RemoveAll(filepath.Join(destDir, ".git"))
		return nil
	}
	return fmt.Errorf("skills: source %q not found", source)
}

func locateManifestDir(root string) string {
	if _, err := os.Stat(filepath.Join(root, "skill.yaml")); err == nil {
		return root
	}
	entries, err := os.ReadDir(root)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				sub := filepath.Join(root, e.Name())
				if _, err := os.Stat(filepath.Join(sub, "skill.yaml")); err == nil {
					return sub
				}
			}
		}
	}
	return root
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func extractZip(zipPath, dst string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	absDst, _ := filepath.Abs(dst)
	for _, f := range r.File {
		target := filepath.Join(absDst, filepath.Clean(f.Name))
		if !strings.HasPrefix(target, absDst+string(filepath.Separator)) && target != absDst {
			return fmt.Errorf("skills: zip slip blocked: %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, err = io.Copy(out, io.LimitReader(rc, 50<<20))
		_ = rc.Close()
		_ = out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(tgzPath, dst string) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	absDst, _ := filepath.Abs(dst)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Join(absDst, filepath.Clean(hdr.Name))
		if !strings.HasPrefix(target, absDst+string(filepath.Separator)) && target != absDst {
			return fmt.Errorf("skills: tar slip blocked: %q", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		if hdr.Typeflag == tar.TypeReg {
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, io.LimitReader(tr, 50<<20))
			_ = out.Close()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func computeDirChecksum(dir string) string {
	h := sha256.New()
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		h.Write([]byte(rel))
		if b, err := os.ReadFile(path); err == nil {
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}
