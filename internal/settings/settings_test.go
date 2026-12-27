package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "settings.json")
	store := NewStore(path)

	// Missing file yields empty settings and no error.
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load on missing file: %v", err)
	}
	if !got.Empty() {
		t.Fatalf("missing file should load empty settings, got %+v", got)
	}

	in := Settings{BaseURL: "https://api.example.com/v1", APIKey: "sk-test-123", Model: "my-model"}
	if err := store.Save(in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got != in {
		t.Fatalf("round trip = %+v, want %+v", got, in)
	}

	// The key is stored locally in the settings file...
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading settings file: %v", err)
	}
	if !strings.Contains(string(raw), "sk-test-123") {
		t.Fatalf("settings file does not contain the key")
	}

	// ...but the API view never exposes it.
	view := got.View()
	if !view.HasKey || view.BaseURL != in.BaseURL || view.Model != in.Model {
		t.Fatalf("view = %+v", view)
	}
	vb, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshaling view: %v", err)
	}
	if strings.Contains(string(vb), "sk-test-123") {
		t.Fatalf("view JSON leaks the key: %s", vb)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("settings file permissions = %o, want 600", perm)
		}
	}

	// Overwrite with empty settings clears the file.
	if err := store.Save(Settings{}); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	got, err = store.Load()
	if err != nil || !got.Empty() {
		t.Fatalf("after clearing: %+v, err=%v", got, err)
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(Settings{}); err == nil {
		t.Fatalf("empty settings should be invalid")
	}
	if err := Validate(Settings{BaseURL: "https://x/v1", Model: "m"}); err == nil {
		t.Fatalf("missing key should be invalid")
	}
	if err := Validate(Settings{BaseURL: "https://x/v1", APIKey: "k", Model: "m"}); err != nil {
		t.Fatalf("complete settings should be valid: %v", err)
	}
}

func TestDefaultPathIsPerUser(t *testing.T) {
	p := DefaultPath()
	if !strings.HasSuffix(filepath.ToSlash(p), "/FreeModelRouter/settings.json") {
		t.Fatalf("DefaultPath = %q", p)
	}
}
