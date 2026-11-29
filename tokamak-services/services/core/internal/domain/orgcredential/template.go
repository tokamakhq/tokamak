package orgcredential

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// Templates are the standard mapping a new key gets: which Tokamak catalog ids
// it serves and the id its upstream expects for each. They reuse our catalog
// ids — so prices, router tiers, access policies, aliases and `tokamak launch`
// keep working — and they list dated and undated ids where the catalog carries
// both, because a client may send either spelling.
//
// A template is versioned config, not data: a new upstream model ships as a
// new template version, and existing keys are offered it rather than having it
// applied behind the owner's back.

//go:embed templates/*.json
var templateFS embed.FS

// Template is one provider kind's standard mapping.
type Template struct {
	Kind        string          `json:"kind"`
	Version     string          `json:"version"`
	DisplayName string          `json:"display_name"`
	Endpoint    string          `json:"endpoint"`
	Dialects    []Dialect       `json:"dialects"`
	Models      []TemplateModel `json:"models"`
}

// TemplateModel is one entry: a Tokamak catalog id and its upstream id.
type TemplateModel struct {
	CatalogID    string `json:"catalog_id"`
	Upstream     string `json:"upstream"`
	Recommended  bool   `json:"recommended"`
	ClaudeTier   string `json:"claude_tier,omitempty"`
	CodexDefault bool   `json:"codex_default,omitempty"`
}

// Speaks reports whether the kind's API serves the dialect.
func (t Template) Speaks(d Dialect) bool {
	for _, x := range t.Dialects {
		if x == d {
			return true
		}
	}
	return false
}

// Entry returns the template's entry for a catalog id.
func (t Template) Entry(catalogID string) (TemplateModel, bool) {
	for _, m := range t.Models {
		if m.CatalogID == catalogID {
			return m, true
		}
	}
	return TemplateModel{}, false
}

var templates = mustLoadTemplates()

func mustLoadTemplates() map[string]Template {
	entries, err := templateFS.ReadDir("templates")
	if err != nil {
		panic(err)
	}
	out := map[string]Template{}
	for _, e := range entries {
		raw, err := templateFS.ReadFile("templates/" + e.Name())
		if err != nil {
			panic(err)
		}
		var t Template
		if err := json.Unmarshal(raw, &t); err != nil {
			panic(fmt.Sprintf("orgcredential: template %s: %v", e.Name(), err))
		}
		if err := validateTemplate(t); err != nil {
			panic(fmt.Sprintf("orgcredential: template %s: %v", e.Name(), err))
		}
		out[t.Kind] = t
	}
	return out
}

func validateTemplate(t Template) error {
	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("endpoint %q must be an https URL", t.Endpoint)
	}
	seen := map[string]bool{}
	for _, m := range t.Models {
		if !strings.HasPrefix(m.CatalogID, t.Kind+"/") {
			return fmt.Errorf("catalog id %q must carry the %s/ prefix", m.CatalogID, t.Kind)
		}
		if m.Upstream == "" || seen[m.CatalogID] {
			return fmt.Errorf("catalog id %q is duplicated or has no upstream id", m.CatalogID)
		}
		seen[m.CatalogID] = true
	}
	return nil
}

// TemplateFor returns the template for a kind.
func TemplateFor(kind string) (Template, bool) {
	t, ok := templates[kind]
	return t, ok
}

// Templates lists every template, ordered by kind.
func Templates() []Template {
	out := make([]Template, 0, len(templates))
	for _, t := range templates {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// Endpoint is where a kind's requests go and how they authenticate.
type Endpoint struct {
	Kind    string
	BaseURL string
}

// EndpointConfig is the deployment's endpoint policy. Overrides exist for
// local and CI runs against a stub upstream; they are honoured only when
// AllowOverride is set, so a production deployment always sends a customer's
// key to the template's HTTPS endpoint and never to an internal address.
type EndpointConfig struct {
	AllowOverride bool
	Overrides     map[string]string
}

// ParseEndpointOverrides reads "anthropic=http://stub:9877/v1,openai=…".
func ParseEndpointOverrides(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ",") {
		kind, u, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.TrimSpace(kind) != "" && strings.TrimSpace(u) != "" {
			out[strings.TrimSpace(kind)] = strings.TrimRight(strings.TrimSpace(u), "/")
		}
	}
	return out
}

// EndpointFor resolves a kind's endpoint under the policy.
func (c EndpointConfig) EndpointFor(kind string) (Endpoint, bool) {
	t, ok := TemplateFor(kind)
	if !ok {
		return Endpoint{}, false
	}
	base := t.Endpoint
	if c.AllowOverride {
		if o, ok := c.Overrides[kind]; ok {
			base = o
		}
	}
	return Endpoint{Kind: kind, BaseURL: base}, true
}

// ClientDefaults are the model ids the template suggests for coding tools.
type ClientDefaults struct {
	Opus      string `json:"opus,omitempty"`
	Sonnet    string `json:"sonnet,omitempty"`
	Haiku     string `json:"haiku,omitempty"`
	OneMAlias string `json:"one_m_alias,omitempty"`
	Codex     string `json:"codex,omitempty"`
}

// ClientDefaultsFor picks the template's tool defaults among the ids the key
// actually serves.
func ClientDefaultsFor(t Template, served map[string]bool) ClientDefaults {
	var d ClientDefaults
	for _, m := range t.Models {
		if !served[m.CatalogID] {
			continue
		}
		switch m.ClaudeTier {
		case "opus":
			d.Opus = m.CatalogID
			d.OneMAlias = m.CatalogID + "[1m]"
		case "sonnet":
			d.Sonnet = m.CatalogID
		case "haiku":
			d.Haiku = m.CatalogID
		}
		if m.CodexDefault {
			d.Codex = m.CatalogID
		}
	}
	return d
}
