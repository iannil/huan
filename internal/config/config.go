package config

import (
	"bufio"
	"fmt"
	"html/template"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type (
	PluginConfig struct {
		Category string         `yaml:"category"`
		Config   map[string]any `yaml:",inline"`
	}
	Config struct {
		BaseURL                string                    `yaml:"baseURL"`
		Title                  string                    `yaml:"title"`
		LanguageCode           string                    `yaml:"languageCode"`
		PublishDir             string                    `yaml:"publishDir"`
		TocDir                 string                    `yaml:"tocDir"`
		CsvOutputDir           string                    `yaml:"csvOutputDir"`
		CleanPublishDir        *bool                     `yaml:"cleanPublishDir"`
		Paginate               int                       `yaml:"paginate"`
		Minify                 bool                      `yaml:"minify"`
		HasCJKLang             bool                      `yaml:"hasCJKLanguage"`
		SummaryLen             int                       `yaml:"summaryLength"`
		EnableEmoji            bool                      `yaml:"enableEmoji"`
		DefaultContentLanguage string                    `yaml:"defaultContentLanguage"`
		Languages              map[string]LanguageConfig `yaml:"languages"`
		Author                 AuthorConfig              `yaml:"author"`
		Params                 ParamsConfig              `yaml:"params"`
		Menu                   map[string][]MenuItem     `yaml:"menu"`
		Social                 []SocialItem              `yaml:"social"`
		Markup                 MarkupConfig              `yaml:"markup"`
		Sitemap                SitemapConfig             `yaml:"sitemap"`
		RSS                    RSSConfig                 `yaml:"rss"`
		Outputs                OutputsConfig             `yaml:"outputs"`
		AI                     AIConfig                  `yaml:"ai"`
		Plugins                map[string]PluginConfig   `yaml:"plugins"`
		Admin                  AdminConfig               `yaml:"admin"`
		Theme                  string                    `yaml:"theme"`
		BaseURLTemplate        template.URL
		Services               ServicesConfig
	}
	ServicesConfig struct {
		RSS    RSSConfig
		Disqus DisqusConfig
	}
	DisqusConfig struct{ Shortname string }
	AuthorConfig struct {
		Name string `yaml:"name"`
	}
	AdminConfig struct {
		RequireToken *bool `yaml:"requireToken"`
	}
	ParamsConfig struct {
		SubTitle        string         `yaml:"subTitle"`
		FooterSlogan    string         `yaml:"footerSlogan"`
		Keywords        []string       `yaml:"keywords"`
		Description     string         `yaml:"description"`
		Copyrights      string         `yaml:"copyrights"`
		EnableMathJax   bool           `yaml:"enableMathJax"`
		EnableSummary   bool           `yaml:"enableSummary"`
		MainSections    []string       `yaml:"mainSections"`
		GoogleAnalytics string         `yaml:"googleAnalytics"`
		CDNURL          string         `yaml:"cdnURL"`
		Extra           map[string]any `yaml:",inline"`
		Author          AuthorConfig   `yaml:"author"`
	}
	MenuItem struct {
		Name       string `yaml:"name"`
		Weight     int    `yaml:"weight"`
		Identifier string `yaml:"identifier"`
		URL        string `yaml:"url"`
	}
	SocialItem struct {
		Name   string `yaml:"name"`
		URL    string `yaml:"url"`
		Weight int    `yaml:"weight"`
	}
	MarkupConfig struct {
		Goldmark GoldmarkConfig `yaml:"goldmark"`
	}
	GoldmarkConfig struct {
		Renderer   GoldmarkRendererConfig   `yaml:"renderer"`
		Extensions GoldmarkExtensionsConfig `yaml:"extensions"`
	}
	GoldmarkRendererConfig struct {
		Unsafe bool `yaml:"unsafe"`
	}
	GoldmarkExtensionsConfig struct {
		Typographer bool `yaml:"typographer"`
	}
	SitemapConfig struct {
		ChangeFreq string  `yaml:"changefreq"`
		Filename   string  `yaml:"filename"`
		Priority   float64 `yaml:"priority"`
	}
	RSSConfig struct {
		Limit int `yaml:"limit"`
	}
	OutputsConfig struct {
		Home     []string `yaml:"home"`
		Page     []string `yaml:"page"`
		Section  []string `yaml:"section"`
		Taxonomy []string `yaml:"taxonomy"`
		Term     []string `yaml:"term"`
	}
	AIConfig struct {
		LlmsTxt        bool `yaml:"llmsTxt"`
		ContentAPI     bool `yaml:"contentAPI"`
		MarkdownMirror bool `yaml:"markdownMirror"`
	}
	BuildConfig struct {
		List             string `yaml:"list"`
		Render           string `yaml:"render"`
		PublishResources bool   `yaml:"publishResources"`
	}
	CascadeConfig struct {
		Build   BuildConfig       `yaml:"build"`
		Sitemap SitemapPageConfig `yaml:"sitemap"`
	}
	SitemapPageConfig struct {
		Disable    bool    `yaml:"disable"`
		ChangeFreq string  `yaml:"changefreq"`
		Priority   float64 `yaml:"priority"`
	}
	LanguageConfig struct {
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
	LanguageParamsConfig struct {
		SubTitle     string   `yaml:"subTitle"`
		FooterSlogan string   `yaml:"footerSlogan"`
		Keywords     []string `yaml:"keywords"`
		Description  string   `yaml:"description"`
	}
	LanguageEntry struct {
		Code string
		Lang LanguageConfig
	}
	ErrEnvVarNotSet struct{ VarName string }
)

var (
	envPattern          = regexp.MustCompile(`\$\{([A-Z_][A-Z0-9_]*)(?::-([^}]*))?\}`)
	envKeyPattern       = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	removedLanguageKeys = map[string]string{
		"skipProjectStatic": "every language output must carry its own copy of static/, because canonify prefixes root-relative asset URLs (/css/... -> /<lang>/css/...) with the language base; skipping the copy published English pages with missing stylesheets",
	}
)

func (p PluginConfig) RawConfig() map[string]any     { return p.Config }
func (a *AdminConfig) RequireTokenEnabled() bool     { return a.RequireToken != nil && *a.RequireToken }
func (c *Config) Now() time.Time                     { return time.Now() }
func (c *Config) ShouldCleanPublishDir() bool        { return c.CleanPublishDir == nil || *c.CleanPublishDir }
func (c *Config) IsMultiLanguage() bool              { return len(c.Languages) > 0 }
func (c *Config) DefaultLanguage() LanguageConfig    { return c.Languages[c.DefaultLanguageCode()] }
func (c *Config) LanguageBaseURL(code string) string { return c.Languages[code].BaseURL }
func (c *Config) IsDefaultLanguageCurrent() bool {
	return !c.IsMultiLanguage() || c.LanguageCode == c.DefaultLanguageCode()
}
func (e *ErrEnvVarNotSet) Error() string {
	return fmt.Sprintf("env var %q referenced by config but not set", e.VarName)
}
func Interpolate(raw map[string]any) (map[string]any, error) { return interpolateWithEnv(raw, nil) }
func isValidEnvKey(key string) bool                          { return envKeyPattern.MatchString(key) }

func Defaults() *Config {
	return &Config{
		BaseURL: "http://localhost:1313/", PublishDir: "docs", TocDir: "toc", CsvOutputDir: "archive",
		Paginate: 10, Minify: true, HasCJKLang: true, SummaryLen: 120, LanguageCode: "zh-cn",
		Markup:  MarkupConfig{Goldmark: GoldmarkConfig{Renderer: GoldmarkRendererConfig{Unsafe: true}}},
		Sitemap: SitemapConfig{ChangeFreq: "weekly", Filename: "sitemap.xml", Priority: 0.5},
		RSS:     RSSConfig{Limit: 20}, Services: ServicesConfig{RSS: RSSConfig{Limit: 20}},
		Outputs: OutputsConfig{
			Home: []string{"HTML", "RSS", "SearchIndex"}, Page: []string{"HTML"},
			Section: []string{"HTML", "RSS"}, Taxonomy: []string{"HTML", "RSS"}, Term: []string{"HTML", "RSS"},
		},
		AI: AIConfig{LlmsTxt: true, ContentAPI: true, MarkdownMirror: true},
	}
}
func (c *Config) DefaultLanguageCode() string {
	if !c.IsMultiLanguage() {
		return c.LanguageCode
	}
	if _, ok := c.Languages[c.DefaultContentLanguage]; c.DefaultContentLanguage != "" && ok {
		return c.DefaultContentLanguage
	}
	if sorted := c.SortedLanguages(); len(sorted) > 0 {
		return sorted[0].Code
	}
	return ""
}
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
func (c *Config) LanguageName(langCode string) string {
	if name := c.Languages[langCode].LanguageName; name != "" {
		return name
	}
	return langCode
}
func TopSection(urlOrPath string) string {
	s, _, _ := strings.Cut(strings.TrimLeft(stripSchemeHost(urlOrPath), "/"), "/")
	return s
}
func stripSchemeHost(s string) string {
	if _, rest, ok := strings.Cut(s, "://"); ok {
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:]
		}
		return ""
	}
	return s
}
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

func step(err *error, msg string, fn func() error) {
	if *err == nil {
		if e := fn(); e != nil {
			if msg != "" {
				*err = fmt.Errorf("%s: %w", msg, e)
			} else {
				*err = e
			}
		}
	}
}
func Load(sourceDir string) (*Config, error) {
	var (
		dotEnv                  map[string]string
		data, interpolatedBytes []byte
		rawMap, interpolated    map[string]any
		cfg                     = Defaults()
		err                     error
	)
	step(&err, "load .env", func() (e error) { dotEnv, e = parseDotEnv(sourceDir); return })
	step(&err, "read config", func() (e error) { data, e = os.ReadFile(filepath.Join(sourceDir, "huan.yaml")); return })
	step(&err, "parse config (stage 1 raw)", func() error { return yaml.Unmarshal(data, &rawMap) })
	step(&err, "", func() error { return rejectRemovedKeys(rawMap) })
	step(&err, "interpolate config", func() (e error) { interpolated, e = interpolateWithEnv(rawMap, dotEnv); return })
	step(&err, "re-marshal interpolated config", func() (e error) { interpolatedBytes, e = yaml.Marshal(interpolated); return })
	step(&err, "parse config (stage 3 typed)", func() error { return yaml.Unmarshal(interpolatedBytes, cfg) })
	if err != nil {
		return nil, err
	}
	cfg.Services.RSS, cfg.BaseURLTemplate = cfg.RSS, template.URL(cfg.BaseURL)
	return cfg, nil
}
func interpolateWithEnv(raw map[string]any, extra map[string]string) (map[string]any, error) {
	out, err := walkValue(raw, extra)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("interpolate: expected map at root, got %T", out)
	}
	return m, nil
}
func walkMap[K comparable](m map[K]any, extra map[string]string) (map[K]any, error) {
	out := make(map[K]any, len(m))
	for k, sub := range m {
		res, err := walkValue(sub, extra)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", fmt.Sprint(k), err)
		}
		out[k] = res
	}
	return out, nil
}
func walkValue(v any, extra map[string]string) (any, error) {
	switch val := v.(type) {
	case map[string]any:
		return walkMap(val, extra)
	case map[any]any:
		return walkMap(val, extra)
	case []any:
		out := make([]any, len(val))
		for i, sub := range val {
			res, err := walkValue(sub, extra)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = res
		}
		return out, nil
	case string:
		return interpolateString(val, extra)
	}
	return v, nil
}
func interpolateString(s string, extra map[string]string) (string, error) {
	if !envPattern.MatchString(s) {
		return s, nil
	}
	var resolveErr error
	result := envPattern.ReplaceAllStringFunc(s, func(match string) string {
		if resolveErr != nil {
			return match
		}
		varName, defVal, hasDef := strings.Cut(match[2:len(match)-1], ":-")
		val, ok := os.LookupEnv(varName)
		if !ok && extra != nil {
			val, ok = extra[varName]
		}
		if ok && (!hasDef || val != "") {
			return val
		}
		if hasDef {
			return defVal
		}
		resolveErr = &ErrEnvVarNotSet{VarName: varName}
		return match
	})
	if resolveErr != nil {
		return "", resolveErr
	}
	return result, nil
}
func asStringMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if m, ok := v.(map[any]any); ok {
		out := make(map[string]any, len(m))
		for k, sub := range m {
			out[fmt.Sprint(k)] = sub
		}
		return out
	}
	return nil
}
func rejectRemovedKeys(raw map[string]any) error {
	langEntries := asStringMap(raw["languages"])
	for _, code := range slices.Sorted(maps.Keys(langEntries)) {
		for _, key := range slices.Sorted(maps.Keys(asStringMap(langEntries[code]))) {
			if reason, removed := removedLanguageKeys[key]; removed {
				return fmt.Errorf("huan.yaml: languages.%s.%s was removed: %s; delete that line", code, key, reason)
			}
		}
	}
	return nil
}
func parseDotEnv(sourceDir string) (map[string]string, error) {
	f, err := os.Open(filepath.Join(sourceDir, ".env"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	out, sc := map[string]string{}, bufio.NewScanner(f)
	for lineNum := 1; sc.Scan(); lineNum++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf(".env line %d: missing '=' in %q", lineNum, line)
		}
		key, val = strings.TrimSpace(key), stripEnvValueQuotes(strings.TrimSpace(val))
		if !isValidEnvKey(key) {
			return nil, fmt.Errorf(".env line %d: invalid key %q (must match [A-Z_][A-Z0-9_]*)", lineNum, key)
		}
		if _, exists := out[key]; !exists {
			out[key] = val
		}
	}
	return out, sc.Err()
}
func loadDotEnv(sourceDir string) error {
	env, err := parseDotEnv(sourceDir)
	for key, val := range env {
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, val)
		}
	}
	return err
}
func stripEnvValueQuotes(v string) string {
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}
