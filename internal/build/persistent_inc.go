package build

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/output"
	"github.com/iannil/huan/internal/shortcode"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

const (
	persistentMagic      = "HUANIS10"
	persistentFileName   = "incstate.bin"
	persistentRacyNS     = 2_000_000_000
	maxPersistentChanged = 16
	pageMetaBytes        = 80
)

const (
	pfHasSearch uint8 = 1 << iota
	pfListBodyMetrics
	pfHasStatic
)

type (
	fileStamp struct {
		Rel         string
		Size, ModNS int64    // Size == -1 marks a directory entry
		Hash        [16]byte `json:",omitempty"`
	}
	pageMeta struct {
		Size, ModNS               int64
		Raw, Topo, Summary, Plain [16]byte
	}
	persistedStatic struct {
		fileStamp
		Dest string `json:",omitempty"`
		Hash [16]byte
	}
	persistentMeta struct {
		Header                                      snapshot.Header
		BuildStartNS, OutputRootMod, NextTransition int64
		Flags                                       uint8
		BaseURL                                     string
		Langs                                       []string                   `json:",omitempty"`
		AbsentDeps                                  []string                   `json:",omitempty"`
		AvailTrans                                  map[string]map[string]bool `json:",omitempty"`
		Watch, ContentDirs                          []fileStamp
		Statics                                     []persistedStatic
	}
	persistentState struct {
		persistentMeta
		PageMeta []pageMeta
		PageStrs []string // 4 per page: Rel, URL, Section, TmplName
	}
)

func hash128(b []byte) (out [16]byte) { sum := sha256.Sum256(b); copy(out[:], sum[:16]); return }

func ReadPersistentHeader(snapDir string) (*snapshot.Header, error) {
	if snapDir == "" {
		return nil, os.ErrNotExist
	}
	st, err := readPersistentState(filepath.Join(snapDir, persistentFileName))
	if err != nil {
		return nil, err
	}
	return &st.Header, nil
}

func pageTopoHash(p *content.Page) [16]byte {
	return hash128(fmt.Appendf(nil, "%s|%s|%s|%s|%s|%d|%v|%s|%s|%v|%s|%s|%s|%s|%v|%v|%v|%q|%q",
		p.Title, p.Description, p.Slug, p.Date, p.Lastmod, p.Weight, p.Draft,
		p.PublishDate, p.ExpiryDate, p.Hidden, p.Author, p.Image, p.FeaturedImage, p.Type,
		p.Build, p.Cascade, p.Sitemap, p.Tags, p.Keywords))
}

func persistentEligible(opts Options, cfg *config.Config) string {
	if cfg == nil {
		return "no_cfg"
	}
	if !cfg.ShouldCleanPublishDir() {
		return "clean_disabled"
	}
	var th theme.ThemeHooks
	if opts.ThemeManager != nil {
		th, _ = opts.ThemeManager.Active().(theme.ThemeHooks)
	}
	return incrementalDisableReason(opts, th)
}

func langStateFile(code string) string {
	safe := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(code)
	return "incstate-" + cmp.Or(safe, "default") + ".bin"
}

type sharedStaticScan struct {
	watchDirs  []fileStamp
	files      []fileStamp
	hashes     [][16]byte
	valid      []bool
	hasSymlink bool
}

func scanSharedStatics(srcAbs string, racyCutoff int64, workers int, preDirs, preFiles []fileStamp) *sharedStaticScan {
	staticAbs := filepath.Join(srcAbs, "static")
	watchDirs, files := preDirs, preFiles
	hasSym := false
	if len(watchDirs) == 0 && len(files) == 0 {
		if walkStamps(srcAbs, staticAbs, &watchDirs, nil, false) {
			hasSym = true
		}
		if len(watchDirs) == 0 {
			return &sharedStaticScan{hasSymlink: hasSym}
		}
		if walkStamps(staticAbs, staticAbs, nil, &files, false) {
			hasSym = true
		}
	} else {
		// Check if pre-scanned static dir contains any symlinks (fail-closed).
		_ = filepath.WalkDir(staticAbs, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type()&os.ModeSymlink != 0 {
				hasSym = true
				return filepath.SkipAll
			}
			return nil
		})
	}
	if hasSym {
		return &sharedStaticScan{hasSymlink: true}
	}
	if len(watchDirs) == 0 {
		return &sharedStaticScan{}
	}
	hashes := make([][16]byte, len(files))
	valid := make([]bool, len(files))
	runWorkers(len(files), min(max(workers, 1), 8), func(i int) {
		sf := files[i]
		if sf.ModNS < racyCutoff {
			valid[i] = true
			return
		}
		if _, _, h, ok := readRegularAndHash(filepath.Join(staticAbs, filepath.FromSlash(sf.Rel))); ok {
			hashes[i], valid[i] = h, true
		}
	})
	return &sharedStaticScan{watchDirs: watchDirs, files: files, hashes: hashes, valid: valid}
}

func saveMultiLangPersistentState(opts Options, masterCfg *config.Config, specs []languageSpec, snapDir string, hdr snapshot.Header) error {
	if snapDir == "" || persistentEligible(opts, masterCfg) != "" {
		return nil
	}
	langs := make([]string, 0, len(specs))
	var racyCutoff int64
	var preDirs, preFiles []fileStamp
	for i := range specs {
		p := specs[i].pipe
		if p == nil || p.result.Errors > 0 || p.writer.Failures() > 0 {
			return nil
		}
		if p.inputs != nil && len(preDirs) == 0 {
			preDirs, preFiles = p.inputs.staticDirs, p.inputs.staticFiles
		}
		if c := p.now.UnixNano() - persistentRacyNS; racyCutoff == 0 || c < racyCutoff {
			racyCutoff = c
		}
		langs = append(langs, specs[i].code)
	}
	shared := scanSharedStatics(canonicalAbs(opts.SourceDir), racyCutoff, runtime.GOMAXPROCS(0), preDirs, preFiles)
	if shared.hasSymlink {
		_ = os.Remove(filepath.Join(snapDir, persistentFileName))
		return nil
	}
	errs := make([]error, len(specs))
	saved := make([]bool, len(specs))
	var wg sync.WaitGroup
	for i := range specs {
		p := specs[i].pipe
		p.opts.OutputDir = langOutputDir(opts.OutputDir, specs[i].isDefault, specs[i].urlPrefix)
		lp := filepath.Join(snapDir, langStateFile(specs[i].code))
		wg.Go(func() {
			errs[i] = savePersistentStateFileWithStatics(p, lp, hdr, shared)
			saved[i] = errs[i] == nil && fileStatOK(lp)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return err
		}
		if !saved[i] {
			_ = os.Remove(filepath.Join(snapDir, persistentFileName))
			return nil
		}
	}
	return writePersistentState(filepath.Join(snapDir, persistentFileName), &persistentState{
		persistentMeta: persistentMeta{Header: hdr, BaseURL: masterCfg.BaseURL, Langs: langs},
	})
}

func savePersistentState(p *pipeline, snapDir string, hdr snapshot.Header) error {
	if p == nil || snapDir == "" || p.cfg == nil || p.cfg.IsMultiLanguage() {
		return nil
	}
	return savePersistentStateFileWithStatics(p, filepath.Join(snapDir, persistentFileName), hdr, nil)
}

func savePersistentStateFile(p *pipeline, statePath string, hdr snapshot.Header) error {
	return savePersistentStateFileWithStatics(p, statePath, hdr, nil)
}

func savePersistentStateFileWithStatics(p *pipeline, statePath string, hdr snapshot.Header, shared *sharedStaticScan) error {
	if p == nil || statePath == "" || p.result.Errors > 0 || p.writer.Failures() > 0 || persistentEligible(p.opts, p.cfg) != "" {
		return nil
	}
	outInfo, err := os.Stat(p.opts.OutputDir)
	if err != nil {
		return nil
	}
	srcAbs := canonicalAbs(p.opts.SourceDir)
	themeName := DetectThemeName(srcAbs)
	tmplDeps, listBody := analyzeTemplateDeps(p.tmpls)
	st := &persistentState{persistentMeta: persistentMeta{
		Header: hdr, BuildStartNS: p.now.UnixNano(),
		OutputRootMod: outInfo.ModTime().UnixNano(), BaseURL: p.cfg.BaseURL,
		AvailTrans: p.opts.AvailableTranslations,
	}}
	if p.tmpls.Lookup("_default/index.searchindex.json") != nil {
		st.Flags |= pfHasSearch
	}
	if listBody {
		st.Flags |= pfListBodyMetrics
	}
	if cfgInfo, lerr := os.Lstat(filepath.Join(srcAbs, "huan.yaml")); lerr == nil && cfgInfo.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(statePath)
		return nil
	}
	if fi, _, h, ok := readRegularAndHash(filepath.Join(srcAbs, "huan.yaml")); ok {
		st.Watch = append(st.Watch, fileStamp{"huan.yaml", fi.Size(), fi.ModTime().UnixNano(), h})
	} else {
		st.AbsentDeps = append(st.AbsentDeps, "huan.yaml")
	}
	themesDir := filepath.Join(srcAbs, "themes")
	if tfi, terr := os.Lstat(themesDir); terr == nil {
		if tfi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(statePath)
			return nil
		}
		if tfi.IsDir() {
			st.Watch = append(st.Watch, fileStamp{"themes", -1, tfi.ModTime().UnixNano(), dirEntriesHash(themesDir)})
		}
	} else {
		st.AbsentDeps = append(st.AbsentDeps, "themes")
	}
	depRoots := []string{"layouts", "i18n", "data"}
	if themeName != "" {
		depRoots = append(depRoots,
			filepath.Join("themes", themeName, "layouts"),
			filepath.Join("themes", themeName, "i18n"),
			filepath.Join("themes", themeName, "static"),
		)
	}
	for _, sub := range depRoots {
		full := filepath.Join(srcAbs, sub)
		if !fileStatOK(full) {
			st.AbsentDeps = append(st.AbsentDeps, filepath.ToSlash(sub))
			continue
		}
		if walkStamps(srcAbs, full, &st.Watch, &st.Watch, true) {
			_ = os.Remove(statePath)
			return nil
		}
	}
	contentAbs := filepath.Join(srcAbs, "content")
	if walkStamps(contentAbs, contentAbs, &st.ContentDirs, nil, false) {
		_ = os.Remove(statePath)
		return nil
	}
	type pageEntry struct {
		ok   bool
		meta pageMeta
		strs [4]string
		next int64
	}
	rawContentDir := filepath.Join(p.opts.SourceDir, "content")
	entries := make([]pageEntry, len(p.site.Pages))
	runWorkers(len(p.site.Pages), min(p.workerCount(), 8), func(i int) {
		pg := p.site.Pages[i]
		if pg.FilePath == "" {
			return
		}
		var nextNS int64
		if !p.opts.IncludeFuture && !pg.PublishDateParsed.IsZero() && pg.PublishDateParsed.After(p.now) {
			nextNS = pg.PublishDateParsed.UnixNano()
		}
		if !p.opts.IncludeExpired && !pg.ExpiryDateParsed.IsZero() && !pg.ExpiryDateParsed.Before(p.now) {
			if exp := pg.ExpiryDateParsed.UnixNano(); nextNS == 0 || exp < nextNS {
				nextNS = exp
			}
		}
		fi, err := os.Lstat(pg.FilePath)
		if err != nil || !fi.Mode().IsRegular() {
			return
		}
		var rawHash [16]byte
		if pg.RawFileBytes != nil && fi.Size() == int64(len(pg.RawFileBytes)) {
			rawHash = hash128(pg.RawFileBytes)
		} else {
			data, rerr := os.ReadFile(pg.FilePath)
			if rerr != nil {
				return
			}
			rawHash = hash128(data)
		}
		rel, err := filepath.Rel(rawContentDir, pg.FilePath)
		if err != nil || strings.HasPrefix(rel, "..") {
			rel, err = filepath.Rel(contentAbs, canonicalAbs(pg.FilePath))
		}
		if err != nil {
			return
		}
		tm := ResolveTemplateName(p.tmpls, pg)
		if pg.Kind != "page" || tmplDeps[tm] != depNone {
			tm = ""
		}
		entries[i] = pageEntry{
			ok: true,
			meta: pageMeta{
				fi.Size(), fi.ModTime().UnixNano(), rawHash, pageTopoHash(pg),
				hash128([]byte(pg.Summary)), hash128([]byte(pg.Plain)),
			},
			strs: [4]string{filepath.ToSlash(rel), pg.URL, pg.Section, tm},
			next: nextNS,
		}
	})
	st.PageMeta = make([]pageMeta, 0, len(entries))
	st.PageStrs = make([]string, 0, len(entries)*4)
	for i := range entries {
		if !entries[i].ok {
			continue
		}
		if n := entries[i].next; n > 0 && (st.NextTransition == 0 || n < st.NextTransition) {
			st.NextTransition = n
		}
		st.PageMeta = append(st.PageMeta, entries[i].meta)
		st.PageStrs = append(st.PageStrs, entries[i].strs[0], entries[i].strs[1], entries[i].strs[2], entries[i].strs[3])
	}
	if shared == nil {
		shared = scanSharedStatics(srcAbs, p.now.UnixNano()-persistentRacyNS, p.workerCount(), nil, nil)
	}
	if shared.hasSymlink {
		_ = os.Remove(statePath)
		return nil
	}
	if len(shared.watchDirs) > 0 {
		st.Watch = append(st.Watch, shared.watchDirs...)
		st.Flags |= pfHasStatic
		excludes := append([]string{}, p.opts.StaticExclude...)
		rootPrefix := ""
		if p.opts.StaticRoot != "" {
			rootPrefix = strings.Trim(filepath.ToSlash(p.opts.StaticRoot), "/") + "/"
			excludes = append(excludes, rootPrefix)
		}
		byDest := make(map[string]persistedStatic, len(shared.files))
		for i, sf := range shared.files {
			if !shared.valid[i] || slices.ContainsFunc(excludes, func(ex string) bool { return ex != "" && strings.HasPrefix(sf.Rel, ex) }) {
				continue
			}
			byDest[sf.Rel] = persistedStatic{fileStamp: sf, Hash: shared.hashes[i]}
		}
		if rootPrefix != "" {
			for i, sf := range shared.files {
				if !shared.valid[i] {
					continue
				}
				if dest, ok := strings.CutPrefix(sf.Rel, rootPrefix); ok && dest != "" {
					byDest[dest] = persistedStatic{fileStamp: sf, Dest: dest, Hash: shared.hashes[i]}
				}
			}
		}
		st.Statics = make([]persistedStatic, 0, len(byDest))
		for _, ps := range byDest {
			st.Statics = append(st.Statics, ps)
		}
		slices.SortFunc(st.Statics, func(a, b persistedStatic) int { return cmp.Compare(a.Rel, b.Rel) })
	}
	return writePersistentState(statePath, st)
}

func dirEntriesHash(dir string) [16]byte {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return [16]byte{}
	}
	var buf []byte
	for _, e := range entries {
		buf = append(buf, e.Name()...)
		buf = append(buf, 0)
	}
	return hash128(buf)
}

func walkStamps(baseAbs, dirAbs string, dirs, files *[]fileStamp, hashFiles bool) (hasSymlink bool) {
	_ = filepath.WalkDir(dirAbs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			hasSymlink = true
			return filepath.SkipAll
		}
		if (d.IsDir() && dirs == nil) || (!d.IsDir() && files == nil) {
			return nil
		}
		fi, err := d.Info()
		rel, rerr := filepath.Rel(baseAbs, path)
		if err != nil || rerr != nil {
			return nil
		}
		if d.IsDir() {
			*dirs = append(*dirs, fileStamp{Rel: filepath.ToSlash(rel), Size: -1, ModNS: fi.ModTime().UnixNano(), Hash: dirEntriesHash(path)})
		} else if fi.Mode().IsRegular() {
			var h [16]byte
			if hashFiles {
				if data, derr := os.ReadFile(path); derr == nil {
					h = hash128(data)
				}
			}
			*files = append(*files, fileStamp{Rel: filepath.ToSlash(rel), Size: fi.Size(), ModNS: fi.ModTime().UnixNano(), Hash: h})
		}
		return nil
	})
	return hasSymlink
}

type (
	stagedItem struct {
		idx  int
		pg   *content.Page
		data []byte
	}
	stagedLang struct {
		opts         Options
		cfg          *config.Config
		statePath    string
		st           *persistentState
		multiLang    bool
		validPages   []stagedItem
		validStatics []stagedItem
	}
)

// PeekPersistentPlugins returns the plugin identities recorded in the previous
// Stage-3 state header without loading any .so plugins.
func PeekPersistentPlugins(snapDir string) ([]snapshot.PluginID, bool) {
	if snapDir == "" || snapshot.InProgress(snapDir) {
		return nil, false
	}
	st, err := readPersistentState(filepath.Join(snapDir, persistentFileName))
	if err != nil {
		return nil, false
	}
	return st.Header.Plugins, true
}

func TryPersistentIncremental(opts Options, snapDir string, hdr snapshot.Header) (bool, IncrementalRebuildResult, error) {
	start := time.Now()
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	stage3Err := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		return true, IncrementalRebuildResult{Mode: "stage3", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}
	statePath := filepath.Join(snapDir, persistentFileName)
	if snapDir == "" || !fileStatOK(statePath) {
		return fallback("no_state")
	}
	unlock, locked, err := snapshot.LockDir(snapDir)
	if err != nil || !locked {
		return fallback("locked")
	}
	defer unlock()
	st, err := readPersistentState(statePath)
	if snapshot.InProgress(snapDir) || err != nil || snapshot.Decide(&snapshot.Snapshot{Header: st.Header}, nil, hdr, snapshot.Blockers{}, false, true) != "" {
		return fallback("stale_state")
	}
	cfg := opts.CfgOverride
	if cfg == nil {
		if cfg, err = config.Load(opts.SourceDir); err != nil {
			return fallback("config_error")
		}
	} else if opts.BaseURLOverride != "" {
		cp := *cfg
		cfg = &cp
	}
	if opts.BaseURLOverride != "" {
		cfg.BaseURL = opts.BaseURLOverride
	}
	if r := persistentEligible(opts, cfg); r != "" || cfg.BaseURL != st.BaseURL {
		return fallback(r + "ineligible")
	}
	srcAbs := canonicalAbs(opts.SourceDir)
	contentAbs, staticAbs := filepath.Join(srcAbs, "content"), filepath.Join(srcAbs, "static")

	var targets []*stagedLang
	if cfg.IsMultiLanguage() {
		defaultCode, langs := cfg.DefaultLanguageCode(), cfg.SortedLanguages()
		if i := slices.IndexFunc(langs, func(e config.LanguageEntry) bool { return e.Code == defaultCode }); i > 0 {
			entry := langs[i]
			langs = slices.Insert(slices.Delete(langs, i, i+1), 0, entry)
		}
		if len(st.Langs) != len(langs) {
			return fallback("langs_changed")
		}
		for i, entry := range langs {
			if st.Langs[i] != entry.Code {
				return fallback("langs_changed")
			}
			spec := makeLanguageSpec(opts, cfg, entry, defaultCode, nil)
			lp := filepath.Join(snapDir, langStateFile(entry.Code))
			lst, err := readPersistentState(lp)
			if err != nil || snapshot.Decide(&snapshot.Snapshot{Header: lst.Header}, nil, hdr, snapshot.Blockers{}, false, true) != "" || lst.BaseURL != spec.opts.CfgOverride.BaseURL {
				return fallback("lang_state_stale")
			}
			targets = append(targets, &stagedLang{opts: spec.opts, cfg: spec.opts.CfgOverride, statePath: lp, st: lst, multiLang: true})
		}
	} else {
		if len(st.Langs) != 0 {
			return fallback("langs_changed")
		}
		targets = []*stagedLang{{opts: opts, cfg: cfg, statePath: statePath, st: st}}
	}

	var knownFiles map[string]bool
	if len(targets) > 1 {
		knownFiles = make(map[string]bool)
		for _, t := range targets {
			for i := 0; i < len(t.st.PageStrs); i += 4 {
				knownFiles[t.st.PageStrs[i]] = true
			}
		}
	}
	// Phase 1: read-only validation and staging across all languages before any output write.
	totalChanges := 0
	for i, t := range targets {
		if t.st.NextTransition > 0 && start.UnixNano() >= t.st.NextTransition {
			return fallback("publish_window_crossed")
		}
		if outInfo, err := os.Stat(t.opts.OutputDir); err != nil || !outInfo.IsDir() || outInfo.ModTime().UnixNano() != t.st.OutputRootMod {
			return fallback("output_changed")
		}
		if i == 0 && (!verifyWatchAndContentDirs(srcAbs, contentAbs, t.st, knownFiles) || (t.st.Flags&pfHasStatic == 0 && fileStatOK(staticAbs))) {
			return fallback("dir_or_dep_changed")
		}
		reason, perr := stagePersistentLang(t, contentAbs, staticAbs)
		if perr != nil {
			return stage3Err(perr, nil, nil)
		}
		if reason != "" {
			return fallback(reason)
		}
		if len(targets) > 1 && strictI18nEnabled() && len(t.validPages) > 0 {
			return fallback("strict_i18n")
		}
		totalChanges += len(t.validPages) + len(t.validStatics)
	}
	if totalChanges == 0 {
		return true, IncrementalRebuildResult{Mode: "stage3-noop", Duration: time.Since(start)}, nil
	}
	if opts.EnsurePlugins != nil && opts.PluginRegistry == nil {
		reg, tm := opts.EnsurePlugins()
		opts.PluginRegistry, opts.ThemeManager = reg, tm
		for _, t := range targets {
			t.opts.PluginRegistry, t.opts.ThemeManager = reg, tm
		}
		if r := persistentEligible(opts, cfg); r != "" {
			return fallback(r + "ineligible")
		}
	}

	// Phase 2: apply staged writes and persist updated state.
	var written, affectedURLs []string
	anyCommitted := false
	for _, t := range targets {
		if len(t.validPages) == 0 && len(t.validStatics) == 0 {
			continue
		}
		w, urls, fb, cerr := commitPersistentLang(t, srcAbs, snapDir, start)
		if fb != "" {
			if anyCommitted {
				_ = snapshot.MarkInProgress(snapDir)
			}
			return fallback(fb)
		}
		written, affectedURLs = append(written, w...), append(affectedURLs, urls...)
		if cerr != nil {
			if anyCommitted || len(w) > 0 {
				_ = snapshot.MarkInProgress(snapDir)
			}
			return stage3Err(cerr, written, affectedURLs)
		}
		anyCommitted = true
	}
	return true, IncrementalRebuildResult{Mode: "stage3", WrittenFiles: written, AffectedURLs: affectedURLs, Duration: time.Since(start)}, nil
}

func stagePersistentLang(t *stagedLang, contentAbs, staticAbs string) (string, error) {
	st, cfg := t.st, t.cfg
	racyCutoff := st.BuildStartNS - persistentRacyNS
	changedPages, missingPage := scanModified(contentAbs, len(st.PageMeta), func(i int) fileStamp {
		return fileStamp{Rel: st.PageStrs[i*4], Size: st.PageMeta[i].Size, ModNS: st.PageMeta[i].ModNS}
	}, racyCutoff)
	changedStatics, missingStatic := scanModified(staticAbs, len(st.Statics), func(i int) fileStamp { return st.Statics[i].fileStamp }, racyCutoff)
	if missingPage || missingStatic || len(changedPages) > maxPersistentChanged {
		return "files_changed_or_missing", nil
	}
	if len(changedPages) > 0 {
		staticDest := make(map[string]bool, len(st.Statics))
		for _, sf := range st.Statics {
			staticDest[cmp.Or(sf.Dest, sf.Rel)] = true
		}
		scReg, md := shortcode.NewRegistry(), markdown.NewRenderer(&cfg.Markup)
		if t.opts.ThemeManager != nil {
			if sp, ok := t.opts.ThemeManager.Active().(theme.ShortcodeProvider); ok {
				for name, h := range sp.Shortcodes() {
					scReg.Register(name, func(ctx *shortcode.Context) (string, error) {
						return h(pkgplugin.ShortcodeContext{Params: ctx.Params, Inner: ctx.Inner})
					})
				}
			}
		}
		for _, idx := range changedPages {
			pm, ps := &st.PageMeta[idx], st.PageStrs[idx*4:idx*4+4]
			abs := filepath.Join(contentAbs, filepath.FromSlash(ps[0]))
			fi, data, rawHash, ok := readRegularAndHash(abs)
			if !ok {
				return "page_unreadable", nil
			}
			pm.Size, pm.ModNS = fi.Size(), fi.ModTime().UnixNano()
			if rawHash == pm.Raw {
				continue
			}
			if ps[3] == "" {
				return "page_has_site_or_parent_dep", nil
			}
			newPg, err := content.LoadPageFromFrontmatterData(data, ps[0])
			if err != nil {
				return "", err
			}
			newPg.FilePath, newPg.Kind, newPg.URL, newPg.Section = abs, "page", ps[1], ps[2]
			if pageTopoHash(newPg) != pm.Topo {
				return "metadata_changed", nil
			}
			if staticDest[strings.TrimPrefix(output.URLToFilePath(ps[1], ""), "/")] {
				return "static_shadow", nil
			}
			if err := renderMarkdownFields(newPg, scReg, md, nil); err != nil {
				return "", err
			}
			if hash128([]byte(newPg.Summary)) != pm.Summary || (hash128([]byte(newPg.Plain)) != pm.Plain && st.Flags&(pfHasSearch|pfListBodyMetrics) != 0) {
				return "summary_or_plain_changed", nil
			}
			pm.Raw = rawHash
			t.validPages = append(t.validPages, stagedItem{idx, newPg, data})
		}
	}
	for _, idx := range changedStatics {
		ps := &st.Statics[idx]
		fi, data, h, ok := readRegularAndHash(filepath.Join(staticAbs, filepath.FromSlash(ps.Rel)))
		if !ok {
			return "static_unreadable", nil
		}
		ps.Size, ps.ModNS = fi.Size(), fi.ModTime().UnixNano()
		if h != ps.Hash {
			ps.Hash = h
			t.validStatics = append(t.validStatics, stagedItem{idx: idx, data: data})
		}
	}
	return "", nil
}

func commitPersistentLang(t *stagedLang, srcAbs, snapDir string, start time.Time) (written, affectedURLs []string, fb string, err error) {
	opts, cfg, st := t.opts, t.cfg, t.st
	var refs *assetRefs
	var onRewrite func(string)
	if !assetCheckDisabled() {
		refs = newAssetRefs()
		onRewrite = refs.record
	}
	mutated := false
	markMutatedErr := func(fb string, err error) ([]string, []string, string, error) {
		if mutated {
			_ = snapshot.MarkInProgress(snapDir)
		}
		return written, affectedURLs, fb, err
	}
	writer := newConfiguredWriter(opts.OutputDir, cfg, opts.MinifyOverride, onRewrite)
	if len(t.validPages) > 0 {
		tmpls, terr := tmpl.LoadAllTemplates(srcAbs, cfg.BaseURL, opts.ThemeManager)
		if terr != nil {
			return markMutatedErr("template_load_error", nil)
		}
		langCode := ""
		if t.multiLang {
			langCode = cfg.LanguageCode
		}
		renderer := tmpl.NewRenderer(tmpls, tmpl.FuncMapWithI18n(cfg.BaseURL, loadI18nBundleFrom(srcAbs, DetectThemeName(srcAbs), langCode, t.multiLang)))
		minSite, _ := content.BuildTree(nil, cfg, "")
		minSite.Data, _ = content.LoadDataFiles(filepath.Join(srcAbs, "data"))
		siteCtx, now := tmpl.NewSiteContext(minSite, cfg), time.Now()
		siteCtx.AvailableTranslations = st.AvailTrans
		for _, vp := range t.validPages {
			if !pagePublishable(vp.pg, opts.IncludeDrafts, opts.IncludeFuture, opts.IncludeExpired, now) || vp.pg.Build.Render == "never" {
				continue
			}
			outs, rerr := renderLeafOutputs(renderer, writer, opts, cfg, st.PageStrs[vp.idx*4+3], tmpl.NewContext(vp.pg, siteCtx, cfg), vp.pg, vp.data)
			if len(outs) > 0 {
				mutated = true
			}
			if rerr != nil {
				return markMutatedErr("", rerr)
			}
			written, affectedURLs = append(written, outs...), append(affectedURLs, vp.pg.URL)
			if cfg.AI.ContentAPI && !vp.pg.Draft && vp.pg.Section != "" && vp.pg.Build.List != "never" {
				apiRel := "api/" + vp.pg.Section + ".json"
				patched, ok := patchSectionAPIFile(filepath.Join(opts.OutputDir, filepath.FromSlash(apiRel)), vp.pg, cfg)
				if !ok {
					mutated = true
					return markMutatedErr("content_api_patch_miss", nil)
				}
				mutated = true
				if werr := writer.WriteBytesPath(apiRel, patched); werr != nil {
					return markMutatedErr("", werr)
				}
				written = append(written, apiRel)
			}
		}
	}
	for _, vs := range t.validStatics {
		dest := cmp.Or(st.Statics[vs.idx].Dest, st.Statics[vs.idx].Rel)
		mutated = true
		if werr := writer.WriteBytesPath(dest, vs.data); werr != nil {
			return markMutatedErr("", werr)
		}
		written = append(written, dest)
	}
	if cerr := runIncrementalPostChecks(opts, written, refs); cerr != nil {
		mutated = true
		return markMutatedErr("", cerr)
	}
	if fi, serr := os.Stat(opts.OutputDir); serr == nil {
		st.OutputRootMod = fi.ModTime().UnixNano()
	}
	st.BuildStartNS = start.UnixNano()
	_ = writePersistentState(t.statePath, st)
	return written, affectedURLs, "", nil
}

func readRegularAndHash(abs string) (os.FileInfo, []byte, [16]byte, bool) {
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, [16]byte{}, false
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, [16]byte{}, false
	}
	return fi, data, hash128(data), true
}

func patchSectionAPIFile(path string, pg *content.Page, cfg *config.Config) ([]byte, bool) {
	data, err := os.ReadFile(path)
	urlJSON, jerr := json.Marshal(cfg.BaseURL + strings.TrimPrefix(pg.URL, "/"))
	if err != nil || jerr != nil {
		return nil, false
	}
	idx := bytes.Index(data, append([]byte("\n    \"url\": "), urlJSON...))
	if idx < 0 {
		return nil, false
	}
	objStart, endRel := bytes.LastIndex(data[:idx], []byte("\n  {\n")), bytes.Index(data[idx:], []byte("\n  }"))
	itemBytes, err := marshalIndentedAPIItem(pg, cfg)
	if objStart < 0 || endRel < 0 || err != nil {
		return nil, false
	}
	out := make([]byte, 0, len(data)+len(itemBytes))
	out = append(append(append(out, data[:objStart+1]...), "  "...), itemBytes...)
	return append(out, data[idx+endRel+4:]...), true
}

func joinRel(root, rel string) string {
	if rel == "." {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

func verifyWatchAndContentDirs(srcAbs, contentAbs string, st *persistentState, knownFiles map[string]bool) bool {
	for _, rel := range st.AbsentDeps {
		if fileStatOK(joinRel(srcAbs, rel)) {
			return false
		}
	}
	racyCutoff := st.BuildStartNS - persistentRacyNS
	for _, w := range st.Watch {
		p := joinRel(srcAbs, w.Rel)
		if w.Size < 0 {
			fi, err := os.Lstat(p)
			if err != nil || !fi.IsDir() || fi.ModTime().UnixNano() != w.ModNS {
				return false
			}
			if fi.ModTime().UnixNano() >= racyCutoff && dirEntriesHash(p) != w.Hash {
				return false
			}
		} else {
			fi, err := os.Lstat(p)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() != w.Size || fi.ModTime().UnixNano() != w.ModNS {
				return false
			}
			if fi.ModTime().UnixNano() >= racyCutoff {
				if data, rerr := os.ReadFile(p); rerr != nil || hash128(data) != w.Hash {
					return false
				}
			}
		}
	}
	var dirty []string
	for _, d := range st.ContentDirs {
		fi, err := os.Lstat(joinRel(contentAbs, d.Rel))
		if err != nil || !fi.IsDir() {
			return false
		}
		if fi.ModTime().UnixNano() != d.ModNS || fi.ModTime().UnixNano() >= racyCutoff {
			dirty = append(dirty, d.Rel)
		}
	}
	if len(dirty) == 0 {
		return true
	}
	if knownFiles == nil {
		knownFiles = make(map[string]bool, len(st.PageStrs)/4)
		for i := 0; i < len(st.PageStrs); i += 4 {
			knownFiles[st.PageStrs[i]] = true
		}
	}
	knownDirs := make(map[string]bool, len(st.ContentDirs))
	for _, d := range st.ContentDirs {
		knownDirs[d.Rel] = true
	}
	for _, relDir := range dirty {
		entries, err := os.ReadDir(joinRel(contentAbs, relDir))
		if err != nil {
			return false
		}
		for _, e := range entries {
			if name := e.Name(); !strings.HasPrefix(name, ".") {
				childRel := name
				if relDir != "." {
					childRel = relDir + "/" + name
				}
				if (e.IsDir() && !knownDirs[childRel]) || (!e.IsDir() && strings.HasSuffix(name, ".md") && !knownFiles[childRel]) {
					return false
				}
			}
		}
	}
	return true
}

func scanModified(rootAbs string, n int, at func(int) fileStamp, racyCutoff int64) ([]int, bool) {
	if n == 0 {
		return nil, false
	}
	workers := 1
	if n > 64 {
		workers = min(max(runtime.GOMAXPROCS(0), 1), 16, n)
	}
	chunk, prefix := (n+workers-1)/workers, rootAbs+string(filepath.Separator)
	parts, missing := make([][]int, workers), make([]bool, workers)
	var wg sync.WaitGroup
	for w := range workers {
		if lo, hi := w*chunk, min((w+1)*chunk, n); lo < hi {
			wg.Go(func() {
				for i := lo; i < hi; i++ {
					s := at(i)
					full := prefix + s.Rel
					if filepath.Separator != '/' {
						full = filepath.Join(rootAbs, filepath.FromSlash(s.Rel))
					}
					fi, err := os.Lstat(full)
					if err != nil || !fi.Mode().IsRegular() {
						missing[w] = true
						return
					}
					if mod := fi.ModTime().UnixNano(); fi.Size() != s.Size || mod != s.ModNS || mod >= racyCutoff {
						parts[w] = append(parts[w], i)
					}
				}
			})
		}
	}
	wg.Wait()
	var changed []int
	for w := range workers {
		if missing[w] {
			return nil, true
		}
		changed = append(changed, parts[w]...)
	}
	slices.Sort(changed)
	return changed, false
}

func writePersistentState(path string, st *persistentState) error {
	metaJSON, err := json.Marshal(&st.persistentMeta)
	if err != nil {
		return err
	}
	pageStrs := strings.Join(st.PageStrs, "\x00")
	var metaRaw []byte
	if len(st.PageMeta) > 0 {
		metaRaw = unsafe.Slice((*byte)(unsafe.Pointer(&st.PageMeta[0])), len(st.PageMeta)*pageMetaBytes)
	}
	b := make([]byte, 0, 20+len(metaJSON)+len(metaRaw)+len(pageStrs))
	b = binary.LittleEndian.AppendUint32(append(b, persistentMagic...), uint32(len(metaJSON)))
	b = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(b, uint32(len(st.PageMeta))), uint32(len(pageStrs)))
	b = append(append(append(b, metaJSON...), metaRaw...), pageStrs...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".incstate-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(b)
	err = errors.Join(werr, tmp.Close())
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

func readPersistentState(path string) (*persistentState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 20 || string(data[:8]) != persistentMagic {
		return nil, errors.New("invalid incstate")
	}
	jLen, nPages, sLen := int(binary.LittleEndian.Uint32(data[8:12])), int(binary.LittleEndian.Uint32(data[12:16])), int(binary.LittleEndian.Uint32(data[16:20]))
	if nPages < 0 || nPages > 1_000_000 || 20+jLen+nPages*pageMetaBytes+sLen != len(data) {
		return nil, errors.New("corrupt incstate")
	}
	st := &persistentState{}
	if err := json.Unmarshal(data[20:20+jLen], &st.persistentMeta); err != nil {
		return nil, err
	}
	if off := 20 + jLen; nPages > 0 {
		st.PageMeta = make([]pageMeta, nPages)
		dst := unsafe.Slice((*byte)(unsafe.Pointer(&st.PageMeta[0])), nPages*pageMetaBytes)
		copy(dst, data[off:off+len(dst)])
		st.PageStrs = strings.Split(unsafe.String(unsafe.SliceData(data[off+len(dst):]), sLen), "\x00")
		if len(st.PageStrs) != nPages*4 {
			return nil, errors.New("corrupt incstate strings")
		}
	}
	return st, nil
}
