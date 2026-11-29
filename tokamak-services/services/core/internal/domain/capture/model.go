// Package capture records inference requests and their reassembled responses
// for organizations that opted in (organization feature data_capture), stages
// them durably in Postgres and delivers them to the platform bucket or the
// organization's own S3 (docs/reference/data-capture.md).
//
// The request path does one non-blocking channel send; everything else —
// reassembly, redaction, prompt-block hashing, gzip, the outbox insert and the
// upload — runs off it. Capture is at-most-once with a bounded, counted loss
// window, and it is never billing evidence.
package capture

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"tokamak/contract/capturecap"
)

// Mode is what an organization keeps.
type Mode string

const (
	ModeOff Mode = "off"
	// ModeMetadataOnly keeps identity, model, tags, tokens, timing and status;
	// no prompt or response content.
	ModeMetadataOnly Mode = "metadata_only"
	// ModeFull keeps every message, tool definition, tool call, thinking block
	// and the reassembled response.
	ModeFull Mode = "full"
)

// Images is how inline images and documents are stored in full mode.
type Images string

const (
	ImagesSidecar Images = "sidecar"
	ImagesInline  Images = "inline"
	ImagesDrop    Images = "drop"
)

// Destination kinds.
const (
	DestinationPlatform = "platform"
	DestinationOrg      = "org"
)

// MemberChoiceHeader is the member's per-request capture choice, sent by
// `tokamak launch --no-capture` (off) or `--capture=metadata`.
const MemberChoiceHeader = "X-Tokamak-Capture"

// Settings is an organization's capture policy (org_capture_settings). An
// organization with the feature on and no row resolves to DefaultSettings.
type Settings struct {
	OrganizationID      uint   `json:"organization_id"`
	Mode                Mode   `json:"mode"`
	Images              Images `json:"images"`
	RawSSE              bool   `json:"raw_sse"`
	RetentionDays       int    `json:"retention_days"`
	MemberOptOutAllowed bool   `json:"member_opt_out_allowed"`
	// MemberSelfExport lets every member export the requests they sent
	// themselves (/v1/me/captures/exports). Off by default.
	MemberSelfExport bool      `json:"member_self_export"`
	RequireTag       bool      `json:"require_tag"`
	Redact           bool      `json:"redact"`
	DefaultTags      []string  `json:"default_tags"`
	DroppedCount     int64     `json:"dropped_count"`
	UpdatedBy        *uint     `json:"updated_by,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// DefaultSettings is what switching the feature on means before an admin has
// chosen anything: metadata only, 90 days, opt-out allowed, redaction on.
func DefaultSettings(orgID uint) Settings {
	return Settings{OrganizationID: orgID, Mode: ModeMetadataOnly, Images: ImagesSidecar,
		RetentionDays: 90, MemberOptOutAllowed: true, Redact: true, DefaultTags: []string{}}
}

// MaxRetentionDays bounds retention (matches the column CHECK).
const MaxRetentionDays = 730

// ErrInvalid marks a settings or destination value the caller must fix.
var ErrInvalid = errors.New("capture: invalid value")

// Validate checks a settings write.
func (s Settings) Validate() error {
	switch s.Mode {
	case ModeOff, ModeMetadataOnly, ModeFull:
	default:
		return invalid("mode must be off, metadata_only or full")
	}
	switch s.Images {
	case ImagesSidecar, ImagesInline, ImagesDrop:
	default:
		return invalid("images must be sidecar, inline or drop")
	}
	if s.RetentionDays < 1 || s.RetentionDays > MaxRetentionDays {
		return invalid("retention_days must be between 1 and 730")
	}
	return nil
}

// Destination is an organization's own bucket. SecretAccessKey is plaintext
// only in memory, on the way in (a write) or out (building a client).
type Destination struct {
	OrganizationID   uint       `json:"organization_id"`
	Bucket           string     `json:"bucket"`
	Region           string     `json:"region"`
	Endpoint         string     `json:"endpoint"`
	Prefix           string     `json:"prefix"`
	PathStyle        bool       `json:"path_style"`
	AccessKeyID      string     `json:"access_key_id"`
	SecretAccessKey  string     `json:"-"`
	SecretCiphertext string     `json:"-"`
	KeyID            string     `json:"-"`
	VerifiedAt       *time.Time `json:"verified_at,omitempty"`
	LastError        *string    `json:"last_error,omitempty"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

var (
	bucketShape = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]{1,253}[a-z0-9]$`)
	// regionShape keeps the region a host label: the SDK builds the AWS host
	// from it when no endpoint is set.
	regionShape = regexp.MustCompile(`^[a-z0-9][a-z0-9\-]{0,62}$`)
)

// Validate checks a destination write. The secret is required on create and
// optional on update (an empty one keeps the stored secret).
func (d Destination) Validate(requireSecret bool) error {
	if !bucketShape.MatchString(d.Bucket) {
		return invalid("bucket must be a valid S3 bucket name")
	}
	if strings.TrimSpace(d.AccessKeyID) == "" {
		return invalid("access_key_id is required")
	}
	if requireSecret && strings.TrimSpace(d.SecretAccessKey) == "" {
		return invalid("secret_access_key is required")
	}
	if _, err := netip.ParseAddr(d.Bucket); err == nil {
		return invalid("bucket must not be formatted as an IP address")
	}
	if d.Region != "" && !regionShape.MatchString(d.Region) {
		return invalid("region must look like us-east-1")
	}
	if strings.Contains(d.Prefix, "..") {
		return invalid("prefix must not contain ..")
	}
	return nil
}

// ValidateEndpoint checks an organization-supplied S3 endpoint. The server
// connects to it (uploads, the verify probe, retention deletes), so by default
// it must be an https URL on a public host: no userinfo, no query, and no
// IP literal or well-known name that reaches loopback, private, link-local
// (cloud metadata), CGNAT, multicast or unspecified space. allowPrivate
// (CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS, local development against
// MinIO) admits http and private hosts, but never link-local or cloud
// metadata ones: no bucket lives there. The name check is only the first
// line: the organization-destination client re-checks every resolved address
// at dial time (DNS rebinding), see infra/capturestore.
func ValidateEndpoint(raw string, allowPrivate bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return invalid("endpoint must be an absolute URL such as https://s3.eu-west-1.amazonaws.com")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowPrivate {
			return invalid("endpoint must use https")
		}
	default:
		return invalid("endpoint must use https")
	}
	if u.User != nil {
		return invalid("endpoint must not carry credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return invalid("endpoint must not have a query or fragment")
	}
	// A path or an empty port is never part of an S3 endpoint; both are how a
	// mangled value ("http://a:b//c") slips past a host check.
	if (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
		return invalid("endpoint must be scheme://host[:port] with no path")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return invalid("endpoint must name a host")
	}
	if allowPrivate {
		if ip, err := netip.ParseAddr(host); (err == nil && MetadataAddr(ip)) || metadataHostname(host) {
			return invalid("endpoint must not be a link-local or cloud metadata address")
		}
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if BlockedAddr(ip) {
			return invalid("endpoint must be a public host, not a loopback, private, link-local or metadata address")
		}
		return nil
	}
	if blockedHostname(host) {
		return invalid("endpoint must be a public host, not a loopback, private, link-local or metadata address")
	}
	return nil
}

// blockedHostname reports names that resolve inside the deployment: single
// labels (docker/k8s service names), localhost, cluster-local and cloud
// metadata names.
func blockedHostname(host string) bool {
	if !strings.Contains(host, ".") {
		return true
	}
	if metadataHostname(host) {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".localdomain", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// metadataHostname reports the well-known cloud metadata names.
func metadataHostname(host string) bool {
	switch host {
	case "metadata.google.internal", "metadata.goog", "instance-data.ec2.internal", "metadata.azure.com":
		return true
	}
	return false
}

// MetadataAddr reports link-local space (169.254/16, fe80::/10), where cloud
// metadata services answer. It is refused even with private endpoints
// allowed.
func MetadataAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// blockedPrefixes are the non-public ranges netip's predicates do not cover.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, incl. broadcast
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("100::/64"),       // discard-only
	netip.MustParsePrefix("fec0::/10"),      // deprecated site-local
}

// BlockedAddr reports an address an organization destination must never
// reach: loopback, private (RFC 1918, ULA fc00::/7), link-local (169.254/16
// and fe80::/10, where cloud metadata lives), multicast, unspecified, CGNAT
// and the other non-public ranges above.
func BlockedAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	// NAT64 and 6to4 addresses carry an IPv4 address; judge that one.
	if b := ip.As16(); ip.Is6() {
		switch {
		case nat64.Contains(ip):
			return BlockedAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
		case sixToFour.Contains(ip):
			return BlockedAddr(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		}
	}
	return false
}

var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// ErrEndpointBlocked is returned when a connection to an organization
// destination resolved to an address BlockedAddr refuses.
var ErrEndpointBlocked = errors.New("capture: destination address is not public")

// MaskedAccessKey shows the first four and last four characters.
func (d Destination) MaskedAccessKey() string {
	k := d.AccessKeyID
	if len(k) <= 8 {
		return strings.Repeat("•", len(k))
	}
	return k[:4] + strings.Repeat("•", 8) + k[len(k)-4:]
}

type invalidError struct{ msg string }

func (e invalidError) Error() string { return e.msg }
func (e invalidError) Unwrap() error { return ErrInvalid }

func invalid(msg string) error { return invalidError{msg: msg} }

// Decision is the per-request outcome of the policy.
type Decision struct {
	Capture bool
	Mode    Mode
	// ContentOmitted is set when the member asked for metadata only on a
	// full-mode organization.
	ContentOmitted bool
	Settings       Settings
	Destination    string
}

// ApplyAgentCap lowers a decision to an agent's own capture ceiling
// (contract/capturecap, carried by the tokamak.principal.capture_cap claim).
// It runs after Decide, so nothing in the request (header, tags, require_tag)
// can raise it: Off records nothing, MetadataOnly drops content from a full
// decision, Inherit leaves the decision alone. It never turns capture on.
func ApplyAgentCap(d Decision, agentCap capturecap.Cap) Decision {
	switch {
	case !d.Capture:
		return d
	case agentCap == capturecap.Off:
		return Decision{}
	case agentCap == capturecap.MetadataOnly && d.Mode == ModeFull:
		d.Mode = ModeMetadataOnly
		d.ContentOmitted = true
	}
	return d
}

// Decide applies the member's header to an organization's settings. The rule
// (docs §5.1): feature on and mode not off; a member's "off" is honoured only
// when the organization allows opt-out; "metadata" always is; require_tag
// captures tagged requests only.
func Decide(featureOn bool, s Settings, hasOrgDestination bool, memberChoice string, tagged bool) Decision {
	if !featureOn || s.Mode == ModeOff || s.Mode == "" {
		return Decision{}
	}
	if s.RequireTag && !tagged {
		return Decision{}
	}
	d := Decision{Capture: true, Mode: s.Mode, Settings: s, Destination: DestinationPlatform}
	if hasOrgDestination {
		d.Destination = DestinationOrg
	}
	switch strings.ToLower(strings.TrimSpace(memberChoice)) {
	case "off", "0", "false", "none":
		if s.MemberOptOutAllowed {
			return Decision{}
		}
	case "metadata", "metadata_only":
		if d.Mode == ModeFull {
			d.Mode = ModeMetadataOnly
			d.ContentOmitted = true
		}
	}
	return d
}
