// Package settings stores the optional user API key locally, outside the
// repository. The key is never logged, synced or returned by the API.
package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Settings is the optional OpenAI-compatible endpoint the operator adds.
type Settings struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

// Empty reports whether no user endpoint is configured.
func (s Settings) Empty() bool {
	return s.BaseURL == "" && s.APIKey == "" && s.Model == ""
}

// View is the API-safe representation: the key itself is never sent back.
type View struct {
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	HasKey  bool   `json:"has_key"`
}

// View returns the public representation of the settings.
func (s Settings) View() View {
	return View{BaseURL: s.BaseURL, Model: s.Model, HasKey: s.APIKey != ""}
}

// Validate checks that a non-empty configuration is complete.
func Validate(s Settings) error {
	if s.BaseURL == "" || s.APIKey == "" || s.Model == "" {
		return errors.New("base_url, api_key and model are all required")
	}
	return nil
}

// Store reads and writes settings.json in a local directory.
type Store struct {
	path string
	mu   sync.Mutex
}

// NewStore returns a store backed by the given file path.
func NewStore(path string) *Store { return &Store{path: path} }

// DefaultPath returns the per-user config path, never inside the repository.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "FreeModelRouter", "settings.json")
}

// Path returns the settings file path.
func (s *Store) Path() string { return s.path }

// Load reads the settings file. A missing file yields empty settings and no error.
func (s *Store) Load() (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	var st Settings
	if err := json.Unmarshal(b, &st); err != nil {
		return Settings{}, fmt.Errorf("parsing %s: %w", s.path, err)
	}
	st.BaseURL = strings.TrimSpace(st.BaseURL)
	st.APIKey = strings.TrimSpace(st.APIKey)
	st.Model = strings.TrimSpace(st.Model)
	return st, nil
}

// Save writes the settings atomically with owner-only permissions.
func (s *Store) Save(st Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
