package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/deploy"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var sensitiveKeyParts = []string{"token", "secret", "password", "passwd", "apikey", "api_key", "accesskey", "access_key", "privatekey", "private_key", "credential"}

func newPluginRegistry(cfg *config.Config, sourceDir, pluginDirOverride string) (*plugin.Registry, error) {
	reg, err := plugin.NewRegistryFromConfig(cfg, sourceDir, pluginDirOverride)
	if err != nil {
		return nil, err
	}
	plugin.PrintConfigWarnings(os.Stderr, reg.ConfigWarnings)
	plugin.PrintWarnings(os.Stderr, reg.Warnings)
	return reg, nil
}

func loadConfiguredPlugins(registry *plugin.Registry, pluginDir, sourceDir string, plugins map[string]config.PluginConfig) {
	loader := plugin.NewLoader(pluginDir)
	for name, pc := range plugins {
		if _, exists := registry.Get(name); exists {
			continue
		}
		if soPath := loader.Resolve(plugin.SoFileName(name)); soPath != "" {
			cfgMap := maps.Clone(pc.Config)
			if cfgMap == nil {
				cfgMap = map[string]any{}
			}
			cfgMap["_project_root"] = sourceDir
			if p, err := loader.LoadPlugin(soPath, cfgMap); err == nil {
				if _, exists := registry.Get(p.Name()); !exists {
					_ = registry.Register(p)
				}
			}
		}
	}
}

func diagnoseCapabilityGap(registry *plugin.Registry, capability string) string {
	plugins := registry.All()
	if len(plugins) == 0 {
		return ""
	}
	parts := make([]string, 0, len(plugins))
	for _, p := range plugins {
		parts = append(parts, fmt.Sprintf("%s[%s]", p.Name(), fallback(strings.Join(capabilityLabels(p), ","), "none")))
	}
	return fmt.Sprintf(
		"%d plugin(s) loaded, none satisfy %s: %s; a plugin that should provide it but shows [none] indicates a .so/host contract mismatch — rebuild plugins against current pkg/ contracts (scripts/build-plugins.sh && cp release/plugins/*.so \"$HUAN_HOME\")",
		len(plugins), capability, strings.Join(parts, ", "),
	)
}

func capabilityLabels(p plugin.Plugin) (labels []string) {
	if _, ok := p.(deploy.Deployer); ok {
		labels = append(labels, "deploy")
	}
	if _, ok := p.(image.ImageProcessor); ok {
		labels = append(labels, "image")
	}
	if _, ok := p.(theme.ThemePlugin); ok {
		labels = append(labels, "theme")
	}
	_, h1 := p.(build.Hook)
	_, h2 := p.(plugin.PostBuildHook)
	if h1 || h2 {
		labels = append(labels, "hook")
	}
	return labels
}

func newPluginCmd() *cobra.Command {
	return newCmd("plugin", "Manage plugins", nil, nil,
		newPluginListCmd(), newPluginInfoCmd(), newPluginLoadCmd(), newPluginUnloadCmd(), newPluginReloadCmd())
}

func newPluginListCmd() *cobra.Command {
	var showAll bool
	cmd := newCmd("list", "List all configured plugins", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
		names := reg.SortedNames()
		if len(names) == 0 {
			fmt.Println("No plugins configured. Add a plugin under plugins: in huan.yaml.")
		} else {
			fmt.Printf("%-20s %-25s %s\n", "NAME", "CAPABILITIES", "STATUS")
			for _, name := range names {
				p, _ := reg.Get(name)
				fmt.Printf("%-20s %-25s %s\n", name, fallback(strings.Join(capabilityLabels(p), ","), "-"), "configured")
			}
		}
		if showAll {
			if err := listRuntimePlugins(); err != nil {
				fmt.Printf("(runtime plugins: %v)\n", err)
			}
		}
		return nil
	}))
	cmd.Flags().BoolVarP(&showAll, "all", "a", false, "also list runtime-loaded plugins from daemon")
	return cmd
}

func newPluginInfoCmd() *cobra.Command {
	var showSecrets bool
	cmd := newCmd("info <name>", "Show detailed info for a plugin", cobra.ExactArgs(1), withRegistry(func(cfg *config.Config, reg *plugin.Registry, args []string) error {
		p, ok := reg.Get(args[0])
		if !ok {
			return fmt.Errorf("plugin %q not configured", args[0])
		}
		printPluginInfo(p, cfg.Plugins[args[0]].Config, showSecrets)
		return nil
	}))
	cmd.Flags().BoolVar(&showSecrets, "show-secrets", false, "show sensitive field values (default: mask as ***)")
	return cmd
}

func newPluginLoadCmd() *cobra.Command {
	return newCmd("load <path>", "Load a .so plugin at runtime", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/load", map[string]string{"path": args[0]}) == nil {
			return nil
		}
		fmt.Printf("plugin: loading %s (local mode)...\n", args[0])
		p, err := newLocalPluginLoader().LoadPlugin(args[0], nil)
		if err != nil {
			return fmt.Errorf("load plugin: %w", err)
		}
		fmt.Printf("plugin: loaded %q (name: %s)\n", args[0], p.Name())
		return nil
	})
}

func newPluginUnloadCmd() *cobra.Command {
	return newCmd("unload <name>", "Unload a loaded plugin at runtime", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/unload", map[string]string{"name": args[0]}) == nil {
			return nil
		}
		return fmt.Errorf("plugin %q: not loaded or daemon not running", args[0])
	})
}

func newPluginReloadCmd() *cobra.Command {
	return newCmd("reload <name> <path>", "Hot-reload a loaded plugin with a new .so file", cobra.ExactArgs(2), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/reload", map[string]string{"name": args[0], "path": args[1]}) == nil {
			return nil
		}
		return fmt.Errorf("plugin %q: reload failed or daemon not running", args[0])
	})
}

func printPluginInfo(p plugin.Plugin, rawConfig map[string]any, showSecrets bool) {
	fmt.Printf("name: %s\ncapabilities: %s\nconfig:\n", p.Name(), fallback(strings.Join(capabilityLabels(p), ", "), "-"))
	cfg := rawConfig
	if !showSecrets {
		cfg = maskSensitive(rawConfig)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		fmt.Printf("  <error rendering config: %v>\n", err)
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" {
			fmt.Printf("  %s\n", line)
		}
	}
	if !showSecrets {
		fmt.Println("\n(use --show-secrets to reveal masked values)")
	}
}

func maskSensitive(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	return maskSensitiveValue(raw).(map[string]any)
}

func maskSensitiveValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, sub := range val {
			lower := strings.ToLower(k)
			if s, ok := sub.(string); ok && s != "" && slices.ContainsFunc(sensitiveKeyParts, func(sub string) bool { return strings.Contains(lower, sub) }) {
				out[k] = "***"
			} else {
				out[k] = maskSensitiveValue(sub)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, sub := range val {
			out[i] = maskSensitiveValue(sub)
		}
		return out
	default:
		return v
	}
}

func adminAPIRequest(method, endpoint string, body any) (*http.Response, error) {
	token := os.Getenv("HUAN_ADMIN_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("HUAN_ADMIN_TOKEN not set")
	}
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, "http://127.0.0.1:8080"+endpoint, reqBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Huan-Admin-Token", token)
	return (&http.Client{Timeout: 10 * time.Second}).Do(req)
}

func callPluginAdminAPI(method, endpoint string, body any) error {
	resp, err := adminAPIRequest(method, endpoint, body)
	if err != nil {
		return fmt.Errorf("admin API request failed (is daemon running?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("admin API: %s", string(respBody))
	}
	return nil
}

func listRuntimePlugins() error {
	resp, err := adminAPIRequest("GET", "/admin/api/plugins", nil)
	if err != nil {
		return fmt.Errorf("admin API request failed: %w", err)
	}
	defer resp.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	plugins, _ := result["plugins"].([]any)
	if len(plugins) == 0 {
		fmt.Println("\nNo runtime-loaded plugins.")
		return nil
	}
	fmt.Println("\nRuntime plugins:")
	for _, p := range plugins {
		if info, ok := p.(map[string]any); ok {
			fmt.Printf("  - %s (source: %s, status: %s)\n", info["name"], info["source"], info["status"])
		}
	}
	return nil
}

func newLocalPluginLoader() *plugin.Loader {
	return plugin.NewLoader(fallback(os.Getenv("HUAN_PLUGIN_DIR"), "plugins"))
}

func newThemeCmd() *cobra.Command {
	return newCmd("theme", "Manage themes", nil, nil,
		newCmd("activate <name>", "Activate a theme plugin", cobra.ExactArgs(1), withRegistry(func(_ *config.Config, reg *plugin.Registry, args []string) error {
			if err := theme.NewManager(reg).Activate(args[0]); err != nil {
				return err
			}
			fmt.Printf("Theme %q activated\n", args[0])
			return nil
		})),
		newCmd("deactivate", "Deactivate the current theme", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
			theme.NewManager(reg).Deactivate()
			fmt.Println("Theme deactivated")
			return nil
		})),
		newCmd("list", "List all available theme plugins", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
			mgr := theme.NewManager(reg)
			available := mgr.ListAvailable()
			if len(available) == 0 {
				fmt.Println("No theme plugins available.")
				return nil
			}
			fmt.Printf("%-20s %-10s %-15s %s\n", "NAME", "VERSION", "AUTHOR", "STATUS")
			for _, tp := range available {
				info := theme.DecodeInfo(tp.Info())
				fmt.Printf("%-20s %-10s %-15s %s\n", info.Name, info.Version, info.Author, map[bool]string{false: "AVAILABLE", true: "ACTIVE"}[mgr.ActiveName() == info.Name])
			}
			return nil
		})),
		newCmd("info <name>", "Show detailed info for a theme plugin", cobra.ExactArgs(1), withRegistry(func(_ *config.Config, reg *plugin.Registry, args []string) error {
			p, ok := reg.Get(args[0])
			if !ok {
				return fmt.Errorf("theme %q not found", args[0])
			}
			tp, ok := p.(theme.ThemePlugin)
			if !ok {
				return fmt.Errorf("plugin %q is not a theme", args[0])
			}
			info := theme.DecodeInfo(tp.Info())
			fmt.Printf("Name:        %s\nVersion:     %s\nAuthor:      %s\nDescription: %s\nMin Huan:    %s\nTemplates:   %d\nFuncs:       %d\n",
				info.Name, info.Version, info.Author, info.Description, info.MinHuanVer, len(tp.Templates()), len(tp.FuncMap()))
			return nil
		})),
	)
}
