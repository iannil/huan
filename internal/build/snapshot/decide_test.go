package snapshot

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

func baseHeader() Header {
	return Header{
		Format:     FormatVersion,
		Executable: "exe-1",
		Plugins:    []PluginID{{Name: "a", Hash: "builtin"}, {Name: "b", Hash: "h2"}},
		ConfigHash: Hash{1},
		Params:     Params{BaseURLOverride: "https://example.com"},
	}
}

func TestDecide(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(prev *Snapshot, cur *Header, b *Blockers)
		loadErr  error
		nilPrev  bool
		progress bool
		noOutput bool
		want     Reason
	}{
		{name: "no snapshot file", loadErr: fmt.Errorf("wrap: %w", os.ErrNotExist), nilPrev: true, want: ReasonNoSnapshot},
		{name: "nil prev nil error", nilPrev: true, want: ReasonNoSnapshot},
		{name: "unreadable", loadErr: errors.New("corrupt"), nilPrev: true, want: ReasonUnreadable},
		{name: "format", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.Format = FormatVersion + 1 }, want: ReasonFormat},
		{name: "executable", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.Executable = "exe-2" }, want: ReasonExecutable},
		{name: "plugins length", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.Plugins = c.Plugins[:1] }, want: ReasonPlugins},
		{name: "plugins hash", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.Plugins[1].Hash = "other" }, want: ReasonPlugins},
		{name: "config", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.ConfigHash = Hash{2} }, want: ReasonConfig},
		{name: "params", mutate: func(p *Snapshot, c *Header, b *Blockers) { c.Params.IncludeDrafts = true }, want: ReasonParams},
		{name: "in progress", progress: true, want: ReasonInProgress},
		{name: "no output dir", noOutput: true, want: ReasonNoOutputDir},
		{name: "plugin not incremental", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.NonIncrementalPlugin = "x" }, want: ReasonPluginNotIncremental},
		{name: "force full", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.ForceFull = true }, want: ReasonForced},
		{name: "no cache", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.NoCache = true }, want: ReasonForced},
		{name: "parallel languages", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.ParallelLanguages = true }, want: ReasonParallelLanguages},
		{name: "clean disabled", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.CleanDisabled = true }, want: ReasonNoClean},
		{name: "output is source", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.OutputIsSource = true }, want: ReasonNoClean},
		{name: "image processor", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.ImageProcessor = true }, want: ReasonImageProcessor},
		{name: "theme hooks", mutate: func(p *Snapshot, c *Header, b *Blockers) { b.ThemeHooks = true }, want: ReasonThemeHooks},
		{
			name: "disabling reason beats missing snapshot",
			mutate: func(p *Snapshot, c *Header, b *Blockers) {
				b.ThemeHooks = true
				b.ForceFull = true
			},
			loadErr: os.ErrNotExist, nilPrev: true, want: ReasonThemeHooks,
		},
		{
			name:   "forced beats header mismatch",
			mutate: func(p *Snapshot, c *Header, b *Blockers) { b.ForceFull = true; c.Executable = "exe-2" },
			want:   ReasonForced,
		},
		{
			name:     "header mismatch beats in progress and missing output",
			mutate:   func(p *Snapshot, c *Header, b *Blockers) { c.ConfigHash = Hash{9} },
			progress: true, noOutput: true, want: ReasonConfig,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := &Snapshot{Header: baseHeader()}
			cur := baseHeader()
			var b Blockers
			if tc.mutate != nil {
				tc.mutate(prev, &cur, &b)
			}
			var p *Snapshot
			if !tc.nilPrev {
				p = prev
			}
			got := Decide(p, tc.loadErr, cur, b, tc.progress, !tc.noOutput)
			if got != tc.want {
				t.Fatalf("Decide() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDecideIncrementalWhenAllMatch(t *testing.T) {
	prev := &Snapshot{Header: baseHeader()}
	if got := Decide(prev, nil, baseHeader(), Blockers{}, false, true); got != "" {
		t.Fatalf("Decide() = %q, want empty", got)
	}
}

func TestDisablesSnapshot(t *testing.T) {
	want := map[Reason]bool{
		ReasonNoClean:              true,
		ReasonImageProcessor:       true,
		ReasonThemeHooks:           true,
		ReasonLocked:               true,
		ReasonNoSnapshot:           false,
		ReasonUnreadable:           false,
		ReasonFormat:               false,
		ReasonExecutable:           false,
		ReasonPlugins:              false,
		ReasonConfig:               false,
		ReasonParams:               false,
		ReasonInProgress:           false,
		ReasonNoOutputDir:          false,
		ReasonPluginNotIncremental: false,
		ReasonForced:               false,
		ReasonParallelLanguages:    false,
		ReasonDerivedUntrusted:     false,
		ReasonTooManyUntrusted:     false,
		ReasonForeignOutput:        false,
		"":                         false,
	}
	for r, w := range want {
		if got := r.DisablesSnapshot(); got != w {
			t.Errorf("%q.DisablesSnapshot() = %v, want %v", r, got, w)
		}
	}
}
