package admin

import "github.com/iannil/huan/internal/plugin"

type (
	// ContentItem is the API response for a single content file.
	ContentItem struct {
		Title       string   `json:"title"`
		RelPath     string   `json:"relPath"`
		FilePath    string   `json:"filePath"`
		Section     string   `json:"section"`
		Kind        string   `json:"kind"`
		Draft       bool     `json:"draft"`
		Hidden      bool     `json:"hidden"`
		Date        string   `json:"date"`
		Tags        []string `json:"tags"`
		Description string   `json:"description"`
		Slug        string   `json:"slug"`
		Language    string   `json:"language"`
		URL         string   `json:"url"`
	}
	// ContentDetail is the full detail response for a single content file.
	ContentDetail struct {
		ContentItem
		RawContent  string                 `json:"rawContent"`
		Frontmatter map[string]interface{} `json:"frontmatter"`
	}
	// ContentListResponse wraps the content listing.
	ContentListResponse struct {
		Sections map[string][]ContentItem `json:"sections"`
		Tree     []*TreeNode              `json:"tree"`
		Total    int                      `json:"total"`
	}
	// StatusResponse holds site overview stats for the dashboard.
	StatusResponse struct {
		Title            string         `json:"title"`
		BaseURL          string         `json:"baseURL"`
		ServeURL         string         `json:"serveURL"`
		Version          string         `json:"version"`
		Total            int            `json:"total"`
		Published        int            `json:"published"`
		Drafts           int            `json:"drafts"`
		Sections         int            `json:"sections"`
		Languages        []string       `json:"languages"`
		MediaCount       int            `json:"mediaCount"`
		SectionBreakdown map[string]int `json:"sectionBreakdown"`
		RecentContent    []ContentItem  `json:"recentContent,omitempty"`
	}
	// CreateContentRequest is the API body for creating a new content file.
	CreateContentRequest struct {
		Section  string `json:"section"`
		Filename string `json:"filename"`
		Title    string `json:"title"`
		Draft    bool   `json:"draft"`
	}
	// UpdateContentRequest is the API body for updating a content file.
	UpdateContentRequest struct {
		Frontmatter map[string]interface{} `json:"frontmatter"`
		RawContent  string                 `json:"rawContent"`
	}
	// TreeNode represents a node in the content directory tree.
	TreeNode struct {
		Name     string      `json:"name"`
		Path     string      `json:"path"`
		Type     string      `json:"type"`
		Count    int         `json:"count"`
		Children []*TreeNode `json:"children"`
	}
	// LanguageInfo represents a single language version of a content file.
	LanguageInfo struct {
		Language string `json:"language"`
		RelPath  string `json:"relPath"`
		Title    string `json:"title"`
		Draft    bool   `json:"draft"`
	}
	// SiblingResponse wraps the sibling language versions for a content file.
	SiblingResponse struct {
		Current  string         `json:"current"`
		Siblings []LanguageInfo `json:"siblings"`
	}
	// PluginManageRequest is the API body for plugin load/unload/reload operations.
	PluginManageRequest struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	// PluginManageResponse wraps the plugin management API response.
	PluginManageResponse struct {
		Status string             `json:"status"`
		Plugin *plugin.PluginInfo `json:"plugin,omitempty"`
	}
	// APIError represents a JSON error response.
	APIError struct {
		Error string `json:"error"`
	}
	// ThemeListResponse wraps the theme listing API response.
	ThemeListResponse struct {
		Themes []ThemeInfo `json:"themes"`
		Active string      `json:"active"`
	}
	// ThemeInfo describes a single theme plugin for the admin API.
	ThemeInfo struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Author      string `json:"author"`
		Description string `json:"description"`
		Active      bool   `json:"active"`
		Templates   int    `json:"templates"`
		Funcs       int    `json:"funcs"`
	}
	// SiteSettings holds the site config fields manageable from the admin UI.
	SiteSettings struct {
		Title       string         `json:"title" yaml:"title"`
		EnableEmoji bool           `json:"enableEmoji" yaml:"enableEmoji"`
		Minify      bool           `json:"minify" yaml:"minify"`
		Paginate    int            `json:"paginate" yaml:"paginate"`
		SummaryLen  int            `json:"summaryLength" yaml:"summaryLength"`
		Params      ParamsSettings `json:"params" yaml:"params"`
	}
	// ParamsSettings holds the nested params fields manageable from the admin UI.
	ParamsSettings struct {
		SubTitle        string `json:"subTitle" yaml:"subTitle"`
		FooterSlogan    string `json:"footerSlogan" yaml:"footerSlogan"`
		Description     string `json:"description" yaml:"description"`
		Copyrights      string `json:"copyrights" yaml:"copyrights"`
		GoogleAnalytics string `json:"googleAnalytics" yaml:"googleAnalytics"`
		CDNURL          string `json:"cdnURL" yaml:"cdnURL"`
		EnableMathJax   bool   `json:"enableMathJax" yaml:"enableMathJax"`
		EnableSummary   bool   `json:"enableSummary" yaml:"enableSummary"`
	}
)
