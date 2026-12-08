package inference

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
	"tokamak/core/internal/domain/trafficlimit"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/trace"
)

// PassthroughUsage is what a passthrough forward manages to learn about token
// consumption. Every field is best-effort: a provider that reports no usage
// leaves Found false, and billing falls back to whatever the caller estimated.
type PassthroughUsage struct {
	ErrorClass   string
	FinishReason string
	Found        bool
	// PromptTokens is the prompt figure DISJOINT from CacheReadTokens, because
	// that is the shape the price catalog charges: per_1k_prompt_tokens and
	// per_1k_cache_read_tokens are separate lines. The two dialects arrive
	// differently — Anthropic's cache classes are already disjoint from
	// input_tokens, OpenAI's cached_tokens is a SUBSET of prompt_tokens — and
	// wireUsage normalizes both onto this shape. See mergeWireUsage.
	PromptTokens     int
	CompletionTokens int
	// Images is the number of entries in a JSON response's top-level `data`
	// array: what an Images API answer (`/images/generations`, `/images/edits`)
	// produced. It is the evidence for the per_image unit, so a response that
	// carries images counts as Found even when the upstream sent no usage block.
	// Zero on every other dialect.
	Images int
	// AudioSeconds is the billed duration a transcription reported in its
	// `usage: {"type": "duration", "seconds": n}` block, rounded up to whole
	// seconds. Zero on every other dialect.
	AudioSeconds int
	// CacheReadTokens and CacheWriteTokens are the two cache classes, and they are
	// NOT optional extras on a billed row.
	//
	// This scanner used to have no field for either, so `cache_read_input_tokens`
	// and `cache_creation_input_tokens` could not even be decoded. Under
	// Anthropic's schema those are disjoint from `input_tokens`, so a cached Claude
	// Code forward reporting 120k cache-read, 8k cache-creation and 4 input was
	// charged for FOUR prompt tokens: about $0.000012 against a real ~$0.066 — and
	// recorded as a fully-evidenced capture with loss_kind NONE, so nothing alerted
	// and `token_usage.cache_read_tokens` was 0 on every passthrough row.
	CacheReadTokens  int
	CacheWriteTokens int
	// CacheWrite1hTokens is the part of CacheWriteTokens that was written with a
	// one-hour TTL (Anthropic's usage.cache_creation.ephemeral_1h_input_tokens).
	// It is a SUBSET of CacheWriteTokens, not a fifth class, so every total above
	// is unchanged by it; the rest of CacheWriteTokens is 5m. An upstream that
	// reports only the flat cache_creation_input_tokens leaves it zero, and those
	// writes are metered as 5m.
	CacheWrite1hTokens int
	// Inconsistent marks a report that contradicts its own schema — a negative
	// count, or an OpenAI `cached_tokens` larger than the `prompt_tokens` it is a
	// subset of. It is REFUSED rather than repaired: clamping a negative
	// difference to zero prices the whole prompt at the cache-read rate and
	// manufactures a charge from a breakdown the provider never reported. Evidence
	// that does not satisfy the dialect's own schema is not evidence, so it takes
	// AT-39's default rule.
	Inconsistent bool
	// Contradiction is what the provider actually sent, kept so the log names the
	// anomaly rather than the value we happened to derive from it.
	Contradiction string
	// Model is the model id the upstream echoed back, when it sent one. Recorded
	// for observability only — passthrough never rewrites it.
	Model string
	// DurationMs is upstream dispatch → last byte copied; FirstByteMs is
	// dispatch → first response byte written to the client (the passthrough
	// TTFT). Zero means unmeasured.
	DurationMs  int
	FirstByteMs int
	// UpstreamStatus is the HTTP status the provider answered with, or 0 when
	// no status line was ever obtained (the forward failed before one arrived).
	// Passthrough relays that status to the client verbatim, so it usually
	// equals the row's status — but the ONE case where they differ is the one
	// worth telling apart: a 502 the upstream said versus a 502 core
	// synthesized because the upstream was unreachable. The recorder writes
	// this into token_usage.upstream_status and leaves it NULL for the
	// synthesized case, so the column is the "did we reach them" marker.
	UpstreamStatus int
	// ResponseHeader is the upstream response header set as observed by core,
	// for a credential source to read rate-limit and utilization figures. The
	// client-facing copy is written by copyResponseHeaders, which strips the
	// pooled account's own headers when a pool credential served the forward.
	ResponseHeader http.Header
	// ErrorBody is the head of the upstream body when the status was >= 400,
	// so a credential source can tell a real rate limit from Anthropic's
	// identity-shape rejection (which says only "Error"). Empty on success.
	ErrorBody string
	// ResponseID is the upstream's own id for what it produced (`id` on an
	// OpenAI completion or Responses object, `message.id` on an Anthropic
	// stream), when one was seen. Lets a later request that names that id be
	// routed to the same provider.
	ResponseID string
	// BodyHead is the first PassthroughRequest.CaptureBody bytes of the decoded
	// upstream body, for archival. Nil when nothing was asked for.
	BodyHead []byte
	// Credential is the credential that produced the response the client saw —
	// the last one tried when RetryCredential rotated. Nil is the provider key.
	Credential *credentialsource.Credential
	// EarlyCommitted is set when core started the stream before the upstream
	// answered (earlyCommit): the client got Tokamak's headers, not the
	// upstream's, so the request id it saw is the gateway's.
	EarlyCommitted bool
}

// TotalTokens is the volume this forward consumed, summed across ALL FOUR
// disjoint classes so it cannot disagree with them.
//
// It is what the usage-limit reservation is finalized at, and it used to be
// `prompt + completion` — which silently excluded the cache classes once they
// were decodable, letting a heavily cached caller consume 128k tokens against a
// limit that recorded 12.
func (u *PassthroughUsage) TotalTokens() int {
	if u == nil {
		return 0
	}
	return u.PromptTokens + u.CompletionTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// LimitTokens is the figure a usage-limit reservation is finalized at, and the
// total the usage row records.
//
// For a CONSISTENT report it is TotalTokens: all four classes, for the reason
// given there. For a report that contradicts itself — a negative count, or an
// OpenAI `cached_tokens` larger than the prompt it is a subset of — the four
// figures cannot all be true, and summing them anyway lets a malformed upstream
// count finalize a limit far from what was consumed: a negative class releases
// more quota than the request used, and an overlapping cache class charges the
// same tokens twice. The money path already refuses to RATE such a report
// (`UsageKnown: !Inconsistent`, settled through `limitTotalFor`'s unrated
// branch); this is the same rule for the quota, on the path that has no gate to
// apply it. The unrated branch's shape: the headline pair plus the cache-write
// class, which is disjoint in every dialect that reports it, each clamped at
// zero — never negative, never doubled. Cache-read is left out because in a
// contradicted OpenAI report it IS the contradicted figure, and in Anthropic's
// disjoint schema a contradiction is a negative count, never an overlap.
func (u *PassthroughUsage) LimitTokens() int {
	if u == nil {
		return 0
	}
	if !u.Inconsistent {
		return u.TotalTokens()
	}
	return clampNonNegative(u.PromptTokens) + clampNonNegative(u.CompletionTokens) +
		clampNonNegative(u.CacheWriteTokens)
}

func clampNonNegative(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// hopByHopHeaders must not be forwarded across a proxy hop (RFC 7230 §6.1).
// Connection-specific by definition; copying them corrupts framing.
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// callerAuthHeaders carry the CALLER's credential. They are dropped and
// replaced with the provider's own — an upstream must never see a Tokamak API
// key or delegation JWT.
var callerAuthHeaders = []string{
	"Authorization",
	"X-Api-Key",
	"Cookie",
	"X-Auth-Method",
}

// callerIdentityHeaders are set on the request by core's own auth middleware
// (and by the gateway before it) once the caller is known: who they are, their
// email, scopes and organization. They exist for core's handlers, not for the
// provider — a third-party model API has no business learning a member's email
// or org id — so a forward drops them along with the X-Tokamak-Authz-* family.
var callerIdentityHeaders = []string{
	"X-Principal-Id",
	"X-User-ID",
	"X-User-Subject",
	"X-User-Username",
	"X-User-Email",
	"X-Scopes",
	"X-Tokamak-Authz-Organization-ID",
}

// tokamakClientHeaders are Tokamak's own request metadata: the launch and run
// ids `tokamak launch` and the outcome API mint, the workload class, the
// client name the launchers declare, the request tags and the member's data
// capture choice (docs/reference/tags.md). Core reads them for usage attribution
// (handlers/usagemeta, outcomes) and no upstream does, so a forward drops them
// rather than leak internal identifiers to a third party.
//
// Deliberately NOT here: X-Claude-Code-Session-Id (an upstream model relay
// uses it for session affinity), the anthropic-* family
// (part of the Messages API), and x-codex-turn-metadata (the relay reads it,
// optionally scrubs it, and forwards it upstream; stripping it here would
// change what the relay sends upstream).
var tokamakClientHeaders = []string{
	"X-Tokamak-Launch-Id",
	"X-Tokamak-Run-Id",
	"X-Tokamak-Workload-Class",
	"X-Client-Name",
	"X-Tokamak-Tag",
	"Tokamak-Tag",
	"X-Tokamak-Capture",
}

// internalHeaderPrefix is the gateway → core authorization family; nothing
// under it may leave core.
const internalHeaderPrefix = "X-Tokamak-Authz-"

// PassthroughRequest describes one byte-for-byte forward.
type PassthroughRequest struct {
	CapacityLease  *trafficlimit.Lease
	CapacityTokens int64
	Provider       *domainmodel.Provider
	// Path is appended to the provider's selected endpoint, e.g. "/messages"
	// or "/chat/completions". The endpoint already carries the API version
	// prefix (base_url is ".../v1"), matching how the non-passthrough clients
	// build their URLs.
	Path string
	// Body is the caller's request body, unmodified. Forwarded verbatim.
	Body []byte
	// Header is the caller's request header set. Hop-by-hop and caller-auth
	// headers are removed; everything else (including anthropic-version,
	// anthropic-beta and Accept) is forwarded as sent.
	Header http.Header
	// Credential, when set, replaces the provider row's own key (domain/
	// credentialsource). The Claude Pool sets it; nil is today's behaviour.
	Credential *credentialsource.Credential
	Method     string
	// ResponseHeader is added to the client-facing response on top of the
	// upstream's own headers (the forward's generation id). Headers, never body.
	ResponseHeader http.Header
	// RetryCredential, when set, is asked once per upstream credential
	// rejection (401, 403, 429) BEFORE anything is written to the client: it
	// receives the status, headers and the head of the error body and answers
	// with the next credential to try, or false to relay this answer as is.
	// The Claude Pool rotates through its tokens here. The request bytes are
	// re-sent unchanged; only the credential differs.
	RetryCredential func(status int, header http.Header, errorBody string) (*credentialsource.Credential, bool)
	// CaptureBody asks for the first N bytes of the upstream body to be kept
	// on PassthroughUsage.BodyHead (archival). 0 keeps nothing.
	CaptureBody int
	// Model is the model id the UPSTREAM sees — the rewritten name where one
	// was applied, the caller's otherwise. It scopes the capacity bucket a 429
	// parks, so it has to be the name the provider is rate-limiting, not the
	// one the caller happened to type.
	//
	// Empty is tolerated and falls back to parking the endpoint; see
	// cooldownBuckets.
	Model string
	// AbandonOnRejection, when set, is asked about every upstream answer the
	// credential could not serve (401, 403, 429, 5xx) BEFORE anything is
	// written to the client — never after an early commit started the stream. Answering true returns an *AbandonedError instead
	// of relaying the answer, so the caller can serve the request another way —
	// an organization's own key (bring your own key) falling back to Tokamak
	// capacity. Nothing reaches the client on that path.
	AbandonOnRejection func(status int) bool
	// SessionKey is the request's routing-only session key
	// (domain/sessionrouting Endpoint: HMAC over the organization and the
	// client's session). When set, the endpoint is chosen by rendezvous
	// hashing with bounded load instead of round-robin, so a session's turns
	// stay on the replica holding its prefix cache. Zero keeps round-robin.
	// It is internal: nothing about it is sent upstream.
	SessionKey sessionrouting.Key
	// Stream is whether the caller asked for a streamed response. It lets a
	// forward on one of the three dialects start the stream itself when the
	// upstream is slow to answer (earlyCommit); false keeps every other
	// forward exactly as it was.
	Stream bool
	// Output, when set, rewrites a successful answer on its way to the client
	// (guardrails: restore cloaked stand-ins, mask or block output). Usage is
	// still metered from the provider's own bytes. nil keeps the answer
	// byte-for-byte, which is every forward without output guardrails.
	Output ResponseFilter
}

// ResponseFilter rewrites an answer for the client. Body handles a complete
// non-streaming JSON answer (returning the status and body to send); Stream
// wraps the client writer of an event stream (Close flushes what it held).
type ResponseFilter interface {
	Body(status int, body []byte) (int, []byte)
	Stream(dst io.Writer) io.WriteCloser
	// Unfilterable is asked when an answer cannot be screened (too large to
	// hold, an encoding core cannot decode): refuse false relays it as is,
	// otherwise status and body replace it.
	Unfilterable() (status int, body []byte, refuse bool)
}

// readCloser reads a decoded answer and closes the provider's body.
type readCloser struct {
	io.Reader
	io.Closer
}

// maxFilteredBody bounds a non-streaming answer held for output guardrails;
// a larger one follows the filter's Unfilterable answer.
const maxFilteredBody = 32 << 20

// AbandonedError is ForwardPassthrough's answer when AbandonOnRejection took
// an upstream rejection back: nothing was written, and the caller owns the
// request again. It carries what the upstream said so the credential source
// can still observe it.
type AbandonedError struct {
	Status    int
	Header    http.Header
	ErrorBody string
}

func (e *AbandonedError) Error() string {
	return fmt.Sprintf("passthrough abandoned after upstream %d", e.Status)
}

// isAbandonable is the status set AbandonOnRejection is consulted for: the
// credential rejections, a 404 (the account does not have the model), and 5xx.
func isAbandonable(status int) bool {
	return isCredentialRejection(status) || status == http.StatusNotFound || status >= http.StatusInternalServerError
}

// rejectionBodyCap bounds how much of a rejected attempt's body is read before
// deciding to rotate credentials; Anthropic's shape rejection is a few bytes and
// a rate-limit envelope is well under a kilobyte.
const rejectionBodyCap = 4096

// maxCredentialRotations is a defensive ceiling on RetryCredential rotations per
// forward. The credential source bounds itself (the Claude Pool's per-request
// retry cap); this exists so a hook that never declines still terminates.
const maxCredentialRotations = 2

// isCredentialRejection is the status set RetryCredential is consulted for.
func isCredentialRejection(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests
}

// sessionPicker is the session-aware endpoint choice infra/router provides.
// Declared here so a test router that only round-robins still works.
type sessionPicker interface {
	Pick(providerID string, endpoints domainmodel.EndpointList, key sessionrouting.Key) (string, func(), error)
}

// pickEndpoint chooses the endpoint for one forward; release (never nil)
// ends its in-flight count.
func (ip *InferenceProvider) pickEndpoint(providerID string, endpoints domainmodel.EndpointList, key sessionrouting.Key) (string, func(), error) {
	if p, ok := ip.router.(sessionPicker); ok {
		return p.Pick(providerID, endpoints, key)
	}
	url, err := ip.router.NextEndpoint(providerID, endpoints)
	return url, func() {}, err
}

// ForwardPassthrough proxies one request to a provider with no transformation
// of the request at all, streams the response straight back to w, and reports
// whatever usage it could scrape on the way past.
//
// The response is copied to the client as it arrives — required for SSE, where
// buffering would destroy the streaming the caller asked for. Usage is
// extracted by tee'ing the same bytes through a scanner, so observing it never
// changes what the caller receives.
//
// Returns the upstream status code (0 when the request never got that far) so
// the caller can record it. Once the first byte has been written, the status is
// already committed: a later read error can only be logged, not reported.
func (ip *InferenceProvider) ForwardPassthrough(
	ctx context.Context,
	w http.ResponseWriter,
	req PassthroughRequest,
) (int, *PassthroughUsage, error) {
	if req.Provider == nil {
		return 0, nil, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
			"passthrough requires a provider", nil, "0c7d2f61-8f4a-4b1e-9a35-4a1d6f0b2c73")
	}

	drainCtx, stopDrain := trafficlimit.DetachedContext(ctx, ip.exchangeCeiling())
	defer stopDrain()
	upstreamCtx, cancelUpstream := context.WithTimeout(drainCtx, ip.exchangeCeiling())
	defer cancelUpstream()
	endpoints := req.Provider.GetEndpoints()
	selectedURL, releaseEndpoint, err := ip.pickEndpoint(req.Provider.PublicID, endpoints, req.SessionKey)
	defer releaseEndpoint()
	if err != nil || selectedURL == "" {
		// Same fallback ladder as createRestyClientWithKey: an unhealthy or
		// unset endpoint list still tries base_url before giving up.
		selectedURL = req.Provider.BaseURL
		if selectedURL == "" {
			return 0, nil, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeValidation,
				"provider has no endpoints configured", err, "1d8e3a72-9b5c-4c2f-8b46-5b2e7a1c3d84")
		}
	}

	base := strings.TrimRight(selectedURL, "/")
	path := "/" + strings.TrimLeft(req.Path, "/")
	// DeepSeek serves the Anthropic dialect under a separate versioned prefix.
	if (base == "https://api.deepseek.com/v1" || base == "https://api.deepseek.com") &&
		(path == "/messages" || path == "/messages/count_tokens") {
		base = "https://api.deepseek.com/anthropic/v1"
	}
	target := base + path

	cred := req.Credential
	if cred == nil {
		apiKey, err := ip.providerAPIKeyClient.ResolveAPIKey(ctx, req.Provider.EncryptedAPIKey, req.Provider.PublicID)
		if err != nil {
			return 0, nil, platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to resolve provider API key")
		}
		cred = credentialsource.ProviderKey(apiKey)
	}

	method := req.Method
	if method == "" {
		method = http.MethodPost
	}

	client := upstreamClient
	idleTimeout := ip.idleTimeoutNow()
	// Upstream timing and one span per attempt; see
	// passthrough_timing.go. None of it touches the request or the answer.
	endpoint := inferencemetrics.EndpointFamily(req.Path)
	var (
		headersAt   time.Time
		attempt     int
		attemptSpan trace.Span
	)
	dispatchStart := time.Now()
	var firstByteAt time.Time
	// dataWriter is the client writer every upstream byte goes through; it
	// stamps the first-byte time, which keep-alives bypass.
	dataWriter := newFlushWriter(w, func() { firstByteAt = time.Now() })
	var commit *earlyCommit
	if req.Stream {
		// Early commit needs keep-alives: a stream started with nothing to
		// follow would be cut by the edge's idle timeout all the same. So
		// STREAM_KEEPALIVE_INTERVAL=0 turns both off (see config).
		keepAliveEvery := ip.keepAliveNow()
		if after := ip.earlyCommitNow(); after > 0 && keepAliveEvery > 0 {
			if d := streamDialectOf(req.Path); d != "" {
				commit = &earlyCommit{w: w, after: after, start: dispatchStart, dialect: d,
					interval: keepAliveEvery, header: req.ResponseHeader, data: dataWriter, model: req.Model}
				defer commit.stop()
			}
		}
	}
	// failed is every error return from here on: before the stream was started
	// it is the forward error it always was; after, the client already has a
	// 200, so it gets an error event and the caller a CommittedStreamError.
	var idle *idleWatch
	failed := func(err error, message string) (int, *PassthroughUsage, error) {
		if commit.committed() {
			inferencemetrics.ObserveStreamEnd(streamEndReason(ctx.Err() != nil, true, idle.Fired(), upstreamCtx.Err()))
			commit.fail(http.StatusBadGateway, nil, message)
			return 0, nil, &CommittedStreamError{Cause: err}
		}
		return 0, nil, err
	}
	var (
		resp *http.Response
		// replay is the head of a rejected attempt's body that was read to decide
		// on rotation and must still reach the client when rotation stops.
		replay    []byte
		rotations int
	)
	// The open attempt's span (the relayed one, or one handed back) ends
	// with the function; a rotated or failed attempt ended its own.
	defer func() {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		endAttemptSpan(attemptSpan, status)
	}()
	lease := req.CapacityLease
	defer func() { lease.Release() }()
	for {
		if ip.capacity != nil && lease == nil {
			var capacityErr error
			cred, lease, capacityErr = ip.ReservePassthrough(upstreamCtx, req.Provider, cred, req.CapacityTokens, req.Model)
			if capacityErr != nil {
				return failed(capacityErr, "the provider has no capacity for this request right now")
			}
		}
		attemptCtx, stopAttempt := lease.KeepAlive(upstreamCtx)
		defer stopAttempt()
		attempt++
		attemptCtx, attemptSpan = startAttemptSpan(attemptCtx, attempt, endpoint, req.Stream, string(req.Provider.Kind))
		// bytes.NewReader, not strings.NewReader(string(...)): the latter copies the
		// whole body just to wrap it, which matters for a proxy carrying multi-MiB
		// requests. Rebuilt per attempt because a body reader is single-use.
		// The trace only counts whether the connection was a pooled one
		// (tokamak_upstream_conn_reused_total); it changes nothing on the wire.
		upstreamReq, err := http.NewRequestWithContext(httptrace.WithClientTrace(attemptCtx, upstreamConnTrace), method, target, bytes.NewReader(req.Body))
		if err != nil {
			return failed(platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to build passthrough request"),
				"the request could not be sent to the provider")
		}
		copyForwardableHeaders(req.Header, upstreamReq.Header)
		applyProviderAuth(upstreamReq.Header, req.Provider, cred)
		// Content-Length must describe the body we actually send, not whatever the
		// caller declared (a proxy in front of us may have re-chunked it).
		upstreamReq.ContentLength = int64(len(req.Body))

		// The idle clock starts with the first attempt and restarts with each
		// one; admission above is not upstream silence.
		if idle == nil && idleTimeout > 0 {
			idle = newIdleWatch(idleTimeout, cancelUpstream)
			defer idle.Stop()
		} else {
			idle.Touch()
		}
		resp, err = commit.do(client, upstreamReq)
		if err != nil {
			endAttemptSpan(attemptSpan, 0)
			attemptSpan = nil
			message := "the provider did not answer"
			if idle.Fired() {
				err = errStreamIdle
				message = "the provider sent nothing for " + idleTimeout.String()
			}
			return failed(platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "passthrough request failed"), message)
		}
		idle.Touch()
		headersAt = time.Now()
		if ip.capacity != nil && resp.StatusCode == http.StatusTooManyRequests {
			buckets := ip.cooldownBuckets(req.Provider, cred, req.Model)
			park := retryDelay(resp.Header, ip.cooldownMaxNow())
			if cooldownErr := ip.capacity.Cooldown(upstreamCtx, buckets, park); cooldownErr != nil {
				log.Error().Err(cooldownErr).Msg("could not persist upstream capacity cooldown")
			} else {
				// What was stored, after the store's own clamp — not what the
				// upstream asked for.
				inferencemetrics.ObserveCooldownPark(string(req.Provider.Kind), trafficlimit.ClampCooldown(park))
			}
		}
		// Only while nothing has been written: once core started the stream
		// (earlyCommit), the client holds a 200 and the rejection is relayed as
		// an error event like any other; there is no request left to hand back.
		if req.AbandonOnRejection != nil && !commit.committed() && isAbandonable(resp.StatusCode) && req.AbandonOnRejection(resp.StatusCode) {
			head, _ := io.ReadAll(io.LimitReader(resp.Body, rejectionBodyCap))
			header := resp.Header.Clone()
			_ = resp.Body.Close()
			return 0, nil, &AbandonedError{Status: resp.StatusCode, Header: header, ErrorBody: string(head)}
		}
		if req.RetryCredential == nil || !isCredentialRejection(resp.StatusCode) || rotations >= maxCredentialRotations {
			break
		}
		// A credential rejection, and a caller who may have another credential.
		// Nothing has been written to the client yet, so this is the one place a
		// rotation is still possible.
		head, _ := io.ReadAll(io.LimitReader(resp.Body, rejectionBodyCap))
		next, ok := req.RetryCredential(resp.StatusCode, resp.Header, string(head))
		if !ok {
			replay = head
			break
		}
		stopAttempt()
		lease.Release()
		lease = nil
		if next == nil {
			apiKey, kerr := ip.providerAPIKeyClient.ResolveAPIKey(ctx, req.Provider.EncryptedAPIKey, req.Provider.PublicID)
			if kerr != nil {
				replay = head
				break
			}
			next = credentialsource.ProviderKey(apiKey)
		}
		if ip.capacity != nil {
			var capacityErr error
			next, lease, capacityErr = ip.ReservePassthrough(upstreamCtx, req.Provider, next, req.CapacityTokens, req.Model)
			if capacityErr != nil {
				// Preserve the provider's actual rejection and billing evidence
				// when another account cannot be admitted. No retry was sent.
				replay = head
				break
			}
		}
		_ = resp.Body.Close()
		endAttemptSpan(attemptSpan, resp.StatusCode)
		attemptSpan = nil
		rotations++
		cred = next
	}
	defer resp.Body.Close()
	inferencemetrics.ObserveUpstreamHeaders(endpoint, req.Stream, headersAt.Sub(dispatchStart))

	// Mirror the upstream's own headers and status before touching the body, so
	// content type, SSE framing and rate-limit headers reach the caller intact.
	//
	// Request-Id is the one header BOTH sides set: the RequestID middleware puts
	// the gateway's id there so every client sees one, and an upstream that
	// sends its own (Anthropic does) must replace it rather than be appended to
	// it — the client records exactly one id, and the usage row records the
	// same one (usagemeta.UpstreamRequestID).
	//
	// A stream core already started (earlyCommit) sent its status line and
	// Tokamak's own headers; the upstream's arrive too late for the wire and
	// are left alone. They are still on usage.ResponseHeader for the credential
	// source, and the usage row records the gateway request id the client did
	// see (PassthroughUsage.EarlyCommitted).
	// Output guardrails (req.Output): a successful plain answer is either held
	// whole and filtered (non-streaming) or relayed through the stream filter.
	// The provider's own bytes still feed the usage scanner below.
	var filteredBody []byte
	clientStatus := resp.StatusCode
	streamFiltered := false
	// outputFiltered means req.Output screens this answer on one of the paths
	// below; a committed stream answered with a whole body is screened where
	// it is re-sent as a stream.
	outputFiltered := false
	unfilterable := func(reason string, size int) {
		status, refusal, refuse := req.Output.Unfilterable()
		log.Warn().Int("bytes", size).Str("provider", req.Provider.DisplayName).Bool("refused", refuse).
			Msg("[passthrough] " + reason + " for output guardrails")
		if refuse && !commit.committed() {
			clientStatus, filteredBody = status, refusal
			inferencemetrics.ObserveReject(inferencemetrics.StageGuard, "guardrail_unavailable")
		}
	}
	if req.Output != nil && len(replay) == 0 && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		filterable := true
		if enc := resp.Header.Get("Content-Encoding"); !plainEncoding(enc) {
			// The forward asked for identity, but nothing makes the provider
			// comply. Decode here so the filter (and the client) see the
			// plain answer; the client is sent it unencoded.
			decoded, closeDecoder, decodeErr := decodeResponseWithLimit(resp.Body, enc, 1<<62)
			if decodeErr != nil {
				filterable = false
				unfilterable("answer in an encoding core cannot decode ("+enc+")", 0)
			} else {
				defer closeDecoder()
				resp.Body = readCloser{Reader: decoded, Closer: resp.Body}
				resp.Header.Del("Content-Encoding")
				resp.Header.Del("Content-Length")
			}
		}
		switch {
		case !filterable:
		case isEventStream(resp.StatusCode, resp.Header):
			streamFiltered, outputFiltered = true, true
		case !commit.committed():
			held, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFilteredBody+1))
			replay = held
			if readErr == nil && len(held) <= maxFilteredBody {
				clientStatus, filteredBody = req.Output.Body(resp.StatusCode, held)
				outputFiltered = true
			} else {
				unfilterable("answer too large or unreadable", len(held))
			}
		default:
			outputFiltered = true // screened when re-sent as a stream, below
		}
	}
	if !commit.committed() {
		if len(resp.Header.Values("Request-Id")) > 0 {
			w.Header().Del("Request-Id")
		}
		copyResponseHeaders(resp.Header, w.Header(), cred.IsPool())
		if resp.StatusCode >= http.StatusInternalServerError {
			capRelayedRetryAfter(w.Header(), time.Now())
		}
		// Tokamak's own headers are authoritative: an upstream that happens to
		// send one of them (or a proxy in between) must not shadow the value
		// the ticket minted, so mirrored values are replaced, not appended to.
		for name, values := range req.ResponseHeader {
			w.Header().Del(name)
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		if isEventStream(resp.StatusCode, resp.Header) {
			// An NGINX in front of Tokamak buffers proxied responses by
			// default, which holds SSE chunks back; this header opts the
			// stream out. It is set, not mirrored: an upstream's value was
			// meant for the upstream's own proxy, not for Tokamak's edge.
			w.Header().Set("X-Accel-Buffering", "no")
		}
		if filteredBody != nil {
			w.Header().Set("Content-Length", strconv.Itoa(len(filteredBody)))
			if clientStatus != resp.StatusCode {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Del("Content-Encoding")
			} else if typed, ok := req.Output.(interface{ ContentType() string }); ok && typed.ContentType() != "" {
				// A filter that renders another format (the transcription
				// route's text from upstream JSON) names its own type.
				w.Header().Set("Content-Type", typed.ContentType())
				w.Header().Del("Content-Encoding")
			}
		}
		if streamFiltered {
			w.Header().Del("Content-Length")
		}
		w.WriteHeader(clientStatus)
		if filteredBody != nil {
			_, _ = dataWriter.Write(filteredBody)
		}
	}
	relayCommitted := commit.committed() &&
		resp.StatusCode >= 200 && resp.StatusCode <= 299 && isEventStream(resp.StatusCode, resp.Header)

	scanner := newUsageScanner(resp.Header.Get("Content-Type"))
	scanner.captureError = resp.StatusCode >= http.StatusBadRequest
	scanner.headCap = req.CaptureBody
	// The content detector rides along only on a successful event stream;
	// every other answer is observed by the scanner alone, as before.
	var observer io.Writer = scanner
	var content *firstContentDetector
	if scanner.sse && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		content = newFirstContentDetector(endpoint)
		observer = &timedObserver{scanner: scanner, detector: content}
	}
	upstreamBody := idle.Reader(resp.Body)
	body := upstreamBody
	if len(replay) > 0 {
		body = io.MultiReader(bytes.NewReader(replay), upstreamBody)
	}
	encoding := resp.Header.Get("Content-Encoding")
	if commit.committed() && !plainEncoding(encoding) {
		// The client was promised a plain stream, so an encoded answer is
		// decoded on the way through, and observed as the plain text it is.
		decoded, closeDecoder, decodeErr := decodeResponseWithLimit(body, encoding, 1<<62)
		if decodeErr != nil {
			// An encoding core cannot decode (zstd, say) cannot be passed on
			// as the plain stream the client was promised, and holding it to
			// fail later would only let the provider generate an answer
			// nobody will get. Stop the upstream now and end the stream; with
			// nothing delivered, nothing is evidenced or charged.
			cancelUpstream()
			log.Warn().Err(decodeErr).Str("provider", req.Provider.DisplayName).Str("content_encoding", encoding).
				Msg("[passthrough] started stream got an encoding it cannot decode; ended it, not charged")
			// An error keeps its own status, so the event's type and code
			// still say what the provider said (a 429 stays a rate limit).
			failStatus, message := http.StatusBadGateway, "the provider's response encoding is not supported"
			if resp.StatusCode >= http.StatusBadRequest {
				failStatus, message = resp.StatusCode, fmt.Sprintf("the provider answered HTTP %d", resp.StatusCode)
			}
			inferencemetrics.ObserveStreamEnd(streamEndReason(ctx.Err() != nil, true, idle.Fired(), upstreamCtx.Err()))
			commit.fail(failStatus, nil, message)
			usage := &PassthroughUsage{
				ErrorClass:     "upstream_error",
				DurationMs:     int(time.Since(dispatchStart).Milliseconds()),
				UpstreamStatus: resp.StatusCode,
				ResponseHeader: resp.Header.Clone(),
				EarlyCommitted: true,
			}
			if cred != nil && cred.IsPool() {
				usage.Credential = cred
			}
			return resp.StatusCode, usage, nil
		}
		defer closeDecoder()
		body = decoded
		encoding = ""
	}
	clientWriter := dataWriter
	var keepAlive *sseKeepAlive
	// heldBody holds what the upstream sent when a committed stream cannot
	// relay it as is: an error status, whose head becomes an error event, or a
	// success that is not an event stream, which is re-sent as one.
	var heldBody *cappedBuffer
	var outputStream io.WriteCloser
	switch {
	case filteredBody != nil:
		// already written whole; the copy below only feeds the usage scanner
		clientWriter = io.Discard
	case relayCommitted:
		keepAlive = commit.keepAlive
		clientWriter = keepAlive
		if streamFiltered {
			outputStream = req.Output.Stream(keepAlive)
			clientWriter = outputStream
		}
	case commit.committed():
		limit := rejectionBodyCap
		if resp.StatusCode < http.StatusBadRequest {
			limit = maxSynthesizedBody
		}
		heldBody = &cappedBuffer{limit: limit}
		clientWriter = heldBody
	default:
		if streamFiltered {
			outputStream = req.Output.Stream(clientWriter)
			clientWriter = outputStream
		}
		if d := ip.keepAliveNow(); d > 0 && isPlainEventStream(resp.StatusCode, resp.Header) {
			keepAlive = newSSEKeepAlive(w, clientWriter, d)
			clientWriter = keepAlive
		}
	}
	delivery := &meteredDelivery{writer: idle.Writer(clientWriter)}
	written, copyErr, observationErr := copyMeteredResponse(delivery, body, observer, encoding)
	if keepAlive != nil {
		keepAlive.Stop()
	}
	if outputStream != nil {
		if err := outputStream.Close(); err != nil && copyErr == nil {
			copyErr = err
		}
	}
	// undelivered is a committed answer core could not pass on. It is not
	// charged: the client never received it, and not because it went away.
	undelivered := false
	switch {
	case heldBody == nil:
	case resp.StatusCode >= http.StatusBadRequest:
		// The upstream's own error, decoded, when the scanner kept one; the
		// raw head otherwise.
		head := []byte(scanner.ErrorBody())
		if len(head) == 0 {
			head = heldBody.Bytes()
		}
		commit.fail(resp.StatusCode, head, fmt.Sprintf("the provider answered HTTP %d", resp.StatusCode))
	default:
		// A streaming request answered with a whole non-streaming body. It is
		// re-sent as the stream the dialect would have produced, so the client
		// receives exactly what the usage row charges for.
		whole := heldBody.Bytes()
		if outputFiltered && !heldBody.Truncated() {
			// Output guardrails run on the whole answer before it is re-sent:
			// a refusal ends the stream as the dialect's error event.
			status, filtered := req.Output.Body(resp.StatusCode, whole)
			if status < 200 || status > 299 {
				commit.fail(status, filtered, "the answer was blocked by a guardrail")
				break
			}
			whole = filtered
		}
		if events, ok := synthesizeStream(commit.dialect, whole); ok && !heldBody.Truncated() {
			commit.deliver(events)
			break
		}
		undelivered = true
		log.Warn().Str("provider", req.Provider.DisplayName).Str("content_type", resp.Header.Get("Content-Type")).
			Msg("[passthrough] provider answered a started stream with a body it could not be streamed as; sent an error event, not charged")
		commit.fail(http.StatusBadGateway, nil, errEarlyCommitNotStreamed.Error())
	}
	if copyErr != nil {
		// The status line is already out; all we can do is record it.
		log.Warn().Err(copyErr).
			Str("provider", req.Provider.DisplayName).
			Int64("bytes_written", written).
			Bool("idle_timeout", idle.Fired()).
			Msg("[passthrough] response copy interrupted")
	}

	// Never nil: error rows need latency even when no usage was parsed, and
	// callers already treat Found=false as "no usage".
	usage := scanner.Usage()
	if observationErr != nil {
		// A decoder can produce a complete-looking usage object before failing
		// its checksum. Never settle from unverified observation bytes.
		log.Warn().Err(observationErr).Str("provider", req.Provider.DisplayName).
			Msg("[passthrough] response usage decoding failed")
		usage = nil
	}
	if usage == nil || undelivered {
		// An undelivered answer keeps no usage evidence, so settlement releases
		// the hold instead of charging for what core threw away.
		usage = &PassthroughUsage{}
	}
	if delivery.err != nil || ctx.Err() != nil {
		usage.ErrorClass = "client_cancelled"
	} else if copyErr != nil || undelivered {
		usage.ErrorClass = "upstream_error"
	}
	// A stream the client was reading — an event stream the upstream answered
	// with, or one core started itself — is counted by how it ended. An
	// upstream error status relayed as an SSE error event on a started stream
	// is an upstream error; so is an in-stream error event the scanner saw.
	if commit.committed() || isEventStream(resp.StatusCode, resp.Header) {
		inferencemetrics.ObserveStreamEnd(streamEndReason(
			usage.ErrorClass == "client_cancelled",
			usage.ErrorClass == "upstream_error" || observationErr != nil || resp.StatusCode >= http.StatusBadRequest,
			idle.Fired(), upstreamCtx.Err(),
		))
	}
	usage.DurationMs = int(time.Since(dispatchStart).Milliseconds())
	if !firstByteAt.IsZero() {
		usage.FirstByteMs = int(firstByteAt.Sub(dispatchStart).Milliseconds())
		inferencemetrics.ObserveUpstreamFirstByte(endpoint, req.Stream, firstByteAt.Sub(headersAt))
	}
	if at, ok := content.Found(); ok {
		inferencemetrics.ObserveUpstreamFirstContent(endpoint, req.Stream, at.Sub(dispatchStart))
	}

	usage.UpstreamStatus = resp.StatusCode
	usage.ResponseHeader = resp.Header.Clone()
	usage.EarlyCommitted = commit.committed()
	usage.ErrorBody = scanner.ErrorBody()
	usage.BodyHead = scanner.Head()
	if cred != nil && (cred.IsPool() || cred.IsOrgKey()) {
		usage.Credential = cred
	}
	return resp.StatusCode, usage, nil
}

// copyForwardableHeaders copies every caller header except the hop-by-hop set,
// the caller's own credentials and identity, and Tokamak's own client
// metadata. Anything else — anthropic-version, anthropic-beta, Accept,
// Content-Type, custom headers — is forwarded as sent, because a passthrough
// provider may depend on headers core knows nothing about.
func copyForwardableHeaders(src, dst http.Header) {
	skip := make(map[string]struct{}, len(hopByHopHeaders)+len(callerAuthHeaders)+len(callerIdentityHeaders)+len(tokamakClientHeaders))
	for _, list := range [][]string{hopByHopHeaders, callerAuthHeaders, callerIdentityHeaders, tokamakClientHeaders} {
		for _, h := range list {
			skip[http.CanonicalHeaderKey(h)] = struct{}{}
		}
	}
	for name, values := range src {
		canonical := http.CanonicalHeaderKey(name)
		if _, blocked := skip[canonical]; blocked {
			continue
		}
		if strings.HasPrefix(canonical, internalHeaderPrefix) {
			continue
		}
		// Content-Length is set from the real body length by the caller.
		if http.CanonicalHeaderKey(name) == "Content-Length" {
			continue
		}
		for _, v := range values {
			dst.Add(name, v)
		}
	}
}

// copyResponseHeaders mirrors the upstream response headers, minus hop-by-hop.
func copyResponseHeaders(src, dst http.Header, pooled bool) {
	skip := make(map[string]struct{}, len(hopByHopHeaders))
	for _, h := range hopByHopHeaders {
		skip[http.CanonicalHeaderKey(h)] = struct{}{}
	}
	for name, values := range src {
		if _, blocked := skip[http.CanonicalHeaderKey(name)]; blocked {
			continue
		}
		// A pooled credential is a shared subscription account. Its rate-limit
		// utilization, reset times and organization/workspace ids describe the
		// account, not the caller, and must not reach members.
		if pooled && isPooledAccountHeader(name) {
			continue
		}
		for _, v := range values {
			dst.Add(name, v)
		}
	}
}

// maxRelayedRetryAfter bounds the Retry-After an upstream 5xx carries to the
// client. Codex 0.158+ sleeps until that deadline at both of its retry layers
// before re-sending a turn, and an organization's own provider key (BYOK, no
// fallback) relays the provider's 5xx as sent, so an upstream asking for an
// hour would hold a coding turn for an hour. A 429 is relayed exactly: Codex
// treats every 429 as final, and other clients read its value as the
// provider's own rate-limit answer (cooldown_cap_test.go). Tokamak's own
// refusals ask for 1-5 s and are written after this, untouched.
const maxRelayedRetryAfter = 60 * time.Second

// capRelayedRetryAfter rewrites a relayed Retry-After that asks for longer
// than maxRelayedRetryAfter (delta-seconds or an HTTP date) to that bound in
// delta-seconds. Shorter, past and unparsable values are left as sent.
func capRelayedRetryAfter(h http.Header, now time.Time) {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return
	}
	limit := int64(maxRelayedRetryAfter / time.Second)
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds > limit {
			h.Set("Retry-After", strconv.FormatInt(limit, 10))
		}
		return
	}
	if at, err := http.ParseTime(raw); err == nil && at.Sub(now) > maxRelayedRetryAfter {
		h.Set("Retry-After", strconv.FormatInt(limit, 10))
	}
}

// isPooledAccountHeader reports whether a response header describes the
// upstream account rather than the response.
func isPooledAccountHeader(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "anthropic-ratelimit-") ||
		n == "anthropic-organization-id" ||
		n == "anthropic-workspace-id"
}

// applyProviderAuth injects the provider's credential using the same per-kind
// scheme as createRestyClientWithKey, so passthrough and transformed requests
// authenticate identically.
func applyProviderAuth(h http.Header, provider *domainmodel.Provider, cred *credentialsource.Credential) {
	if cred == nil {
		return
	}
	apiKey := strings.TrimSpace(cred.Secret)
	if apiKey == "" || strings.EqualFold(apiKey, "none") {
		return
	}
	// The caller's own Authorization was already stripped by callerAuthHeaders, so
	// setting it here cannot collide with anything the customer sent.
	if cred.Scheme == credentialsource.SchemeBearer {
		h.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))
		if provider.Kind == domainmodel.ProviderAnthropic && h.Get("Anthropic-Version") == "" {
			h.Set("Anthropic-Version", "2023-06-01")
		}
		return
	}
	switch provider.Kind {
	case domainmodel.ProviderAzureOpenAI:
		h.Set("api-key", apiKey)
	case domainmodel.ProviderAnthropic:
		h.Set("X-API-Key", apiKey)
		if h.Get("Anthropic-Version") == "" {
			h.Set("Anthropic-Version", "2023-06-01")
		}
	default:
		h.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))
	}
}

// flushWriter flushes after every write so SSE chunks reach the client as they
// arrive instead of sitting in the response buffer. A ResponseWriter that
// cannot flush degrades to plain writes rather than failing. onFirst fires
// once, before the first write, so the caller can timestamp the passthrough
// TTFT; nil disables it.
type flushWriter struct {
	w       io.Writer
	flusher http.Flusher
	onFirst func()
}

func newFlushWriter(w http.ResponseWriter, onFirst func()) io.Writer {
	fw := &flushWriter{w: w, onFirst: onFirst}
	if f, ok := w.(http.Flusher); ok {
		fw.flusher = f
	}
	return fw
}

func (f *flushWriter) Write(p []byte) (int, error) {
	if f.onFirst != nil {
		f.onFirst()
		f.onFirst = nil
	}
	n, err := f.w.Write(p)
	if f.flusher != nil {
		f.flusher.Flush()
	}
	return n, err
}

// Once delivery fails, continue reading metering evidence without retrying
// writes to the disconnected client. The upstream context bounds the drain.
type meteredDelivery struct {
	writer io.Writer
	err    error
}

func (w *meteredDelivery) Write(p []byte) (int, error) {
	if w.err == nil {
		n, err := w.writer.Write(p)
		if err != nil {
			w.err = err
		} else if n != len(p) {
			w.err = io.ErrShortWrite
		}
	}
	return len(p), nil
}
