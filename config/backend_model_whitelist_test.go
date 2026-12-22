package config

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

func sampleWhitelist() []BackendModelWhitelist {
	return []BackendModelWhitelist{
		{
			Prefix: "dasheng",
			Models: []BackendModelRule{
				{Name: "claude-sonnet-5-5", Responses: false},
				{Name: "gpt-6.3-astra", Responses: true},
			},
		},
		{
			Prefix: "lianxiang",
			Models: []BackendModelRule{
				{Name: "claude-sonnet-5-5", Responses: false},
				{Name: "gpt-6.3-astra", Responses: true},
			},
		},
		{
			Prefix: "dasheng-special",
			Models: []BackendModelRule{
				{Name: "gpt-6.2-sol", Responses: false},
			},
		},
	}
}

func TestRouteBackends_LongestPrefixAndExactMatch(t *testing.T) {
	cfg := &Config{BackendModelWhitelist: sampleWhitelist()}
	names := []string{"lianxiang-01", "dasheng-lianxiang-sc", "dasheng-special-01", "other-01"}

	got := cfg.RouteBackends(names, "gpt-6.3-astra", false)
	if got.Mode != RouteAllow {
		t.Fatalf("mode = %v, want allow", got.Mode)
	}
	if !got.Allow["lianxiang-01"] || !got.Allow["dasheng-lianxiang-sc"] || !got.Allow["other-01"] {
		t.Fatalf("allow = %v", got.Allow)
	}
	if got.Allow["dasheng-special-01"] {
		t.Fatal("longest prefix dasheng-special does not list gpt-6.3-astra")
	}

	missing := cfg.RouteBackends(names, "gpt-nope", false)
	if missing.Mode != RouteAllow || !missing.Allow["other-01"] || missing.Allow["lianxiang-01"] {
		t.Fatalf("unlisted model should stay on uncovered backends only: %+v", missing)
	}

	coveredOnly := cfg.RouteBackends([]string{"lianxiang-01", "dasheng-lianxiang-sc"}, "gpt-nope", false)
	if coveredOnly.Mode != RouteDeny || coveredOnly.Status != 404 {
		t.Fatalf("unlisted model on covered backends = %+v, want 404", coveredOnly)
	}
}

func TestRouteBackends_ResponsesFlag(t *testing.T) {
	cfg := &Config{BackendModelWhitelist: sampleWhitelist()}
	names := []string{"lianxiang-01", "dasheng-lianxiang-sc", "other-01"}

	native := cfg.RouteBackends(names, "gpt-6.3-astra", true)
	if native.Mode != RouteAllow || native.Convert {
		t.Fatalf("native = %+v", native)
	}
	if !native.Allow["lianxiang-01"] || !native.Allow["dasheng-lianxiang-sc"] || native.Allow["other-01"] {
		t.Fatalf("native allow = %v", native.Allow)
	}

	rejected := cfg.RouteBackends(names, "claude-sonnet-5-5", true)
	if rejected.Mode != RouteDeny || rejected.Status != 400 {
		t.Fatalf("responses false = %+v, want 400", rejected)
	}

	legacy := cfg.RouteBackends([]string{"other-01"}, "claude-sonnet-5-5", true)
	if !legacy.Convert || !legacy.Allow["other-01"] {
		t.Fatalf("uncovered backend should keep conversion: %+v", legacy)
	}

	open := cfg.RouteBackends(names, "", true)
	if open.Mode != RouteOpen || !open.Convert {
		t.Fatalf("empty model = %+v, want open convert", open)
	}

	none := (&Config{}).RouteBackends(names, "gpt-6.3-astra", true)
	if none.Mode != RouteOpen || !none.Convert {
		t.Fatalf("empty whitelist = %+v, want open convert", none)
	}
}

func TestAdvertisedModels_OnlyRoutablePrefixes(t *testing.T) {
	cfg := &Config{BackendModelWhitelist: sampleWhitelist()}
	ids := cfg.AdvertisedModels([]string{"dasheng-lianxiang-sc", "dasheng-02"})
	want := []string{"claude-sonnet-5-5", "gpt-6.3-astra"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}

	both := cfg.AdvertisedModels([]string{"lianxiang-01", "dasheng-01"})
	if len(both) != 2 {
		t.Fatalf("union should dedupe shared models, got %v", both)
	}
}

func TestWhitelistYAMLAnchor(t *testing.T) {
	const raw = `
backend_model_whitelist:
  - prefix: dasheng
    models: &dasheng_models
      - name: claude-sonnet-5-5
        responses: false
      - name: gpt-6.3-astra
        responses: true
  - prefix: lianxiang
    models: *dasheng_models
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.BackendModelWhitelist) != 2 {
		t.Fatalf("prefixes = %d", len(cfg.BackendModelWhitelist))
	}
	lx := cfg.BackendModelWhitelist[1].Models
	ds := cfg.BackendModelWhitelist[0].Models
	if len(lx) != 2 || len(ds) != 2 || lx[0].Name != ds[0].Name || lx[1].Responses != ds[1].Responses {
		t.Fatalf("anchor did not copy the list: lianxiang=%+v dasheng=%+v", lx, ds)
	}
	if lx[1].Name != "gpt-6.3-astra" || !lx[1].Responses {
		t.Fatalf("gpt entry = %+v", lx[1])
	}
}

func TestConfigFileWhitelist(t *testing.T) {
	data, err := os.ReadFile("config.yaml")
	if os.IsNotExist(err) {
		t.Skip("config.yaml is local and not committed")
	}
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	byPrefix := map[string]BackendModelWhitelist{}
	for _, w := range cfg.BackendModelWhitelist {
		byPrefix[w.Prefix] = w
	}
	ds, ok := byPrefix["dasheng"]
	if !ok || len(ds.Models) == 0 {
		t.Fatalf("dasheng whitelist missing or empty: %+v", ds)
	}
	lx, ok := byPrefix["lianxiang"]
	if !ok {
		t.Fatal("lianxiang whitelist missing")
	}
	gptTrue := map[string]bool{
		"gpt-6.1-sol": true, "gpt-6.2-astra": true, "gpt-6.2-sol": true, "gpt-6.3-astra": true,
	}
	listed := map[string]bool{}
	for _, m := range ds.Models {
		listed[m.Name] = true
		want := gptTrue[m.Name]
		if m.Responses != want {
			t.Fatalf("dasheng %s responses = %v, want %v", m.Name, m.Responses, want)
		}
	}
	lxWanted := map[string]bool{
		"claude-opus-4-5-20251101": false,
		"claude-opus-4-6":          false,
		"claude-opus-4-7":          false,
		"claude-opus-4-8":          false,
		"claude-opus-5":            false,
		"claude-opus-5-5":          false,
		"claude-sonnet-4-6":        false,
		"claude-sonnet-5":          false,
		"claude-sonnet-5-5":        false,
		"gpt-6.3-astra":            true,
	}
	if len(lx.Models) != len(lxWanted) {
		t.Fatalf("lianxiang model count = %d, want %d", len(lx.Models), len(lxWanted))
	}
	for _, m := range lx.Models {
		want, ok := lxWanted[m.Name]
		if !ok {
			t.Fatalf("lianxiang unexpected model %q", m.Name)
		}
		if m.Responses != want {
			t.Fatalf("lianxiang %s responses = %v, want %v", m.Name, m.Responses, want)
		}
		if !listed[m.Name] {
			t.Fatalf("lianxiang model %q is not in the dasheng whitelist", m.Name)
		}
	}
	// model_replacements runs before the whitelist check, so every target it
	// can produce must be listed or those models become unreachable.
	for pattern, target := range cfg.ModelReplacements {
		if !listed[target] {
			t.Fatalf("model_replacements %q -> %q is not in the whitelist", pattern, target)
		}
	}
}
