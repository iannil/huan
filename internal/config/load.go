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
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	envPattern          = regexp.MustCompile(`\$\{([A-Z_][A-Z0-9_]*)(?::-([^}]*))?\}`)
	removedLanguageKeys = map[string]string{
		"skipProjectStatic": "every language output must carry its own copy of static/, because canonify prefixes root-relative asset URLs (/css/... -> /<lang>/css/...) with the language base; skipping the copy published English pages with missing stylesheets",
	}
)

// ErrEnvVarNotSet is returned when a ${VAR} reference cannot be resolved.
type ErrEnvVarNotSet struct{ VarName string }

func (e *ErrEnvVarNotSet) Error() string {
	return fmt.Sprintf("env var %q referenced by config but not set", e.VarName)
}

// Load reads .env (if present) and parses huan.yaml with strict ${VAR} interpolation.
func Load(sourceDir string) (*Config, error) {
	if err := loadDotEnv(sourceDir); err != nil {
		return nil, fmt.Errorf("load .env: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(sourceDir, "huan.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var rawMap map[string]any
	if err := yaml.Unmarshal(data, &rawMap); err != nil {
		return nil, fmt.Errorf("parse config (stage 1 raw): %w", err)
	}
	if err := rejectRemovedKeys(rawMap); err != nil {
		return nil, err
	}
	interpolated, err := Interpolate(rawMap)
	if err != nil {
		return nil, fmt.Errorf("interpolate config: %w", err)
	}
	interpolatedBytes, err := yaml.Marshal(interpolated)
	if err != nil {
		return nil, fmt.Errorf("re-marshal interpolated config: %w", err)
	}
	cfg := Defaults()
	if err := yaml.Unmarshal(interpolatedBytes, cfg); err != nil {
		return nil, fmt.Errorf("parse config (stage 3 typed): %w", err)
	}
	cfg.Services.RSS = cfg.RSS
	cfg.BaseURLTemplate = template.URL(cfg.BaseURL)
	return cfg, nil
}

// Interpolate replaces ${VAR} and ${VAR:-default} in string leaves of raw.
func Interpolate(raw map[string]any) (map[string]any, error) {
	out, err := walkValue(raw)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("interpolate: expected map at root, got %T", out)
	}
	return m, nil
}

func walkValue(v any) (any, error) {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, sub := range val {
			res, err := walkValue(sub)
			if err != nil {
				return nil, fmt.Errorf("key %q: %w", k, err)
			}
			out[k] = res
		}
		return out, nil
	case map[any]any:
		out := make(map[any]any, len(val))
		for k, sub := range val {
			res, err := walkValue(sub)
			if err != nil {
				return nil, fmt.Errorf("key %q: %w", fmt.Sprint(k), err)
			}
			out[k] = res
		}
		return out, nil
	case []any:
		out := make([]any, len(val))
		for i, sub := range val {
			res, err := walkValue(sub)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = res
		}
		return out, nil
	case string:
		return interpolateString(val)
	default:
		return v, nil
	}
}

func interpolateString(s string) (string, error) {
	if !envPattern.MatchString(s) {
		return s, nil
	}
	var resolveErr error
	result := envPattern.ReplaceAllStringFunc(s, func(match string) string {
		if resolveErr != nil {
			return match
		}
		varName, defVal, hasDef := strings.Cut(match[2:len(match)-1], ":-")
		if val, ok := os.LookupEnv(varName); ok && (!hasDef || val != "") {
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

func rejectRemovedKeys(raw map[string]any) error {
	languages, ok := raw["languages"].(map[string]any)
	if !ok {
		return nil
	}
	for _, code := range slices.Sorted(maps.Keys(languages)) {
		entry, ok := languages[code].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			if reason, removed := removedLanguageKeys[key]; removed {
				return fmt.Errorf("huan.yaml: languages.%s.%s was removed: %s; delete that line", code, key, reason)
			}
		}
	}
	return nil
}

func loadDotEnv(sourceDir string) error {
	f, err := os.Open(filepath.Join(sourceDir, ".env"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for lineNum := 1; sc.Scan(); lineNum++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf(".env line %d: missing '=' in %q", lineNum, line)
		}
		key, val = strings.TrimSpace(key), stripEnvValueQuotes(strings.TrimSpace(val))
		if !isValidEnvKey(key) {
			return fmt.Errorf(".env line %d: invalid key %q (must match [A-Z_][A-Z0-9_]*)", lineNum, key)
		}
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, val)
		}
	}
	return sc.Err()
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		upper, digit := r >= 'A' && r <= 'Z', r >= '0' && r <= '9'
		if (i == 0 && !upper && r != '_') || (i > 0 && !upper && !digit && r != '_') {
			return false
		}
	}
	return true
}

func stripEnvValueQuotes(v string) string {
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}
