package app

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVendorAssetChecksums(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile(filepath.Join("static", "vendor", "README.txt"))
	if err != nil {
		t.Fatalf("read vendor README: %v", err)
	}
	readmeText := string(readme)

	assets := []struct {
		name       string
		path       string
		localLabel string
	}{
		{"xterm.js", filepath.Join("static", "vendor", "xterm", "xterm.js"), "- Local file SHA-256:"},
		{"xterm.min.css", filepath.Join("static", "vendor", "xterm", "xterm.min.css"), "- Local generated-file SHA-256:"},
		{"addon-fit.js", filepath.Join("static", "vendor", "xterm-addon-fit", "addon-fit.js"), "- Local file SHA-256:"},
	}

	digests := make(map[string]string, len(assets))
	for _, asset := range assets {
		file, err := os.Open(asset.path)
		if err != nil {
			t.Fatalf("open %s: %v", asset.path, err)
		}
		hasher := sha256.New()
		if _, err := io.Copy(hasher, file); err != nil {
			_ = file.Close()
			t.Fatalf("hash %s: %v", asset.path, err)
		}
		_ = file.Close()
		digest := hex.EncodeToString(hasher.Sum(nil))
		digests[asset.name] = digest
		t.Logf("SHA-256 %s = %s", asset.path, digest)
	}

	for _, asset := range assets {
		section := readmeSection(readmeText, asset.name)
		wantLine := asset.localLabel + "\n  " + digests[asset.name]
		if !strings.Contains(section, wantLine) {
			t.Errorf("%s local SHA-256 %s does not match README %q entry:\n%s", asset.name, digests[asset.name], asset.localLabel, section)
		}
	}
}

func readmeSection(readme string, name string) string {
	marker := name + "\n"
	start := strings.Index(readme, marker)
	if start < 0 {
		return ""
	}
	rest := readme[start+len(marker):]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		return rest[:end]
	}
	return rest
}
