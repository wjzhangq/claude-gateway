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
				{Name: "gpt-image-2", Responses: false, Image: true},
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

	got := cfg.RouteBackends(names, "gpt-6.3-astra", EndpointMessages)
	if got.Mode != RouteAllow {
		t.Fatalf("mode = %v, want allow", got.Mode)
	}
	if !got.Allow["lianxiang-01"] || !got.Allow["dasheng-lianxiang-sc"] || !got.Allow["other-01"] {
		t.Fatalf("allow = %v", got.Allow)
	}
	if got.Allow["dasheng-special-01"] {
		t.Fatal("longest prefix dasheng-special does not list gpt-6.3-astra")
	}

	missing := cfg.RouteBackends(names, "gpt-nope", EndpointMessages)
	if missing.Mode != RouteAllow || !missing.Allow["other-01"] || missing.Allow["lianxiang-01"] {
		t.Fatalf("unlisted model should stay on uncovered backends only: %+v", missing)
	}

	coveredOnly := cfg.RouteBackends([]string{"lianxiang-01", "dasheng-lianxiang-sc"}, "gpt-nope", EndpointMessages)
	if coveredOnly.Mode != RouteDeny || coveredOnly.Status != 404 {
		t.Fatalf("unlisted model on covered backends = %+v, want 404", coveredOnly)
	}
}

func TestRouteBackends_ResponsesFlag(t *testing.T) {
	cfg := &Config{BackendModelWhitelist: sampleWhitelist()}
	names := []string{"lianxiang-01", "dasheng-lianxiang-sc", "other-01"}

	native := cfg.RouteBackends(names, "gpt-6.3-astra", EndpointResponses)
	if native.Mode != RouteAllow || native.Convert {
		t.Fatalf("native = %+v", native)
	}
	if !native.Allow["lianxiang-01"] || !native.Allow["dasheng-lianxiang-sc"] || native.Allow["other-01"] {
		t.Fatalf("native allow = %v", native.Allow)
	}

	rejected := cfg.RouteBackends(names, "claude-sonnet-5-5", EndpointResponses)
	if rejected.Mode != RouteDeny || rejected.Status != 400 {
		t.Fatalf("responses false = %+v, want 400", rejected)
	}

	legacy := cfg.RouteBackends([]string{"other-01"}, "claude-sonnet-5-5", EndpointResponses)
	if !legacy.Convert || !legacy.Allow["other-01"] {
		t.Fatalf("uncovered backend should keep conversion: %+v", legacy)
	}

	open := cfg.RouteBackends(names, "", EndpointResponses)
	if open.Mode != RouteOpen || !open.Convert {
		t.Fatalf("empty model = %+v, want open convert", open)
	}

	none := (&Config{}).RouteBackends(names, "gpt-6.3-astra", EndpointResponses)
	if none.Mode != RouteOpen || !none.Convert {
		t.Fatalf("empty whitelist = %+v, want open convert", none)
	}
}

func TestEndpointForPath(t *testing.T) {
	cases := map[string]EndpointKind{
		"/v1/images/generations": EndpointImages,
		"/v1/images/edits":       EndpointImages,
		"/v1/images/variations":  EndpointImages,
		"/v1/responses":          EndpointResponses,
		"/v1/messages":           EndpointMessages,
		"/v1/chat/completions":   EndpointMessages,
	}
	for path, want := range cases {
		if got := EndpointForPath(path); got != want {
			t.Fatalf("EndpointForPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRouteBackends_ImageFlag(t *testing.T) {
	cfg := &Config{BackendModelWhitelist: sampleWhitelist()}
	names := []string{"lianxiang-01", "dasheng-lianxiang-sc", "other-01"}

	img := cfg.RouteBackends(names, "gpt-image-2", EndpointImages)
	if img.Mode != RouteAllow || !img.Allow["lianxiang-01"] || img.Allow["dasheng-lianxiang-sc"] || img.Allow["other-01"] {
		t.Fatalf("image route = %+v, want only lianxiang", img)
	}

	notImage := cfg.RouteBackends(names, "claude-sonnet-5-5", EndpointImages)
	if notImage.Mode != RouteDeny || notImage.Status != 400 {
		t.Fatalf("non-image model on image endpoint = %+v, want 400", notImage)
	}

	unlisted := cfg.RouteBackends(names, "gpt-nope", EndpointImages)
	if unlisted.Mode != RouteAllow || !unlisted.Allow["other-01"] || unlisted.Allow["lianxiang-01"] {
		t.Fatalf("unlisted image model should stay on uncovered backends only: %+v", unlisted)
	}

	coveredOnly := cfg.RouteBackends([]string{"lianxiang-01", "dasheng-lianxiang-sc"}, "gpt-nope", EndpointImages)
	if coveredOnly.Mode != RouteDeny || coveredOnly.Status != 404 {
		t.Fatalf("unlisted image model on covered backends = %+v, want 404", coveredOnly)
	}

	msg := cfg.RouteBackends(names, "gpt-image-2", EndpointMessages)
	if msg.Mode != RouteDeny || msg.Status != 400 {
		t.Fatalf("image-only model on messages = %+v, want 400", msg)
	}

	resp := cfg.RouteBackends(names, "gpt-image-2", EndpointResponses)
	if resp.Mode != RouteDeny || resp.Status != 400 {
		t.Fatalf("image-only model on responses = %+v, want 400", resp)
	}

	open := cfg.RouteBackends(names, "", EndpointImages)
	if open.Mode != RouteOpen {
		t.Fatalf("empty model = %+v, want open", open)
	}

	none := (&Config{}).RouteBackends(names, "gpt-image-2", EndpointImages)
	if none.Mode != RouteOpen {
		t.Fatalf("empty whitelist = %+v, want open", none)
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
	if len(both) != 3 {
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
      - name: gpt-image-2
        responses: false
        image: true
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
	if len(lx) != 3 || len(ds) != 3 || lx[0].Name != ds[0].Name || lx[1].Responses != ds[1].Responses {
		t.Fatalf("anchor did not copy the list: lianxiang=%+v dasheng=%+v", lx, ds)
	}
	if lx[1].Name != "gpt-6.3-astra" || !lx[1].Responses {
		t.Fatalf("gpt entry = %+v", lx[1])
	}
	if lx[2].Name != "gpt-image-2" || !lx[2].Image || lx[2].Responses {
		t.Fatalf("image entry = %+v", lx[2])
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
	type rule struct {
		responses bool
		image     bool
	}
	lxWanted := map[string]rule{
		"claude-opus-4-5-20251101": {responses: false},
		"claude-opus-4-6":          {responses: false},
		"claude-opus-4-7":          {responses: false},
		"claude-opus-4-8":          {responses: false},
		"claude-opus-5":            {responses: false},
		"claude-opus-5-5":          {responses: false},
		"claude-sonnet-4-6":        {responses: false},
		"claude-sonnet-5":          {responses: false},
		"claude-sonnet-5-5":        {responses: false},
		"gpt-6.3-astra":            {responses: true},
		"gpt-image-2":              {responses: false, image: true},
		"gpt-image-2.5-sunburst":   {responses: false, image: true},
		"gpt-image-2.5-flare":      {responses: false, image: true},
	}
	if len(lx.Models) != len(lxWanted) {
		t.Fatalf("lianxiang model count = %d, want %d", len(lx.Models), len(lxWanted))
	}
	for _, m := range lx.Models {
		want, ok := lxWanted[m.Name]
		if !ok {
			t.Fatalf("lianxiang unexpected model %q", m.Name)
		}
		if m.Responses != want.responses || m.Image != want.image {
			t.Fatalf("lianxiang %s responses=%v image=%v, want responses=%v image=%v",
				m.Name, m.Responses, m.Image, want.responses, want.image)
		}
		if want.image {
			if listed[m.Name] {
				t.Fatalf("image model %q must not be listed on dasheng", m.Name)
			}
		} else if !listed[m.Name] {
			t.Fatalf("lianxiang model %q is not in the dasheng whitelist", m.Name)
		}
	}
	imgPrice, ok := cfg.BackendModelPricing["*gpt-image*"]
	if !ok {
		t.Fatal("*gpt-image* pricing missing")
	}
	if imgPrice.Input != 5.0 || imgPrice.Output != 40.0 || imgPrice.CacheRead != 1.25 || imgPrice.CacheWrite != 0 {
		t.Fatalf("*gpt-image* pricing = %+v", imgPrice)
	}
	// model_replacements runs before the whitelist check, so every target it
	// can produce must be listed or those models become unreachable.
	for pattern, target := range cfg.ModelReplacements {
		if !listed[target] {
			t.Fatalf("model_replacements %q -> %q is not in the whitelist", pattern, target)
		}
	}
}
