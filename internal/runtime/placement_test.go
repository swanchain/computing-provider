package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePlacementFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	models := `{
  "org/hub": {"endpoint": "http://127.0.0.1:30000", "rpm": 30},
  "anthropic/claude": {"endpoint": "http://127.0.0.1:8318", "local_only": true, "api_key": "k", "max_concurrent": 2}
}`
	config := "# operator's notes\n[API]\nPort = 9087\n\n[Inference]\n  Enable = true\n  Models = [\"org/hub\"] # hub models\n"
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func entryOf(t *testing.T, dir, id string) map[string]any {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(dir, "models.json"))
	var m map[string]map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m[id]
}

func TestMoveALocalOnlyModelToTheHubAndBack(t *testing.T) {
	dir := writePlacementFixture(t)
	if err := SetModelLocalOnly(dir, "anthropic/claude", false); err != nil {
		t.Fatal(err)
	}
	e := entryOf(t, dir, "anthropic/claude")
	if _, ok := e["local_only"]; ok {
		t.Fatalf("local_only still set: %v", e)
	}
	if e["api_key"] != "k" || e["max_concurrent"] != float64(2) || e["endpoint"] != "http://127.0.0.1:8318" {
		t.Fatalf("other fields lost: %v", e)
	}
	ids, _, _ := readConfigModels(filepath.Join(dir, "config.toml"))
	if strings.Join(ids, ",") != "org/hub,anthropic/claude" {
		t.Fatalf("config.toml Models = %v", ids)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(cfg), "# operator's notes") || !strings.Contains(string(cfg), "Port = 9087") {
		t.Fatalf("config.toml lost the rest of the file:\n%s", cfg)
	}

	if err := SetModelLocalOnly(dir, "anthropic/claude", true); err != nil {
		t.Fatal(err)
	}
	if entryOf(t, dir, "anthropic/claude")["local_only"] != true {
		t.Fatal("local_only not set back")
	}
	ids, _, _ = readConfigModels(filepath.Join(dir, "config.toml"))
	if strings.Join(ids, ",") != "org/hub" {
		t.Fatalf("config.toml Models = %v, want the model dropped", ids)
	}
	if entryOf(t, dir, "org/hub")["rpm"] != float64(30) {
		t.Fatal("untouched entry changed")
	}
}

func TestMovingAnUnknownModelChangesNothing(t *testing.T) {
	dir := writePlacementFixture(t)
	before, _ := os.ReadFile(filepath.Join(dir, "models.json"))
	if err := SetModelLocalOnly(dir, "org/missing", false); err == nil {
		t.Fatal("moved a model models.json does not have")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "models.json"))
	if string(before) != string(after) {
		t.Fatal("models.json rewritten")
	}
}

func TestConfigWithoutModelsKeyIsLeftAlone(t *testing.T) {
	dir := writePlacementFixture(t)
	cfg := "[Inference]\n  Enable = true\n"
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600)
	if err := SetModelLocalOnly(dir, "anthropic/claude", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if string(got) != cfg {
		t.Fatalf("invented a Models key:\n%s", got)
	}
}

func TestSyncConfigModelsLeavesLocalOnlyModelsOut(t *testing.T) {
	dir := writePlacementFixture(t)
	if err := SyncConfigModels(dir); err != nil {
		t.Fatal(err)
	}
	ids, _, _ := readConfigModels(filepath.Join(dir, "config.toml"))
	if strings.Join(ids, ",") != "org/hub" {
		t.Fatalf("Models = %v, want local-only models left out", ids)
	}
}
