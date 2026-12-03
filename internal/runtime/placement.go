package runtime

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/BurntSushi/toml"
)

// SetModelLocalOnly moves a model between the hub and the local gateway: it
// sets or clears "local_only" in the model's models.json entry, and adds the
// model to or drops it from config.toml's [Inference] Models list, which is
// the list the first registration after a restart sends.
//
// The entry is merged rather than rewritten, so every other field an operator
// set survives. models.json is written first because it is what the daemon
// acts on; a failure to update config.toml is returned as an error but leaves
// the move in effect for this run.
func SetModelLocalOnly(cpRepoPath, modelID string, localOnly bool) error {
	path := ModelsPath(cpRepoPath)
	models, err := readModels(path)
	if err != nil {
		return err
	}
	existing, ok := models[modelID]
	if !ok {
		return fmt.Errorf("%s has no entry for %s", path, modelID)
	}
	entry := map[string]json.RawMessage{}
	if err := json.Unmarshal(existing, &entry); err != nil {
		return fmt.Errorf("entry for %s in %s is not an object", modelID, path)
	}
	if localOnly {
		entry["local_only"] = json.RawMessage("true")
	} else {
		delete(entry, "local_only")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	models[modelID] = raw
	if err := writeModels(path, models); err != nil {
		return err
	}

	ids, declared, err := readConfigModels(ConfigPath(cpRepoPath))
	if err != nil || !declared {
		return err
	}
	out := make([]string, 0, len(ids)+1)
	listed := false
	for _, id := range ids {
		if id == modelID {
			listed = true
			if localOnly {
				continue
			}
		}
		out = append(out, id)
	}
	if !localOnly && !listed {
		out = append(out, modelID)
	}
	if slices.Equal(out, ids) {
		return nil // already as wanted
	}
	if err := writeConfigModels(ConfigPath(cpRepoPath), out); err != nil {
		return fmt.Errorf("models.json updated, but config.toml's Models list was not: %w", err)
	}
	return nil
}

// readConfigModels returns config.toml's [Inference] Models list in file
// order, and whether the key is there at all.
func readConfigModels(path string) ([]string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var cfg struct {
		Inference struct {
			Models *[]string
		}
	}
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return nil, false, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if cfg.Inference.Models == nil {
		return nil, false, nil
	}
	return *cfg.Inference.Models, true, nil
}
