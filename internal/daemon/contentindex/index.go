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

type (
	Item struct {
		Title       string   `json:"title"`
		URL         string   `json:"url"`
		Section     string   `json:"section"`
		Date        string   `json:"date"`
		Description string   `json:"description,omitempty"`
		Summary     string   `json:"summary,omitempty"`
		Tags        []string `json:"tags,omitempty"`
	}
	ContentIndex struct {
		mu      sync.RWMutex
		items   []Item
		baseURL string
	}
	Filter struct {
		Section, Tag, Query, Sort string
		Page, Limit               int
	}
	Result struct {
		Data  []Item `json:"data"`
		Total int    `json:"total"`
		Page  int    `json:"page"`
		Limit int    `json:"limit"`
	}
	Handler struct{ index *ContentIndex }
)

func NewContentIndex(baseURL string) *ContentIndex { return &ContentIndex{baseURL: baseURL} }
func NewHandler(index *ContentIndex) *Handler      { return &Handler{index: index} }
func (ci *ContentIndex) setItems(items []Item)     { ci.mu.Lock(); ci.items = items; ci.mu.Unlock() }
func (ci *ContentIndex) snapshot() []Item          { ci.mu.RLock(); defer ci.mu.RUnlock(); return ci.items }
func (ci *ContentIndex) Len() int                  { return len(ci.snapshot()) }

func (ci *ContentIndex) LoadFromDir(outputDir string) error {
	apiDir := filepath.Join(outputDir, "api")
	entries, err := os.ReadDir(apiDir)
	if err != nil {
		if os.IsNotExist(err) {
			ci.setItems(nil)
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
		var batch []Item
		if err != nil || json.Unmarshal(data, &batch) != nil {
			fmt.Fprintf(os.Stderr, "huan: contentindex: skip %s\n", entry.Name())
			continue
		}
		section := strings.TrimSuffix(entry.Name(), ".json")
		for i := range batch {
			batch[i].URL, batch[i].Section = ci.toRelative(batch[i].URL), section
		}
		items = append(items, batch...)
	}
	ci.setItems(items)
	return nil
}
func (ci *ContentIndex) GetByURL(url string) (Item, bool) {
	for _, it := range ci.snapshot() {
		if it.URL == url {
			return it, true
		}
	}
	return Item{}, false
}
func (ci *ContentIndex) toRelative(absURL string) string {
	rel := absURL
	if ci.baseURL != "" {
		rel = strings.TrimPrefix(absURL, ci.baseURL)
	} else if idx := strings.Index(absURL, "://"); idx >= 0 {
		if slash := strings.Index(absURL[idx+3:], "/"); slash >= 0 {
			rel = absURL[idx+3+slash:]
		}
	}
	if !strings.HasPrefix(rel, "/") {
		return "/" + rel
	}
	return rel
}
func (ci *ContentIndex) Query(f Filter) Result {
	f.Page = min(max(f.Page, 1), 100000)
	if f.Limit < 1 {
		f.Limit = 10
	} else if f.Limit > 50 {
		f.Limit = 50
	}
	var matched []Item
	q := strings.ToLower(f.Query)
	for _, it := range ci.snapshot() {
		if (f.Section != "" && it.Section != f.Section) || (f.Tag != "" && !slices.Contains(it.Tags, f.Tag)) {
			continue
		}
		if q != "" && !containsLower(it.Title, q) && !containsLower(it.Summary, q) && !containsLower(it.Description, q) {
			continue
		}
		matched = append(matched, it)
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Date > matched[j].Date })
	total := len(matched)
	start := min(max((f.Page-1)*f.Limit, 0), total)
	end := min(start+f.Limit, total)
	data := []Item{}
	if start < end {
		data = matched[start:end]
	}
	return Result{data, total, f.Page, f.Limit}
}
func (ci *ContentIndex) Tags() map[string]int {
	out := map[string]int{}
	for _, it := range ci.snapshot() {
		for _, tag := range it.Tags {
			out[tag]++
		}
	}
	return out
}
func (ci *ContentIndex) Sections() map[string]int {
	out := map[string]int{}
	for _, it := range ci.snapshot() {
		out[it.Section]++
	}
	return out
}
func containsLower(s, lower string) bool { return strings.Contains(strings.ToLower(s), lower) }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v1"), "/")
	switch {
	case p == "pages":
		q := r.URL.Query()
		if utf8.RuneCountInString(q.Get("q")) > 200 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query too long"})
			return
		}
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		writeJSON(w, http.StatusOK, h.index.Query(Filter{q.Get("section"), q.Get("tag"), q.Get("q"), q.Get("sort"), page, limit}))
	case strings.HasPrefix(p, "pages/"):
		if item, ok := h.index.GetByURL("/" + strings.TrimPrefix(strings.TrimPrefix(p, "pages/"), "/")); ok {
			writeJSON(w, http.StatusOK, item)
		} else {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	case p == "tags":
		writeJSON(w, http.StatusOK, h.index.Tags())
	case p == "sections":
		writeJSON(w, http.StatusOK, h.index.Sections())
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
