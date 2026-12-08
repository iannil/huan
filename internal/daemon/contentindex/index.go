package contentindex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Item is a single content entry returned by the query API.
type Item struct {
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Section     string   `json:"section"`
	Date        string   `json:"date"`
	Description string   `json:"description,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// ContentIndex is the daemon's thread-safe in-memory content query index.
type ContentIndex struct {
	mu      sync.RWMutex
	items   []Item
	baseURL string
}

// NewContentIndex creates an empty ContentIndex.
func NewContentIndex(baseURL string) *ContentIndex { return &ContentIndex{baseURL: baseURL} }

// LoadFromDir loads all section JSON files from <outputDir>/api/*.json.
func (ci *ContentIndex) LoadFromDir(outputDir string) error {
	apiDir := filepath.Join(outputDir, "api")
	entries, err := os.ReadDir(apiDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("contentindex: read %s: %w", apiDir, err)
	}
	var items []Item
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(apiDir, entry.Name()))
		if err != nil {
			fmt.Fprintf(os.Stderr, "huan: contentindex: read %s: %v\n", entry.Name(), err)
			continue
		}
		var batch []Item
		if err := json.Unmarshal(data, &batch); err != nil {
			fmt.Fprintf(os.Stderr, "huan: contentindex: parse %s: %v\n", entry.Name(), err)
			continue
		}
		section := strings.TrimSuffix(entry.Name(), ".json")
		for i := range batch {
			batch[i].URL = ci.toRelative(batch[i].URL)
			batch[i].Section = section
		}
		items = append(items, batch...)
	}
	ci.mu.Lock()
	ci.items = items
	ci.mu.Unlock()
	return nil
}

// Len returns the number of indexed items.
func (ci *ContentIndex) Len() int {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	return len(ci.items)
}

// GetByURL returns the item matching the given relative URL.
func (ci *ContentIndex) GetByURL(url string) (Item, bool) {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	for _, it := range ci.items {
		if it.URL == url {
			return it, true
		}
	}
	return Item{}, false
}

func (ci *ContentIndex) toRelative(absURL string) string {
	rel := strings.TrimPrefix(absURL, ci.baseURL)
	if !strings.HasPrefix(rel, "/") {
		return "/" + rel
	}
	return rel
}

// Filter controls a ContentIndex.Query invocation.
type Filter struct {
	Section string
	Tag     string
	Query   string
	Page    int
	Limit   int
	Sort    string
}

// Result is a paginated query response.
type Result struct {
	Data  []Item `json:"data"`
	Total int    `json:"total"`
	Page  int    `json:"page"`
	Limit int    `json:"limit"`
}

// Query returns a paginated, filtered, date-descending slice of items.
func (ci *ContentIndex) Query(f Filter) Result {
	f.Page = min(max(f.Page, 1), 100000)
	if f.Limit < 1 {
		f.Limit = 10
	} else if f.Limit > 50 {
		f.Limit = 50
	}

	ci.mu.RLock()
	defer ci.mu.RUnlock()
	var matched []Item
	q := strings.ToLower(f.Query)
	for _, it := range ci.items {
		if f.Section != "" && it.Section != f.Section {
			continue
		}
		if f.Tag != "" && !slices.Contains(it.Tags, f.Tag) {
			continue
		}
		if q != "" && !containsLower(it.Title, q) && !containsLower(it.Summary, q) && !containsLower(it.Description, q) {
			continue
		}
		matched = append(matched, it)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Date > matched[j].Date })

	total := len(matched)
	start := (f.Page - 1) * f.Limit
	if start < 0 || start > total {
		start = total
	}
	end := min(start+f.Limit, total)
	data := []Item{}
	if start < end {
		data = matched[start:end]
	}
	return Result{Data: data, Total: total, Page: f.Page, Limit: f.Limit}
}

// Tags returns a map of tag to page count.
func (ci *ContentIndex) Tags() map[string]int {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	out := map[string]int{}
	for _, it := range ci.items {
		for _, tag := range it.Tags {
			out[tag]++
		}
	}
	return out
}

// Sections returns a map of section to page count.
func (ci *ContentIndex) Sections() map[string]int {
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	out := map[string]int{}
	for _, it := range ci.items {
		out[it.Section]++
	}
	return out
}

func containsLower(s, lower string) bool { return strings.Contains(strings.ToLower(s), lower) }

type Handler struct{ index *ContentIndex }

func NewHandler(index *ContentIndex) *Handler { return &Handler{index: index} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, errBody("method not allowed"))
		return
	}
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v1"), "/")
	switch {
	case p == "pages":
		q := r.URL.Query()
		if utf8.RuneCountInString(q.Get("q")) > 200 {
			writeJSON(w, http.StatusBadRequest, errBody("query too long"))
			return
		}
		f := Filter{Section: q.Get("section"), Tag: q.Get("tag"), Query: q.Get("q"), Sort: q.Get("sort")}
		f.Page, _ = strconv.Atoi(q.Get("page"))
		f.Limit, _ = strconv.Atoi(q.Get("limit"))
		writeJSON(w, http.StatusOK, h.index.Query(f))
	case strings.HasPrefix(p, "pages/"):
		u := "/" + strings.TrimPrefix(strings.TrimPrefix(p, "pages/"), "/")
		if item, ok := h.index.GetByURL(u); ok {
			writeJSON(w, http.StatusOK, item)
		} else {
			writeJSON(w, http.StatusNotFound, errBody("not found"))
		}
	case p == "tags":
		writeJSON(w, http.StatusOK, h.index.Tags())
	case p == "sections":
		writeJSON(w, http.StatusOK, h.index.Sections())
	default:
		writeJSON(w, http.StatusNotFound, errBody("not found"))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errBody(msg string) map[string]string { return map[string]string{"error": msg} }
