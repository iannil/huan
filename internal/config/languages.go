package config

import (
	"slices"
	"sort"
	"strings"
)

// LanguageConfig holds per-language settings under languages: in huan.yaml.
type LanguageConfig struct {
	Weight          int                  `yaml:"weight"`
	LanguageName    string               `yaml:"languageName"`
	BaseURL         string               `yaml:"baseURL"`
	ContentDir      string               `yaml:"contentDir"`
	Title           string               `yaml:"title"`
	LanguageCode    string               `yaml:"languageCode"`
	ExcludeSections []string             `yaml:"excludeSections"`
	CatalogSections []string             `yaml:"catalogSections"`
	NeutralSections []string             `yaml:"neutralSections"`
	Params          LanguageParamsConfig `yaml:"params"`
	StaticExclude   []string             `yaml:"staticExclude"`
	StaticRoot      string               `yaml:"staticRoot"`
}

// LanguageParamsConfig holds per-language params overrides.
type LanguageParamsConfig struct {
	SubTitle     string   `yaml:"subTitle"`
	FooterSlogan string   `yaml:"footerSlogan"`
	Keywords     []string `yaml:"keywords"`
	Description  string   `yaml:"description"`
}

// LanguageEntry pairs a language code with its LanguageConfig.
type LanguageEntry struct {
	Code string
	Lang LanguageConfig
}

// IsMultiLanguage reports whether cfg defines one or more languages.
func (c *Config) IsMultiLanguage() bool { return len(c.Languages) > 0 }

// DefaultLanguageCode returns the default language code (or cfg.LanguageCode when single-language).
func (c *Config) DefaultLanguageCode() string {
	if !c.IsMultiLanguage() {
		return c.LanguageCode
	}
	if c.DefaultContentLanguage != "" {
		if _, ok := c.Languages[c.DefaultContentLanguage]; ok {
			return c.DefaultContentLanguage
		}
	}
	if sorted := c.SortedLanguages(); len(sorted) > 0 {
		return sorted[0].Code
	}
	return ""
}

// DefaultLanguage returns the LanguageConfig for the default language.
func (c *Config) DefaultLanguage() LanguageConfig { return c.Languages[c.DefaultLanguageCode()] }

// SortedLanguages returns Languages ordered by Weight ascending, then code ascending.
func (c *Config) SortedLanguages() []LanguageEntry {
	out := make([]LanguageEntry, 0, len(c.Languages))
	for code, lang := range c.Languages {
		out = append(out, LanguageEntry{Code: code, Lang: lang})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Lang.Weight != out[j].Lang.Weight {
			return out[i].Lang.Weight < out[j].Lang.Weight
		}
		return out[i].Code < out[j].Code
	})
	return out
}

// LanguageBaseURL returns the BaseURL prefix for langCode.
func (c *Config) LanguageBaseURL(langCode string) string { return c.Languages[langCode].BaseURL }

// LanguageName returns the display name for langCode, falling back to langCode.
func (c *Config) LanguageName(langCode string) string {
	if name := c.Languages[langCode].LanguageName; name != "" {
		return name
	}
	return langCode
}

// IsDefaultLanguageCurrent reports whether cfg.LanguageCode matches the default language.
func (c *Config) IsDefaultLanguageCurrent() bool {
	return !c.IsMultiLanguage() || c.LanguageCode == c.DefaultLanguageCode()
}

// TopSection returns the first path segment of a URL or relative path.
func TopSection(urlOrPath string) string {
	s := stripSchemeHost(urlOrPath)
	if s == "" {
		return ""
	}
	s = strings.TrimLeft(s, "/")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i]
	}
	return s
}

func stripSchemeHost(s string) string {
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:]
		}
		return ""
	}
	return s
}

// IsSectionExcludedForLang reports whether urlOrPath's top section is excluded for code.
func (c *Config) IsSectionExcludedForLang(code, urlOrPath string) bool {
	lang, ok := c.Languages[code]
	if !ok || len(lang.ExcludeSections) == 0 {
		return false
	}
	s := stripSchemeHost(urlOrPath)
	if base := strings.Trim(lang.BaseURL, "/"); base != "" {
		trimmed := strings.TrimLeft(s, "/")
		if trimmed == base {
			trimmed = ""
		} else if rest, found := strings.CutPrefix(trimmed, base+"/"); found {
			trimmed = rest
		}
		s = "/" + trimmed
	}
	return slices.Contains(lang.ExcludeSections, TopSection(s))
}
