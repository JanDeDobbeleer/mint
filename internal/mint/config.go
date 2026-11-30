package mint

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

func configDirectory() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", errors.New("cannot locate the user configuration directory")
	}
	return filepath.Join(base, "gh-mint"), nil
}

// legacyKeyDirectory returns the directory of a private key left behind by an older interactive setup, or "".
// Mint no longer writes that file, but agents must still be denied the directory if it exists.
func legacyKeyDirectory(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return ""
	}
	var legacy struct {
		KeyFile string `json:"key_file"`
	}
	if json.Unmarshal(data, &legacy) != nil || legacy.KeyFile == "" {
		return ""
	}
	return filepath.Dir(legacy.KeyFile)
}
