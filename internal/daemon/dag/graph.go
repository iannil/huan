package dag

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/iannil/huan/internal/content"
)

// Node represents a single page in the dependency graph.
type Node struct {
	PagePath   string   `json:"page_path"`
	SourceFile string   `json:"source_file"`
	Kind       string   `json:"kind"`
	DependsOn  []string `json:"depends_on"`
	DependedBy []string `json:"depended_by"`
}

// DependencyGraph tracks page-page dependencies for incremental rebuilds.
type DependencyGraph struct {
	mu      sync.RWMutex
	nodes   map[string]*Node
	sources map[string]string
}

// NewDependencyGraph creates an empty dependency graph.
func NewDependencyGraph() *DependencyGraph {
	return &DependencyGraph{nodes: make(map[string]*Node), sources: make(map[string]string)}
}

// BuildFromSite constructs the dependency graph from a fully built site.
func (dg *DependencyGraph) BuildFromSite(site *content.Site) {
	dg.mu.Lock()
	defer dg.mu.Unlock()
	dg.nodes, dg.sources = make(map[string]*Node), make(map[string]string)

	articlesBySection := make(map[string][]string)
	articlesByTag := make(map[string][]string)
	var sectionURLs, termURLs []string

	for _, pg := range site.Pages {
		dg.nodes[pg.URL] = &Node{
			PagePath: pg.URL, SourceFile: pg.RelPath, Kind: pg.Kind,
			DependsOn: []string{}, DependedBy: []string{},
		}
		if pg.RelPath != "" {
			dg.sources[pg.RelPath] = pg.URL
		}
		switch pg.Kind {
		case "page":
			if pg.Section != "" {
				articlesBySection[pg.Section] = append(articlesBySection[pg.Section], pg.URL)
			}
			for _, tag := range pg.Tags {
				articlesByTag[tag] = append(articlesByTag[tag], pg.URL)
			}
		case "section":
			sectionURLs = append(sectionURLs, pg.URL)
		case "term":
			termURLs = append(termURLs, pg.URL)
		}
	}

	for _, pg := range site.Pages {
		node := dg.nodes[pg.URL]
		if node == nil {
			continue
		}
		switch pg.Kind {
		case "section":
			node.DependsOn = append(node.DependsOn, articlesBySection[pg.Section]...)
		case "home":
			node.DependsOn = append(node.DependsOn, sectionURLs...)
		case "term":
			if tag := extractTermFromURL(pg.URL); tag != "" {
				node.DependsOn = append(node.DependsOn, articlesByTag[tag]...)
			}
		case "taxonomy":
			node.DependsOn = append(node.DependsOn, termURLs...)
		}
	}

	for _, node := range dg.nodes {
		for _, dep := range node.DependsOn {
			if target, ok := dg.nodes[dep]; ok {
				target.DependedBy = append(target.DependedBy, node.PagePath)
			}
		}
	}
}

func extractTermFromURL(url string) string {
	s, ok := strings.CutPrefix(url, "/tags/")
	if !ok {
		return ""
	}
	term, ok := strings.CutSuffix(s, "/")
	if !ok {
		return ""
	}
	return term
}

// AffectedBy returns all page paths affected by changedSourceFiles via reverse BFS.
func (dg *DependencyGraph) AffectedBy(changedSourceFiles []string) []string {
	dg.mu.RLock()
	defer dg.mu.RUnlock()
	visited := make(map[string]bool)
	var queue []string
	enqueue := func(p string) {
		if !visited[p] {
			visited[p] = true
			queue = append(queue, p)
		}
	}
	for _, sf := range changedSourceFiles {
		if p, ok := dg.sources[sf]; ok {
			enqueue(p)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if node, ok := dg.nodes[cur]; ok {
			for _, dep := range node.DependedBy {
				enqueue(dep)
			}
		}
	}
	res := make([]string, 0, len(visited))
	for p := range visited {
		res = append(res, p)
	}
	return res
}

// Serialize encodes the graph to JSON bytes.
func (dg *DependencyGraph) Serialize() ([]byte, error) {
	dg.mu.RLock()
	defer dg.mu.RUnlock()
	return json.Marshal(map[string]any{"nodes": dg.nodes, "sources": dg.sources})
}

// Deserialize decodes JSON bytes into the graph.
func (dg *DependencyGraph) Deserialize(data []byte) error {
	dg.mu.Lock()
	defer dg.mu.Unlock()
	var raw struct {
		Nodes   map[string]*Node  `json:"nodes"`
		Sources map[string]string `json:"sources"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("dag deserialize: %w", err)
	}
	if raw.Nodes == nil {
		raw.Nodes = make(map[string]*Node)
	}
	if raw.Sources == nil {
		raw.Sources = make(map[string]string)
	}
	dg.nodes, dg.sources = raw.Nodes, raw.Sources
	return nil
}

// NodeCount returns the number of nodes in the graph.
func (dg *DependencyGraph) NodeCount() int {
	dg.mu.RLock()
	defer dg.mu.RUnlock()
	return len(dg.nodes)
}

// PagePathFromSource maps a source file relative path to its page URL.
func (dg *DependencyGraph) PagePathFromSource(sourceFile string) (string, bool) {
	dg.mu.RLock()
	defer dg.mu.RUnlock()
	p, ok := dg.sources[sourceFile]
	return p, ok
}

// SourceFromPagePath maps a page URL back to its relative source file path.
func (dg *DependencyGraph) SourceFromPagePath(pagePath string) (string, bool) {
	dg.mu.RLock()
	defer dg.mu.RUnlock()
	node, ok := dg.nodes[pagePath]
	if !ok || node.SourceFile == "" {
		return "", false
	}
	return node.SourceFile, true
}

// OrderByDependency orders pagePaths with dependencies before dependents, stably deduplicating known paths.
func (dg *DependencyGraph) OrderByDependency(pagePaths []string) []string {
	dg.mu.RLock()
	defer dg.mu.RUnlock()

	known, unknown := make([]string, 0, len(pagePaths)), []string{}
	inSet := make(map[string]bool, len(pagePaths))
	for _, p := range pagePaths {
		if _, ok := dg.nodes[p]; !ok {
			unknown = append(unknown, p)
		} else if !inSet[p] {
			inSet[p] = true
			known = append(known, p)
		}
	}

	depsInSet := make(map[string][]string, len(known))
	for _, p := range known {
		for _, dep := range dg.nodes[p].DependsOn {
			if inSet[dep] {
				depsInSet[p] = append(depsInSet[p], dep)
			}
		}
	}

	rendered := make(map[string]bool, len(known))
	result := make([]string, 0, len(pagePaths))
	for len(result) < len(known) {
		progress := false
		for _, p := range known {
			if rendered[p] {
				continue
			}
			ready := true
			for _, dep := range depsInSet[p] {
				if !rendered[dep] {
					ready = false
					break
				}
			}
			if ready {
				result = append(result, p)
				rendered[p], progress = true, true
			}
		}
		if !progress {
			for _, p := range known {
				if !rendered[p] {
					result = append(result, p)
					rendered[p] = true
				}
			}
		}
	}
	return append(result, unknown...)
}
