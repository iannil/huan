package build

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/output"
)

type (
	MultiSiteResult struct {
		PerLanguage   []LanguageBuildResult
		TotalDuration time.Duration
	}
	LanguageBuildResult struct {
		Code   string
		Result *Result
	}
	languageSpec struct {
		code, urlPrefix, stagingDir string
		isDefault                   bool
		opts                        Options
		result                      *Result
		pipe                        *pipeline
	}
)

func BuildMultiSite(opts Options) (*MultiSiteResult, error) {
	result, masterCfg, subs, avail, err := buildMultiSite(opts, opts.Engine != nil)
	if err == nil && opts.Engine != nil {
		opts.Engine.captureMultiLang(masterCfg, opts, subs, avail)
	}
	return result, err
}

func buildMultiSite(opts Options, captureEngines bool) (*MultiSiteResult, *config.Config, []*langSubEngine, map[string]map[string]bool, error) {
	multiStart := time.Now()
	var masterCfg *config.Config
	if err := opts.Timings.Measure("multi", "load config", func() (err error) { masterCfg, err = config.Load(opts.SourceDir); return }); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("load config: %w", err)
	}
	if !masterCfg.IsMultiLanguage() {
		return nil, nil, nil, nil, fmt.Errorf("BuildMultiSite: cfg has no languages: block; use BuildSite for single-language builds")
	}
	if opts.BaseURLOverride != "" {
		masterCfg.BaseURL = opts.BaseURLOverride
	}
	var inputs *buildInputs
	if err := opts.Timings.Measure("multi", "shared input preparation", func() (err error) {
		inputs, err = loadBuildInputsWithCache(opts.SourceDir, masterCfg, opts.Timings, opts.ParseCache)
		return
	}); err != nil {
		return nil, nil, nil, nil, err
	}

	defaultCode, langs := masterCfg.DefaultLanguageCode(), masterCfg.SortedLanguages()
	if i := slices.IndexFunc(langs, func(e config.LanguageEntry) bool { return e.Code == defaultCode }); i > 0 {
		entry := langs[i]
		langs = slices.Insert(slices.Delete(langs, i, i+1), 0, entry)
	}
	specs := make([]languageSpec, 0, len(langs))
	var subs []*langSubEngine
	for _, entry := range langs {
		spec := makeLanguageSpec(opts, masterCfg, entry, defaultCode, inputs.available)
		if captureEngines {
			sub := NewIncrementalEngine(spec.opts)
			spec.opts.Engine = sub
			subs = append(subs, &langSubEngine{spec.code, spec.urlPrefix, spec.opts.StaticRoot, spec.isDefault, sub})
		}
		specs = append(specs, spec)
	}

	result := &MultiSiteResult{}
	var trashWg sync.WaitGroup
	defer trashWg.Wait()
	outIndexPath := ""
	if opts.PersistentSnapDir != "" && masterCfg.ShouldCleanPublishDir() && !sameDir(opts.OutputDir, opts.SourceDir) {
		outIndexPath = filepath.Join(opts.PersistentSnapDir, "outindex.bin")
	}
	var prevOutIdx *output.InPlaceIndex
	if opts.ParallelLanguages && len(specs) > 1 && outIndexPath != "" && fileStatOK(opts.OutputDir) && !snapshot.InProgress(opts.PersistentSnapDir) {
		if idx, ierr := output.ReadInPlaceIndex(outIndexPath); ierr == nil && len(idx.Entries) > 0 {
			prevOutIdx = idx
		}
	}
	if opts.ParallelLanguages && len(specs) > 1 && prevOutIdx != nil {
		if err := opts.Timings.Measure("multi", "parallel in-place language builds", func() error {
			return buildLanguagesInPlace(opts, masterCfg, specs, inputs, prevOutIdx, outIndexPath, multiStart)
		}); err != nil {
			return result, nil, nil, nil, err
		}
	} else if opts.ParallelLanguages && len(specs) > 1 {
		if outIndexPath != "" {
			for i := range specs {
				specs[i].opts.inPlaceRecord = true
				if !specs[i].isDefault {
					specs[i].opts.inPlacePrefix = specs[i].urlPrefix
				}
			}
		}
		if err := opts.Timings.Measure("multi", "parallel language builds", func() error {
			return buildLanguagesParallel(opts, masterCfg, specs, inputs, &trashWg)
		}); err != nil {
			return result, nil, nil, nil, err
		}
		if outIndexPath != "" {
			merged := collectMultiLangInPlace(specs)
			if len(merged) > 0 {
				_ = output.WriteInPlaceIndex(outIndexPath, &output.InPlaceIndex{BuildStartNS: multiStart.UnixNano(), Entries: merged})
			}
		}
	} else {
		if len(specs) > 2 {
			slices.SortStableFunc(specs[1:], func(a, b languageSpec) int {
				return cmp.Or(cmp.Compare(len(a.urlPrefix), len(b.urlPrefix)), cmp.Compare(a.urlPrefix, b.urlPrefix))
			})
		}
		for i := range specs {
			if !specs[i].isDefault && specs[i].urlPrefix == "" {
				return result, nil, nil, nil, fmt.Errorf("language %s: non-default language needs baseURL prefix", specs[i].code)
			}
			p, err := runBuildPipeline(specs[i].opts, inputs)
			if err != nil {
				return result, nil, nil, nil, fmt.Errorf("build language %s: %w", specs[i].code, err)
			}
			specs[i].pipe, specs[i].result = p, p.result
		}
	}
	for _, ls := range subs {
		ls.engine.RebindOutputDir(langOutputDir(opts.OutputDir, ls.isDefault, ls.urlPrefix))
	}
	if opts.PersistentSnapDir != "" && opts.PersistentHeader != nil {
		_ = opts.Timings.Measure("multi", "save persistent state", func() error {
			return saveMultiLangPersistentState(opts, masterCfg, specs, opts.PersistentSnapDir, *opts.PersistentHeader)
		})
	}
	for _, s := range specs {
		result.PerLanguage = append(result.PerLanguage, LanguageBuildResult{s.code, s.result})
	}
	result.TotalDuration = time.Since(multiStart)
	return result, masterCfg, subs, inputs.available, nil
}

func makeLanguageSpec(opts Options, masterCfg *config.Config, entry config.LanguageEntry, defaultCode string, available map[string]map[string]bool) languageSpec {
	code, lang := entry.Code, entry.Lang
	isDefault, urlPrefix := code == defaultCode, strings.Trim(lang.BaseURL, "/")
	langCfg := *masterCfg
	langCfg.Title = cmp.Or(lang.Title, langCfg.Title)
	langCfg.Params.SubTitle = cmp.Or(lang.Params.SubTitle, langCfg.Params.SubTitle)
	langCfg.Params.FooterSlogan = cmp.Or(lang.Params.FooterSlogan, langCfg.Params.FooterSlogan)
	langCfg.Params.Description = cmp.Or(lang.Params.Description, langCfg.Params.Description)
	if len(lang.Params.Keywords) > 0 {
		langCfg.Params.Keywords = lang.Params.Keywords
	}
	langCfg.LanguageCode = cmp.Or(lang.LanguageCode, code)
	if lang.BaseURL != "" {
		langCfg.BaseURL = strings.TrimRight(masterCfg.BaseURL, "/") + "/" + urlPrefix + "/"
	}
	langOpts := opts
	langOpts.Engine, langOpts.BaseURLOverride, langOpts.PersistentSnapDir, langOpts.PersistentHeader = nil, "", "", nil
	langOpts.OutputDir = langOutputDir(opts.OutputDir, isDefault, urlPrefix)
	langOpts.CfgOverride, langOpts.AvailableTranslations = &langCfg, available
	langOpts.StaticExclude, langOpts.StaticRoot = lang.StaticExclude, lang.StaticRoot
	langOpts.CheckStaticParity = true
	langOpts.PageFilter = func(p *content.Page) bool {
		if isDefault {
			return p.Language == "" || p.Language == code
		}
		top, isIndex := config.TopSection(p.RelPath), strings.HasPrefix(filepath.Base(p.RelPath), "_index.")
		switch {
		case slices.Contains(lang.ExcludeSections, top):
			return false
		case slices.Contains(lang.CatalogSections, top):
			return isIndex && p.Language == code
		case slices.Contains(lang.NeutralSections, top):
			return (isIndex && p.Language == code) || (!isIndex && (p.Language == "" || p.Language == defaultCode))
		default:
			return p.Language == code
		}
	}
	return languageSpec{code: code, isDefault: isDefault, urlPrefix: urlPrefix, opts: langOpts}
}

func collectMultiLangInPlace(specs []languageSpec) map[string]output.InPlaceEntry {
	merged := make(map[string]output.InPlaceEntry, 4096)
	for i := range specs {
		if specs[i].pipe == nil || specs[i].pipe.writer == nil {
			continue
		}
		for k, v := range specs[i].pipe.writer.CollectInPlaceEntries() {
			merged[k] = v
		}
	}
	return merged
}

func buildLanguagesInPlace(opts Options, masterCfg *config.Config, specs []languageSpec, inputs *buildInputs, prevIdx *output.InPlaceIndex, outIndexPath string, buildStart time.Time) error {
	_ = snapshot.MarkInProgress(opts.PersistentSnapDir)
	total := opts.MaxWorkers
	if total <= 0 {
		total = runtime.GOMAXPROCS(0)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(specs))
	for i := range specs {
		if !specs[i].isDefault && specs[i].urlPrefix == "" {
			return fmt.Errorf("language %s: non-default language needs baseURL prefix", specs[i].code)
		}
		specs[i].opts.OutputDir = langOutputDir(opts.OutputDir, specs[i].isDefault, specs[i].urlPrefix)
		specs[i].opts.MaxWorkers = total
		specs[i].opts.inPlacePrev = prevIdx
		if !specs[i].isDefault {
			specs[i].opts.inPlacePrefix = specs[i].urlPrefix
		}
		specs[i].opts.inPlaceRecord = true
		specs[i].opts.inPlaceSkip = true
		specs[i].opts.inPlaceNoClean = true
		wg.Go(func() {
			p, err := runBuildPipeline(specs[i].opts, inputs)
			if p != nil {
				specs[i].pipe, specs[i].result = p, p.result
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("build language %s: %w", specs[i].code, err)
		}
	}
	merged := collectMultiLangInPlace(specs)
	if err := output.RemoveStaleInPlace(opts.OutputDir, prevIdx.Entries, merged); err != nil {
		return fmt.Errorf("remove stale in-place outputs: %w", err)
	}
	if err := output.WriteInPlaceIndex(outIndexPath, &output.InPlaceIndex{BuildStartNS: buildStart.UnixNano(), Entries: merged}); err != nil {
		return err
	}
	_ = snapshot.ClearInProgress(opts.PersistentSnapDir)
	return nil
}

func buildLanguagesParallel(opts Options, masterCfg *config.Config, specs []languageSpec, inputs *buildInputs, trashWg *sync.WaitGroup) error {
	stagingRoot, err := os.MkdirTemp(filepath.Dir(opts.OutputDir), ".huan-multi-*")
	if err != nil {
		return fmt.Errorf("create multi-language staging: %w", err)
	}
	defer os.RemoveAll(stagingRoot)
	total := opts.MaxWorkers
	if total <= 0 {
		total = runtime.GOMAXPROCS(0)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(specs))
	for i := range specs {
		name := cmp.Or(strings.NewReplacer("/", "_", "\\", "_").Replace(specs[i].code), "default")
		stageDir := filepath.Join(stagingRoot, name)
		specs[i].opts.OutputDir, specs[i].opts.MaxWorkers, specs[i].stagingDir = stageDir, total, stageDir
		wg.Go(func() {
			p, err := runBuildPipeline(specs[i].opts, inputs)
			if p != nil {
				specs[i].pipe, specs[i].result = p, p.result
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("build language %s: %w", specs[i].code, err)
		}
	}
	return mergeStagedLanguageOutputsAsync(opts.OutputDir, opts.SourceDir, masterCfg.ShouldCleanPublishDir(), opts.DetachTrashCleanup, specs, trashWg)
}

func mergeStagedLanguageOutputs(finalDir, sourceDir string, cleanPublishDir bool, staged []languageSpec) error {
	var wg sync.WaitGroup
	err := mergeStagedLanguageOutputsAsync(finalDir, sourceDir, cleanPublishDir, false, staged, &wg)
	wg.Wait()
	return err
}

func mergeStagedLanguageOutputsAsync(finalDir, sourceDir string, cleanPublishDir, detachTrash bool, staged []languageSpec, trashWg *sync.WaitGroup) error {
	var trash string
	if cleanPublishDir && !sameDir(finalDir, sourceDir) {
		if _, err := os.Stat(finalDir); err == nil {
			cand := fmt.Sprintf("%s.trash-%d", strings.TrimRight(finalDir, string(filepath.Separator)), time.Now().UnixNano())
			if rerr := os.Rename(finalDir, cand); rerr == nil {
				trash = cand
			} else if rerr := os.RemoveAll(finalDir); rerr != nil {
				return fmt.Errorf("remove previous publish dir: %w", rerr)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat previous publish dir: %w", err)
		}
	}
	rollback := func(err error) error {
		if trash != "" {
			_ = os.RemoveAll(finalDir)
			_ = os.Rename(trash, finalDir)
		}
		return err
	}
	defIdx := slices.IndexFunc(staged, func(s languageSpec) bool { return s.isDefault })
	if defIdx < 0 {
		return rollback(fmt.Errorf("merge staged outputs: missing default language"))
	}
	if err := promoteStagedDir(staged[defIdx].stagingDir, finalDir); err != nil {
		return rollback(fmt.Errorf("merge language %s: %w", staged[defIdx].code, err))
	}
	for i, s := range staged {
		if i == defIdx {
			continue
		}
		if s.urlPrefix == "" {
			return rollback(fmt.Errorf("language %s: non-default language needs baseURL prefix for parallel merge", s.code))
		}
		if err := promoteStagedDir(s.stagingDir, filepath.Join(finalDir, filepath.FromSlash(s.urlPrefix))); err != nil {
			return rollback(fmt.Errorf("merge language %s: %w", s.code, err))
		}
	}
	if trash != "" {
		if detachTrash && detachRemoveDir(trash) {
			return nil
		}
		workers := min(max(runtime.GOMAXPROCS(0), 1), 12)
		if trashWg != nil {
			trashWg.Go(func() { removeDirParallel(trash, workers) })
		} else {
			removeDirParallel(trash, workers)
		}
	}
	return nil
}

func promoteStagedDir(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		if os.Rename(src, dest) == nil {
			return nil
		}
	} else if err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func SummarizeMultiSite(r *MultiSiteResult) string {
	if r == nil || len(r.PerLanguage) == 0 {
		return "no languages built"
	}
	parts := make([]string, 0, len(r.PerLanguage))
	for _, lb := range r.PerLanguage {
		if lb.Result == nil {
			parts = append(parts, lb.Code+"=?")
		} else {
			parts = append(parts, fmt.Sprintf("%s=%d pages", lb.Code, lb.Result.PagesRendered))
		}
	}
	return fmt.Sprintf("built %d languages: %s (%s)", len(r.PerLanguage), strings.Join(parts, " "), r.TotalDuration.Round(time.Millisecond))
}
