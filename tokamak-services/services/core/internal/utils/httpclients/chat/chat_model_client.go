package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"tokamak/contract/utils/platformerrors"

	"resty.dev/v3"
)

type ChatModelClient struct {
	client  *resty.Client
	baseURL string
	name    string
}

type ModelsResponse struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

// UnmarshalJSON accepts the OpenAI list shape, {"object":"list","data":[…]},
// and the TypeSafe (Jev) shape, {"models":[{"name","description","release_date"}]}.
//
// Every provider is probed at GET {base_url}/models and decoded into the same
// Model rows, so a listing that names its array differently and its ids
// "name" is folded here rather than in a per-kind probe. A Jev row keeps its
// whole raw object (description, release_date) for the catalog extractors and
// gains an "id" so downstream readers that key on it see the same thing the
// OpenAI shape gives them.
func (r *ModelsResponse) UnmarshalJSON(data []byte) error {
	type alias ModelsResponse
	var aux alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = ModelsResponse(aux)
	if len(r.Data) > 0 {
		return nil
	}
	var typesafe struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(data, &typesafe); err != nil || len(typesafe.Models) == 0 {
		return nil
	}
	for _, rawModel := range typesafe.Models {
		var m Model
		if err := json.Unmarshal(rawModel, &m); err != nil {
			return err
		}
		if m.ID == "" {
			m.ID = strings.TrimSpace(m.Name)
		}
		if m.ID == "" {
			continue
		}
		if m.Raw == nil {
			m.Raw = map[string]any{}
		}
		if _, ok := m.Raw["id"]; !ok {
			m.Raw["id"] = m.ID
		}
		if m.Created == 0 {
			if released, ok := m.Raw["release_date"].(string); ok {
				if t, err := time.Parse(time.RFC3339Nano, released); err == nil {
					m.Created = int(t.Unix())
				}
			}
		}
		if m.Object == "" {
			m.Object = "model"
		}
		r.Data = append(r.Data, m)
	}
	if r.Object == "" {
		r.Object = "list"
	}
	return nil
}

type Model struct {
	ID            string         `json:"id"`
	Object        string         `json:"object"`
	OwnedBy       string         `json:"owned_by"`
	Created       int            `json:"created"`
	DisplayName   string         `json:"display_name"`
	Name          string         `json:"name"`
	CanonicalSlug string         `json:"canonical_slug"`
	Raw           map[string]any `json:"-"`
}

func (m *Model) UnmarshalJSON(data []byte) error {
	type Alias Model
	aux := Alias{}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*m = Model(aux)
	m.Raw = raw
	if m.DisplayName == "" {
		if display, ok := raw["display_name"].(string); ok && display != "" {
			m.DisplayName = display
		} else if name, ok := raw["name"].(string); ok && name != "" {
			m.DisplayName = name
		} else {
			m.DisplayName = m.ID
		}
	}
	if m.Name == "" {
		if name, ok := raw["name"].(string); ok {
			m.Name = name
		}
	}
	if m.OwnedBy == "" {
		if ownedBy, ok := raw["owned_by"].(string); ok {
			m.OwnedBy = ownedBy
		}
	}
	if m.CanonicalSlug == "" {
		if slug, ok := raw["canonical_slug"].(string); ok {
			m.CanonicalSlug = slug
		}
	}
	if created, ok := raw["created"]; ok {
		if createdInt, castOK := created.(float64); castOK {
			m.Created = int(createdInt)
		} else if createdInt, castOK := created.(int); castOK {
			m.Created = createdInt
		}
	}
	return nil
}

func NewChatModelClient(client *resty.Client, name, baseURL string) *ChatModelClient {
	return &ChatModelClient{
		client:  client,
		baseURL: normalizeBaseURL(baseURL),
		name:    name,
	}
}

func (c *ChatModelClient) ListModels(ctx context.Context) (*ModelsResponse, error) {
	var respBody ModelsResponse
	resp, err := c.client.R().
		SetContext(ctx).
		SetResult(&respBody).
		Get(c.endpoint("/models"))
	if err != nil {
		return nil, err
	}
	// A stopped redirect is not an empty catalog: sync would deactivate models.
	if resp.IsStatusFailure() || (resp.StatusCode() >= 300 && resp.StatusCode() < 400) {
		return nil, c.errorFromResponse(ctx, resp, "list models request failed")
	}
	return &respBody, nil
}

func (c *ChatModelClient) endpoint(path string) string {
	if path == "" {
		return c.baseURL
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if c.baseURL == "" {
		return path
	}
	if strings.HasPrefix(path, "/") {
		return c.baseURL + path
	}
	return c.baseURL + "/" + path
}

func (c *ChatModelClient) errorFromResponse(ctx context.Context, resp *resty.Response, message string) error {
	if resp == nil || resp.RawResponse == nil || resp.RawResponse.Body == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeExternal, fmt.Sprintf("%s with status %d", message, statusCode(resp)), nil, "f4ea9b1a-e011-47f5-8704-4552e4901532")
	}
	defer resp.RawResponse.Body.Close()
	body, err := io.ReadAll(resp.RawResponse.Body)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeExternal, fmt.Sprintf("%s with status %d", message, statusCode(resp)), nil, "bb39f602-d488-4ed2-89ef-0c37b24ebe0e")
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeExternal, fmt.Sprintf("%s with status %d", message, statusCode(resp)), nil, "0d526244-69a7-4d93-82f5-8bfbcb3dbf57")
	}
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeExternal, fmt.Sprintf("%s with status %d: %s", message, statusCode(resp), trimmed), nil, "1d3cd5df-956e-46e7-80de-8dca838b91eb")
}
