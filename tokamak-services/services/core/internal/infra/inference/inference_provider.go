package inference

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/router"
	httpclients "tokamak/core/internal/utils/httpclients"
	chatclient "tokamak/core/internal/utils/httpclients/chat"

	"resty.dev/v3"
)

type InferenceProvider struct {
	capacity *trafficlimit.Service
	// cooldownMax is READ PER 429, never captured. It bounds how long one
	// upstream refusal parks a provider for every caller, so an operator
	// shortening it is usually doing so DURING the outage it is causing — a
	// value fixed at construction would make them wait for a restart to end an
	// incident. See cooldownMaxNow.
	cooldownMax func() time.Duration
	// keepAlive and idleTimeout are read per forward for the same reason: they
	// are the switches an operator reaches for while streams are failing.
	keepAlive            func() time.Duration
	idleTimeout          func() time.Duration
	earlyCommit          func() time.Duration
	nativePool           *claudepool.Service
	streamTimeout        time.Duration
	router               domainmodel.EndpointRouter
	providerAPIKeyClient *auth.ProviderAPIKeyClient
}

func NewInferenceProvider(cfg *config.Config) *InferenceProvider {
	timeout := defaultStreamTimeout
	if cfg != nil && cfg.StreamTimeout > 0 {
		timeout = cfg.StreamTimeout
	}
	if cfg != nil {
		warnClampedStreamSetting("STREAM_KEEPALIVE_INTERVAL", cfg.StreamKeepAliveInterval, config.MinStreamKeepAliveInterval, config.MaxStreamKeepAliveInterval)
		warnClampedStreamSetting("STREAM_IDLE_TIMEOUT", cfg.StreamIdleTimeout, config.MinStreamIdleTimeout, config.MaxStreamIdleTimeout)
		warnClampedStreamSetting("STREAM_EARLY_COMMIT_AFTER", cfg.StreamEarlyCommitAfter, config.MinStreamEarlyCommitAfter, config.MaxStreamEarlyCommitAfter)
		if cfg.StreamEarlyCommitAfter > 0 && cfg.StreamKeepAliveInterval <= 0 {
			log.Warn().Msg("STREAM_EARLY_COMMIT_AFTER is set but STREAM_KEEPALIVE_INTERVAL is 0: " +
				"early commit needs keep-alives and is off")
		}
	}

	// The boot value is not read here: cooldownMaxNow resolves it from the
	// runtime snapshot on every use, and that snapshot starts as this cfg.
	return &InferenceProvider{
		streamTimeout:        timeout,
		cooldownMax:          runtimeCooldownMax,
		keepAlive:            runtimeStreamKeepAlive,
		idleTimeout:          runtimeStreamIdleTimeout,
		earlyCommit:          runtimeStreamEarlyCommit,
		router:               router.NewRoundRobinRouter(),
		providerAPIKeyClient: auth.NewProviderAPIKeyClient(cfg),
	}
}

func (ip *InferenceProvider) GetChatModelClient(ctx context.Context, provider *domainmodel.Provider) (*chatclient.ChatModelClient, error) {
	client, selectedURL, err := ip.createRestyClient(ctx, provider)
	if err != nil {
		return nil, err
	}

	clientName := provider.DisplayName
	return chatclient.NewChatModelClient(client, clientName, selectedURL), nil
}

func (ip *InferenceProvider) ListModels(ctx context.Context, provider *domainmodel.Provider) ([]chatclient.Model, error) {
	if domainmodel.NativeModelsEnabled(provider) {
		return ip.listNativeModels(ctx, provider)
	}
	modelClient, err := ip.GetChatModelClient(ctx, provider)
	if err != nil {
		return nil, err
	}

	resp, err := modelClient.ListModels(ctx)
	if err != nil {
		return nil, err
	}

	return resp.Data, nil
}

func (ip *InferenceProvider) ListModelsWithAPIKey(ctx context.Context, provider *domainmodel.Provider, apiKey string) ([]chatclient.Model, error) {
	client, selectedURL, err := ip.createRestyClientWithKey(ctx, provider, credentialsource.ProviderKey(apiKey))
	if err != nil {
		return nil, err
	}

	modelClient := chatclient.NewChatModelClient(client, provider.DisplayName, selectedURL)
	resp, err := modelClient.ListModels(ctx)
	if err != nil {
		return nil, err
	}

	return resp.Data, nil
}

func (ip *InferenceProvider) createRestyClient(ctx context.Context, provider *domainmodel.Provider) (*resty.Client, string, error) {
	return ip.createRestyClientWithKey(ctx, provider, nil)
}

// createRestyClientWithKey builds the upstream client. cred selects the secret and
// its scheme (domain/credentialsource): nil means the provider row's own key in
// its native per-kind header; a Claude Pool credential arrives as SchemeBearer.
func (ip *InferenceProvider) createRestyClientWithKey(ctx context.Context, provider *domainmodel.Provider, cred *credentialsource.Credential) (*resty.Client, string, error) {
	clientName := fmt.Sprintf("%sClient", provider.PublicID)

	requestID := ""
	if rid, ok := ctx.Value("request_id").(string); ok {
		requestID = rid
	}

	endpoints := provider.GetEndpoints()
	selectedURL, err := ip.router.NextEndpoint(provider.PublicID, endpoints)
	if err != nil {
		switch {
		case errors.Is(err, domainmodel.ErrNoEndpoints):
			return nil, "", platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation, "provider has no endpoints configured", err, "0af7cb2b-9c15-4ac9-9a32-8b7d50505145")
		case errors.Is(err, domainmodel.ErrNoHealthyEndpoints):
			log.Error().
				Str("provider_id", provider.PublicID).
				Str("provider_name", provider.DisplayName).
				Str("request_id", requestID).
				Int("total_endpoints", len(endpoints)).
				Msg("[inference] all endpoints unhealthy, using fallback base URL")
		default:
			log.Error().
				Err(err).
				Str("provider_id", provider.PublicID).
				Str("provider_name", provider.DisplayName).
				Str("request_id", requestID).
				Msg("[inference] unexpected endpoint selection error, using fallback")
		}
	}

	if selectedURL == "" {
		selectedURL = provider.BaseURL
		if selectedURL == "" {
			return nil, "", platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation, "provider has no base URL configured", nil, "f646b2f0-b8f0-44c1-8b5b-9e1a45c03684")
		}
	}

	log.Debug().
		Str("provider_id", provider.PublicID).
		Str("provider_name", provider.DisplayName).
		Str("selected_url", selectedURL).
		Str("request_id", requestID).
		Int("total_endpoints", len(endpoints)).
		Bool("has_multiple", provider.HasMultipleEndpoints()).
		Msg("selected endpoint for request")

	client := httpclients.NewClient(clientName)
	client.SetBaseURL(selectedURL)

	// Determine the credential: use the one handed in if any, otherwise resolve
	// the provider's stored key (auth-service marker → fetch; legacy ciphertext →
	// local decrypt).
	var apiKey string
	scheme := credentialsource.SchemeAPIKey
	if cred != nil {
		apiKey = cred.Secret
		if cred.Scheme != "" {
			scheme = cred.Scheme
		}
	} else {
		resolved, err := ip.providerAPIKeyClient.ResolveAPIKey(ctx, provider.EncryptedAPIKey, provider.PublicID)
		if err != nil {
			return nil, "", platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to resolve provider API key")
		}
		apiKey = resolved
	}

	// Set authorization header, using the scheme each provider kind expects.
	// SchemeBearer overrides the per-kind switch: a Claude subscription
	// setup-token is accepted by api.anthropic.com only as Authorization: Bearer
	// (x-api-key answers 401), and still wants Anthropic-Version.
	if strings.TrimSpace(apiKey) != "" && strings.ToLower(apiKey) != "none" && scheme == credentialsource.SchemeBearer {
		client.SetHeader("Authorization", fmt.Sprintf("Bearer %s", apiKey))
		if provider.Kind == domainmodel.ProviderAnthropic {
			client.SetHeader("Anthropic-Version", "2023-06-01")
		}
	} else if strings.TrimSpace(apiKey) != "" && strings.ToLower(apiKey) != "none" {
		switch provider.Kind {
		case domainmodel.ProviderAzureOpenAI:
			client.SetHeader("api-key", apiKey)
		case domainmodel.ProviderAnthropic:
			client.SetHeader("X-API-Key", apiKey)
			client.SetHeader("Anthropic-Version", "2023-06-01")
		case domainmodel.ProviderCohere:
			client.SetHeader("Authorization", fmt.Sprintf("Bearer %s", apiKey))
		default:
			client.SetHeader("Authorization", fmt.Sprintf("Bearer %s", apiKey))
		}
	}

	return client, selectedURL, nil
}
