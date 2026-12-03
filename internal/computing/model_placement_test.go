package computing

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetModelPlacementMovesAModelAndReloads(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "models.json"), []byte(`{
  "org/hub": {"endpoint": "http://127.0.0.1:30000"},
  "anthropic/claude": {"endpoint": "http://127.0.0.1:8318", "local_only": true}
}`), 0o600)
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[Inference]\n  Models = [\"org/hub\"]\n"), 0o600)
	s := NewInferenceService("test-node", dir)
	s.registry = NewModelRegistry(dir, nil)
	if err := s.registry.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.registry.GetModel("anthropic/claude"); !m.LocalOnly {
		t.Fatal("fixture: model should start local-only")
	}

	if err := s.SetModelPlacement("anthropic/claude", false); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.registry.GetModel("anthropic/claude"); m.LocalOnly {
		t.Fatal("registry still has the model local-only after the move")
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(cfg), `"anthropic/claude"`) {
		t.Fatalf("config.toml not updated:\n%s", cfg)
	}

	if err := s.SetModelPlacement("anthropic/claude", true); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.registry.GetModel("anthropic/claude"); !m.LocalOnly {
		t.Fatal("registry did not take the model back to local-only")
	}

	if err := s.SetModelPlacement("org/missing", true); err == nil {
		t.Fatal("moved a model that is not configured")
	}
}
