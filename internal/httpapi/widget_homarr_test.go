package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
)

// homarrWidgetFile is the importable Homarr Custom Widget (docs/homarr.md). Homarr's own
// schema check can't run here (it's Homarr's TypeScript), so this keeps the file in step
// with the route instead: the path and key header it uses open the widget, every field its
// template reads is in the answer, and it carries no key.
const homarrWidgetFile = "../../docs/arrmada-homarr-widget.json"

type homarrWidgetDef struct {
	Schema  string `json:"$schema"`
	Sources map[string]struct {
		BaseURL string `json:"baseUrl"`
		Auth    struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"auth"`
	} `json:"sources"`
	Requests map[string]struct {
		Path   string `json:"path"`
		Method string `json:"method"`
		Kind   string `json:"kind"`
	} `json:"requests"`
	Options  map[string]json.RawMessage `json:"options"`
	Template string                     `json:"template"`
}

func readHomarrWidget(t *testing.T) (homarrWidgetDef, string) {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(homarrWidgetFile))
	if err != nil {
		t.Fatal(err)
	}
	var def homarrWidgetDef
	if err := json.Unmarshal(b, &def); err != nil {
		t.Fatalf("%s: %v", homarrWidgetFile, err)
	}
	return def, string(b)
}

func TestWidgetHomarrFileMatchesRoute(t *testing.T) {
	def, raw := readHomarrWidget(t)
	if def.Schema != "homarr-custom-widget-v2" {
		t.Errorf("$schema = %q", def.Schema)
	}
	if strings.Contains(raw, widgetTokenPrefix) {
		t.Errorf("%s contains a widget key (%q)", homarrWidgetFile, widgetTokenPrefix)
	}
	src, ok := def.Sources["default"]
	if !ok || len(def.Sources) != 1 {
		t.Fatalf("want exactly the default source, got %d sources", len(def.Sources))
	}
	if src.BaseURL != "http://192.168.1.10:7878" {
		t.Errorf("baseUrl = %q, want the docs' example LAN address", src.BaseURL)
	}
	if len(def.Requests) != 1 {
		t.Fatalf("want one request, got %d", len(def.Requests))
	}
	req, ok := def.Requests["summary"]
	if !ok {
		t.Fatal(`the template reads data.summary, but there's no "summary" request`)
	}
	if req.Path != widgetPath || (req.Method != "" && req.Method != "GET") || req.Kind == "action" {
		t.Errorf("request = %+v, want a GET query of %s", req, widgetPath)
	}

	// The header the file sends the key in, at the path it calls, opens the widget.
	s := newRouteServer(t, nil)
	_, admin := s.user(t, "owner", auth.RoleAdmin)
	k := makeWidgetKey(t, s, admin)
	if src.Auth.Type != "apiKeyHeader" {
		t.Fatalf("auth type = %q, want apiKeyHeader", src.Auth.Type)
	}
	rec := fetchWidget(s, req.Path, map[string]string{src.Auth.Name: k.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("widget with the file's header %q: HTTP %d %s", src.Auth.Name, rec.Code, rec.Body)
	}
	var answer map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}

	// Every field the template reads is in the answer: s.<field>[.<field>] inside the
	// [data.summary].map(s => …) block, and data.summary.<field> in the header.
	refs := map[string]bool{}
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`\bs\??\.([a-z_]+)(?:\??\.([a-z_]+))?`),
		regexp.MustCompile(`\bdata\.summary\??\.([a-z_]+)(?:\??\.([a-z_]+))?`),
	} {
		for _, m := range re.FindAllStringSubmatch(def.Template, -1) {
			refs[strings.TrimSuffix(m[1]+"."+m[2], ".")] = true
		}
	}
	if len(refs) < 20 {
		t.Fatalf("found only %d field references in the template — has its shape changed? %v", len(refs), refs)
	}
	for ref := range refs {
		top, sub, nested := strings.Cut(ref, ".")
		v, ok := answer[top]
		if !ok {
			t.Errorf("template reads %q, not in the widget answer", ref)
			continue
		}
		if !nested {
			continue
		}
		obj, isObj := v.(map[string]any)
		if !isObj {
			// A method on a scalar (s.movies.toLocaleString) isn't a field.
			continue
		}
		if _, ok := obj[sub]; !ok {
			t.Errorf("template reads %q, not in the widget answer", ref)
		}
	}

	// Every option the template reads is declared, and every declared one is used.
	used := map[string]bool{}
	for _, m := range regexp.MustCompile(`\boptions\.([A-Za-z]+)`).FindAllStringSubmatch(def.Template, -1) {
		used[m[1]] = true
		if _, ok := def.Options[m[1]]; !ok {
			t.Errorf("template reads options.%s, which isn't declared", m[1])
		}
	}
	for name := range def.Options {
		if !used[name] {
			t.Errorf("option %q is declared but the template never reads it", name)
		}
	}
}
