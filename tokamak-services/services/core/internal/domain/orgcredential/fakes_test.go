package orgcredential

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

// memRepo is an in-memory Repository for the domain tests.
type memRepo struct {
	mu        sync.Mutex
	keyOnly   map[string]bool // models no Tokamak provider serves
	budgets   []BudgetSplitLine
	members   []MemberUsageRow
	failList  bool
	failCount error // CountCredentials fails while set
	nextID    int64
	creds     map[int64]*Credential
	models    map[int64][]Model
	events    []Event
	settings  map[uint]Settings
	prices    map[string]PriceOverride // org:model
	list      map[string]ListPrice
	catalog   map[string]bool
	usage     []UsageRow

	// afterStrict runs once a StrictOrganizations read has its answer and
	// before it is returned: a write that lands while a re-read is in flight.
	afterStrict func()
}

func newMemRepo() *memRepo {
	return &memRepo{creds: map[int64]*Credential{}, models: map[int64][]Model{}, settings: map[uint]Settings{},
		prices: map[string]PriceOverride{}, list: map[string]ListPrice{}, catalog: map[string]bool{}}
}

func (r *memRepo) ListCredentials(_ context.Context, orgID uint) ([]Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failList {
		return nil, errors.New("mem repo: list failed")
	}
	var out []Credential
	for _, c := range r.creds {
		if c.OrganizationID == orgID {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (r *memRepo) GetCredential(_ context.Context, orgID uint, publicID string) (*Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.creds {
		if c.OrganizationID == orgID && c.PublicID == publicID {
			cp := *c
			return &cp, nil
		}
	}
	return nil, nil
}

func (r *memRepo) CreateCredential(_ context.Context, c *Credential, models []Model) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	c.ID = r.nextID
	c.CreatedAt, c.UpdatedAt = time.Now(), time.Now()
	cp := *c
	r.creds[c.ID] = &cp
	for i := range models {
		models[i].CredentialID = c.ID
	}
	r.models[c.ID] = append([]Model(nil), models...)
	return nil
}

func (r *memRepo) UpdateCredential(_ context.Context, c *Credential) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *c
	cp.UpdatedAt = time.Now()
	r.creds[c.ID] = &cp
	return nil
}

func (r *memRepo) SoftDeleteCredential(_ context.Context, _ uint, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.creds, id)
	delete(r.models, id)
	return nil
}

func (r *memRepo) StrictOrganizations(context.Context) ([]uint, error) {
	out, after, err := r.strictOrganizations()
	if after != nil {
		after()
	}
	return out, err
}

func (r *memRepo) strictOrganizations() ([]uint, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	after := r.afterStrict
	r.afterStrict = nil
	if r.failCount != nil {
		return nil, after, r.failCount
	}
	seen := map[uint]bool{}
	var out []uint
	for _, c := range r.creds {
		st, ok := r.settings[c.OrganizationID]
		strict := c.Pinned || (ok && st.ForbidsFallback())
		if strict && !seen[c.OrganizationID] {
			seen[c.OrganizationID] = true
			out = append(out, c.OrganizationID)
		}
	}
	return out, after, nil
}

func (r *memRepo) CountCredentials(_ context.Context, orgID uint) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failCount != nil {
		return 0, r.failCount
	}
	var n int64
	for _, c := range r.creds {
		if c.OrganizationID == orgID {
			n++
		}
	}
	return n, nil
}

func (r *memRepo) ListModels(_ context.Context, ids []int64) ([]Model, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Model
	for _, id := range ids {
		out = append(out, r.models[id]...)
	}
	return out, nil
}

func (r *memRepo) ReplaceModels(_ context.Context, id int64, _ uint, models []Model) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range models {
		models[i].CredentialID = id
	}
	r.models[id] = append([]Model(nil), models...)
	return nil
}

func (r *memRepo) SetModelAccess(_ context.Context, id int64, model, access, detail string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range r.models[id] {
		if m.ModelPublicID == model {
			r.models[id][i].Access = access
			r.models[id][i].AccessDetail = &detail
			if access == AccessDenied || access == AccessUnlisted {
				r.models[id][i].Enabled = false
			}
		}
	}
	return nil
}

func (r *memRepo) candidates(orgID uint, model string, activeOnly bool) []RouteCandidate {
	var out []RouteCandidate
	creds, _ := r.ListCredentials(context.Background(), orgID)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range creds {
		if activeOnly && c.Status != StatusActive {
			continue
		}
		for _, m := range r.models[c.ID] {
			if m.Enabled && (model == "" || m.ModelPublicID == model) {
				out = append(out, RouteCandidate{Credential: c, Model: m})
			}
		}
	}
	return out
}

func (r *memRepo) RouteCandidates(_ context.Context, orgID uint, model string) ([]RouteCandidate, error) {
	return r.candidates(orgID, model, false), nil
}

func (r *memRepo) OrgModels(_ context.Context, orgID uint) ([]RouteCandidate, error) {
	return r.candidates(orgID, "", false), nil
}

func (r *memRepo) MarkInvalid(_ context.Context, id int64, code, reason string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.creds[id]
	if !ok || c.Status != StatusActive {
		return false, nil
	}
	c.Status, c.InvalidReason, c.LastErrorCode = StatusInvalid, &reason, &code
	return true, nil
}

func (r *memRepo) RecordError(_ context.Context, id int64, code string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.creds[id]; ok {
		c.LastErrorCode = &code
	}
	return nil
}

func (r *memRepo) TouchUsed(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.creds[id]; ok {
		c.LastUsedAt = &at
	}
	return nil
}

func (r *memRepo) AppendEvent(_ context.Context, e Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}

func (r *memRepo) ListEvents(_ context.Context, id int64, _ int) ([]Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Event
	for _, e := range r.events {
		if e.CredentialID == id {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *memRepo) GetSettings(_ context.Context, orgID uint) (Settings, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.settings[orgID]; ok {
		return s, nil
	}
	return DefaultSettings(orgID), nil
}

func (r *memRepo) UpsertSettings(_ context.Context, s Settings) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings[s.OrganizationID] = s
	return nil
}

func priceKey(org uint, model string) string { return fmt.Sprintf("%d:%s", org, model) }

func (r *memRepo) CurrentPrices(_ context.Context, orgID uint) ([]PriceOverride, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PriceOverride
	for _, p := range r.prices {
		if p.OrganizationID == orgID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r *memRepo) CurrentPrice(_ context.Context, orgID uint, model string) (*PriceOverride, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.prices[priceKey(orgID, model)]; ok {
		return &p, nil
	}
	return nil, nil
}

func (r *memRepo) SetPrice(_ context.Context, p PriceOverride) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prices[priceKey(p.OrganizationID, p.ModelPublicID)] = p
	return nil
}

func (r *memRepo) ClearPrice(_ context.Context, orgID uint, model string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.prices, priceKey(orgID, model))
	return nil
}

func (r *memRepo) ListPrices(_ context.Context, ids []string) (map[string]ListPrice, error) {
	out := map[string]ListPrice{}
	for _, id := range ids {
		if lp, ok := r.list[id]; ok {
			out[id] = lp
		}
	}
	return out, nil
}

func (r *memRepo) CatalogIDs(_ context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		if r.catalog[id] {
			out[id] = true
		}
	}
	return out, nil
}

func (r *memRepo) CredentialRequests(context.Context, uint, time.Time) (map[int64]int64, error) {
	return map[int64]int64{}, nil
}
func (r *memRepo) ModelRequests(context.Context, uint, int64, time.Time) (map[string]int64, error) {
	return map[string]int64{}, nil
}
func (r *memRepo) UsageRows(context.Context, uint, time.Time, time.Time) ([]UsageRow, error) {
	return r.usage, nil
}
func (r *memRepo) ModelCost(context.Context, uint, string, time.Time) (int64, string, string, error) {
	return 10, "100", "80", nil
}
func (r *memRepo) UserEmails(context.Context, []uint) (map[uint]string, error) {
	return map[uint]string{}, nil
}
func (r *memRepo) OrgSummaries(context.Context, time.Time) ([]OrgSummary, error) { return nil, nil }

// fakeFeatures turns BYOK on for the listed orgs.
type fakeFeatures map[uint]bool

func (f fakeFeatures) FeatureEnabled(_ context.Context, orgID uint, _ string) (bool, error) {
	return f[orgID], nil
}

// fakeProber lists `listed` for any key starting "good", rejects the rest.
type fakeProber struct {
	listed []string
	denied map[string]bool
}

func (p fakeProber) ListModels(_ context.Context, _ Endpoint, secret string) ProbeResult {
	if !strings.HasPrefix(secret, "good") {
		return ProbeResult{Status: 401, Reason: "401 authentication_error"}
	}
	return ProbeResult{OK: true, Status: 200, LatencyMS: 12, Listed: p.listed, AccountLabel: "org-test"}
}

func (p fakeProber) CheckModel(_ context.Context, _ Endpoint, _ string, upstream string) (string, string) {
	if p.denied[upstream] {
		return AccessDenied, "403 permission_error"
	}
	return AccessVerified, ""
}

func pricing(in, out domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: in, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: out, Currency: "USD"},
		{Unit: domainmodel.Per1KCacheCreationTokens, Amount: in * 5 / 4, Currency: "USD"},
		{Unit: domainmodel.Per1KCacheReadTokens, Amount: in / 10, Currency: "USD"},
	}}
}

// fakeCipher stands in for the Claude Pool cipher (infra, which the domain
// may not import). Like AES-GCM with associated data, a ciphertext opens only
// under the AAD it was sealed with, so the domain's binding of a secret to its
// organization and key is still what the tests exercise.
type fakeCipher struct{}

func (fakeCipher) Encrypt(plaintext, aad string) (string, string, error) {
	return base64.StdEncoding.EncodeToString([]byte(aad + "\x00" + plaintext)), "v1", nil
}

func (fakeCipher) Decrypt(_, ciphertext, aad string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", err
	}
	sealedAAD, plaintext, ok := strings.Cut(string(raw), "\x00")
	if !ok || sealedAAD != aad {
		return "", errors.New("fake cipher: authentication failed")
	}
	return plaintext, nil
}

func (r *memRepo) ListForRekey(_ context.Context, current string, decryptable []string, limit int) ([]Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ok := map[string]bool{}
	for _, k := range decryptable {
		ok[k] = true
	}
	var out []Credential
	for _, c := range r.creds {
		if c.KeyID != current && ok[c.KeyID] && c.Ciphertext != "" && len(out) < limit {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *memRepo) UpdateCiphertext(_ context.Context, id int64, ciphertext, keyID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.creds[id]; ok {
		c.Ciphertext, c.KeyID = ciphertext, keyID
		c.UpdatedAt = c.UpdatedAt.Add(time.Nanosecond)
	}
	return nil
}

func (r *memRepo) ActiveCredentialsAfter(_ context.Context, afterID int64, limit int) ([]Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Credential
	for _, c := range r.creds {
		if c.ID > afterID && c.Status == StatusActive {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// rotatingCipher is fakeCipher with a current key id that can be moved, as
// after an encryption-key rotation; every earlier id stays readable.
type rotatingCipher struct{ current string }

func (c *rotatingCipher) Encrypt(plaintext, aad string) (string, string, error) {
	ct, _, err := fakeCipher{}.Encrypt(plaintext, aad)
	return ct, c.current, err
}
func (c *rotatingCipher) Decrypt(keyID, ciphertext, aad string) (string, error) {
	return fakeCipher{}.Decrypt(keyID, ciphertext, aad)
}
func (c *rotatingCipher) CurrentKeyID() string        { return c.current }
func (c *rotatingCipher) DecryptableKeyIDs() []string { return []string{"v1", "v2"} }

func (r *memRepo) PlatformRoutable(_ context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		if !r.keyOnly[id] {
			out[id] = true
		}
	}
	return out, nil
}

func (r *memRepo) BudgetSplit(context.Context, uint) ([]BudgetSplitLine, error) {
	return r.budgets, nil
}

func (r *memRepo) MemberUsage(context.Context, uint, time.Time, time.Time, int) ([]MemberUsageRow, error) {
	return r.members, nil
}
