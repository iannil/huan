package content

import (
	"encoding/json"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/iannil/huan/internal/config"
)

// Page represents a single content page.
type Page struct {
	Title         string                   `yaml:"title"`
	Date          string                   `yaml:"date"`
	PublishDate   string                   `yaml:"publishDate"`
	ExpiryDate    string                   `yaml:"expiryDate"`
	Lastmod       string                   `yaml:"lastmod"`
	Draft         bool                     `yaml:"draft"`
	Hidden        bool                     `yaml:"hidden"`
	Type          string                   `yaml:"type"`
	Slug          string                   `yaml:"slug"`
	Tags          []string                 `yaml:"tags"`
	Keywords      []string                 `yaml:"keywords"`
	Description   string                   `yaml:"description"`
	Author        string                   `yaml:"author"`
	Image         string                   `yaml:"image"`
	FeaturedImage string                   `yaml:"featured_image"`
	Build         config.BuildConfig       `yaml:"build"`
	Cascade       config.CascadeConfig     `yaml:"cascade"`
	Sitemap       config.SitemapPageConfig `yaml:"sitemap"`

	FilePath, RelPath, URL, Section, Kind, Language, Plain, RawContent string
	Content, Summary                                                   template.HTML
	WordCount, ReadingTime, Weight                                     int
	DateParsed, PublishDateParsed, ExpiryDateParsed, LastmodParsed     time.Time
	Version                                                            uint64
	Parent                                                             *Page
	Pages, RegularPages, RegularPagesRecursive, Sections               []*Page
}

// IsHome returns true for the root index page.
func (p *Page) IsHome() bool { return p.Kind == "home" }

// IsPage returns true for regular content pages.
func (p *Page) IsPage() bool { return p.Kind == "page" }

// IsSection returns true for section index pages.
func (p *Page) IsSection() bool { return p.Kind == "section" }

// IsDefaultLanguage reports whether p belongs to defaultCode or has no explicit language suffix.
func (p *Page) IsDefaultLanguage(defaultCode string) bool {
	return p.Language == "" || p.Language == defaultCode
}

// Site holds all site-wide data.
type Site struct {
	Title, BaseURL, Language string
	Params, Data             map[string]interface{}
	Menus                    map[string][]config.MenuItem
	Pages, RegularPages      []*Page
	Taxonomies               map[string]Taxonomy
	Config                   *config.Config
	Sections                 map[string]*Page
	TaxonomyOriginalCase     map[string]map[string]string
}

// Taxonomy maps a tag name to its pages.
type Taxonomy map[string][]*Page

// LoadDataFiles loads all .yaml/.yml/.json files from dataDir as a nested map.
func LoadDataFiles(dataDir string) (map[string]interface{}, error) {
	result := make(map[string]interface{})
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return nil, fmt.Errorf("read data dir: %w", err)
	}
	for _, entry := range entries {
		fullPath := filepath.Join(dataDir, entry.Name())
		if entry.IsDir() {
			sub, err := LoadDataFiles(fullPath)
			if err != nil {
				return nil, err
			}
			result[entry.Name()] = sub
			continue
		}
		ext := filepath.Ext(entry.Name())
		if ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", fullPath, err)
		}
		var val interface{}
		if ext == ".json" {
			err = json.Unmarshal(data, &val)
		} else {
			err = yaml.Unmarshal(data, &val)
			val = convertYAMLToMap(val)
		}
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", fullPath, err)
		}
		result[strings.TrimSuffix(entry.Name(), ext)] = val
	}
	return result, nil
}

func convertYAMLToMap(v interface{}) interface{} {
	switch val := v.(type) {
	case map[interface{}]interface{}:
		m := make(map[string]interface{}, len(val))
		for k, item := range val {
			m[fmt.Sprintf("%v", k)] = convertYAMLToMap(item)
		}
		return m
	case []interface{}:
		for i, item := range val {
			val[i] = convertYAMLToMap(item)
		}
		return val
	default:
		return v
	}
}
