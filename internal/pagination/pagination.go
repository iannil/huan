// Package pagination implements Hugo-style page pagination.
package pagination

import (
	"fmt"
	"strings"

	"github.com/iannil/huan/internal/content"
)

// Pager represents a single page of paginated results.
type Pager struct {
	PageNumber int
	PageURL    string
	Pages      []*content.Page
	TotalPages int
	TotalItems int
	HasPrev    bool
	HasNext    bool
	Prev       *Pager
	Next       *Pager
	First      *Pager
	Last       *Pager
	PagerSize  int
	sectionURL string
}

// URL returns the URL for this pager (sectionURL for page 1, .../page/N/ otherwise).
func (p *Pager) URL() string {
	if p.PageNumber == 1 {
		return p.sectionURL
	}
	return strings.TrimRight(p.sectionURL, "/") + fmt.Sprintf("/page/%d/", p.PageNumber)
}

// Paginate splits pages into linked Pagers of size pageSize (default 10).
func Paginate(pages []*content.Page, pageSize int, sectionURL string) []*Pager {
	if pageSize <= 0 {
		pageSize = 10
	}
	totalPages := max((len(pages)+pageSize-1)/pageSize, 1)
	pagers := make([]*Pager, totalPages)
	for i := range totalPages {
		start := i * pageSize
		pagers[i] = &Pager{
			PageNumber: i + 1,
			Pages:      pages[start:min(start+pageSize, len(pages))],
			TotalPages: totalPages,
			TotalItems: len(pages),
			PagerSize:  pageSize,
			sectionURL: sectionURL,
		}
	}
	for i, p := range pagers {
		if i > 0 {
			p.HasPrev, p.Prev = true, pagers[i-1]
		}
		if i < totalPages-1 {
			p.HasNext, p.Next = true, pagers[i+1]
		}
		p.First, p.Last = pagers[0], pagers[totalPages-1]
	}
	return pagers
}

// First returns the first pager or nil if empty.
func First(pagers []*Pager) *Pager {
	if len(pagers) == 0 {
		return nil
	}
	return pagers[0]
}
