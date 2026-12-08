// Package i18n loads translation files and provides locale-aware collation.
package i18n

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"gopkg.in/yaml.v3"
)

// Bundle holds translations for a single language.
type Bundle struct{ strings map[string]string }

// New creates an empty Bundle.
func New() *Bundle { return &Bundle{strings: map[string]string{}} }

// Keys returns the number of loaded translation keys.
func (b *Bundle) Keys() int {
	if b == nil {
		return 0
	}
	return len(b.strings)
}

// LoadFile loads a Hugo-format YAML translation file (key: {other: "value"}).
func (b *Bundle) LoadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var raw map[string]map[string]string
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, m := range raw {
		if v, ok := m["other"]; ok {
			b.strings[key] = v
		}
	}
	return nil
}

// LoadDir loads all .yaml/.yml translation files under dir.
func (b *Bundle) LoadDir(dir string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if ext := strings.ToLower(filepath.Ext(path)); ext == ".yaml" || ext == ".yml" {
			return b.LoadFile(path)
		}
		return nil
	})
}

// Translate returns the translation for key, or key itself if missing.
func (b *Bundle) Translate(key string, _ ...interface{}) string {
	if v, ok := b.strings[key]; ok {
		return v
	}
	return key
}

// BuildCollator returns a locale-aware Collator, falling back to English.
func BuildCollator(langCode string) *collate.Collator {
	tag, err := language.Parse(langCode)
	if err != nil || tag == language.Und {
		tag = language.English
	}
	return collate.New(tag)
}
