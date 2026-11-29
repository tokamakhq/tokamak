package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/gateway/internal/delegation"
)

// The gateway holds no database, so the only way an admin edit can reach it is
// to ask the service that does. This poller is that ask: it reads the override
// set core is holding for "gateway" and publishes it into the traffic plane.
//
// It is a GET on a fixed interval rather than a push, because push would need
// core to know where every gateway replica is and to retry each one — a
// delivery guarantee core would then have to hold. A poll makes each replica
// responsible for its own currency, which is also what makes a replica that
// was unreachable, or one that started five minutes ago, converge without
// anybody replaying anything at it.
//
// runtimeConfigServiceName is the name core files these settings under. It is
// the service identity, not the hostname: every replica polls the same row.
const runtimeConfigServiceName = "gateway"

// runtimeConfigMaxBody bounds the response. The payload is a dozen short
// key/value pairs; anything near this is a protocol error, and reading it into
// memory unbounded would make the settings endpoint a way to pressure the
// gateway rather than configure it.
const runtimeConfigMaxBody = 64 << 10

type runtimeConfigResponse struct {
	Service     string            `json:"service"`
	Fingerprint string            `json:"fingerprint"`
	Settings    map[string]string `json:"settings"`
}

type runtimeConfigPoller struct {
	url    string
	client *http.Client
	minter *delegation.Minter
	plane  *trafficPlane

	// applied is the fingerprint of the snapshot currently published. Core
	// digests the DELIVERED CONTENT, so this only moves when something the
	// gateway actually cares about changed — a core-only setting edited in the
	// same console does not churn it.
	applied string
	// unsupported latches the "core does not serve this endpoint" case so a
	// version skew logs once instead of every interval, forever.
	unsupported bool
}

func startRuntimeConfigPoller(ctx context.Context, cfg Config, minter *delegation.Minter, plane *trafficPlane) {
	if plane == nil {
		return
	}
	if !cfg.RuntimeConfigEnabled {
		log.Info().Msg("runtime traffic config: disabled; running the deployed settings")
		return
	}
	coreURL := strings.TrimRight(strings.TrimSpace(cfg.CoreURL), "/")
	if coreURL == "" {
		log.Warn().Msg("runtime traffic config: TOKAMAK_CORE_URL not set; running the deployed settings")
		return
	}
	if minter == nil {
		log.Warn().Msg("runtime traffic config: minter unavailable; running the deployed settings")
		return
	}
	p := &runtimeConfigPoller{
		url:    coreURL + "/v1/internal/runtime-config/" + runtimeConfigServiceName,
		client: &http.Client{Timeout: 10 * time.Second},
		minter: minter,
		plane:  plane,
	}
	interval := cfg.RuntimeConfigPollInterval
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			// Poll BEFORE the first tick so a restarting replica converges on
			// the current settings immediately, rather than serving one
			// interval of stale limits every time a pod comes up.
			p.pollOnce(ctx)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// pollOnce fetches and, if anything changed, publishes.
//
// Every failure below keeps the snapshot already published. That asymmetry is
// the whole safety argument: an unreachable core, an expired token or a
// malformed body must read as "no news", never as "the operator cleared every
// override" — which is what applying an empty set on error would mean, and it
// would remove the gateway's limits during exactly the incident when they
// matter most.
func (p *runtimeConfigPoller) pollOnce(ctx context.Context) {
	payload, err := p.fetch(ctx)
	if err != nil {
		return
	}
	if payload.Fingerprint == p.applied {
		return
	}
	p.plane.apply(payload.Settings)
	setEnvironmentOverrides(payload.Settings)
	p.applied = payload.Fingerprint
}

func (p *runtimeConfigPoller) fetch(ctx context.Context) (*runtimeConfigResponse, error) {
	requestID := uuid.NewString()
	token, err := p.minter.Mint(delegation.MintRequest{
		Subject:     "0",
		Type:        pkgdelegation.PrincipalService,
		Email:       "tokamak-gateway@corp.test",
		Audience:    contract.AudienceCore,
		Purpose:     contract.PurposeCoreAccess,
		Permissions: []string{contract.PurposeCoreAccess},
		RequestID:   requestID,
		TTL:         60 * time.Second,
	})
	if err != nil {
		log.Warn().Err(err).Msg("runtime traffic config: mint token failed")
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		log.Warn().Err(err).Msg("runtime traffic config: build request failed")
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Request-ID", requestID)
	resp, err := p.client.Do(req)
	if err != nil {
		log.Warn().Err(err).Msg("runtime traffic config: GET failed; keeping the current settings")
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// Core has no settings surface for this service: either it predates
		// the endpoint, or the allowlist no longer names the gateway. Neither
		// is a reason to drop overrides that are already applied — a rolling
		// core deploy would otherwise flap the limits on every replica.
		if !p.unsupported {
			p.unsupported = true
			log.Warn().Str("url", p.url).
				Msg("runtime traffic config: core serves no settings for this service; keeping the current settings")
		}
		return nil, fmt.Errorf("runtime config unsupported")
	}
	p.unsupported = false
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		log.Warn().
			Int("status", resp.StatusCode).
			Str("url", p.url).
			Str("body", strings.TrimSpace(string(body))).
			Msg("runtime traffic config: non-200 from core; keeping the current settings")
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, runtimeConfigMaxBody+1))
	if err != nil {
		log.Warn().Err(err).Msg("runtime traffic config: read body failed")
		return nil, err
	}
	if len(raw) > runtimeConfigMaxBody {
		log.Warn().Int("limit", runtimeConfigMaxBody).
			Msg("runtime traffic config: response too large; keeping the current settings")
		return nil, fmt.Errorf("response too large")
	}
	var payload runtimeConfigResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		log.Warn().Err(err).Msg("runtime traffic config: malformed response; keeping the current settings")
		return nil, err
	}
	// A snapshot addressed to another service must never be applied. The
	// runtime names are unique across services precisely so a mix-up cannot
	// land silently, but checking the envelope catches it one step earlier and
	// without relying on that uniqueness holding forever.
	if payload.Service != runtimeConfigServiceName {
		log.Warn().Str("service", payload.Service).
			Msg("runtime traffic config: response addressed to another service; ignoring")
		return nil, fmt.Errorf("wrong service %q", payload.Service)
	}
	if payload.Fingerprint == "" {
		// Without a fingerprint every poll would look like a change and
		// re-publish a snapshot, which is cheap but makes the applied log line
		// meaningless as a record of when settings actually moved.
		log.Warn().Msg("runtime traffic config: response carries no fingerprint; ignoring")
		return nil, fmt.Errorf("missing fingerprint")
	}
	return &payload, nil
}
