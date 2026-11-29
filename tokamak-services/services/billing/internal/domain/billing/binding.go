package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"tokamak/contract/billingcontract"
)

// The product binding: an unforgeable claim that a provider object belongs to
// THIS product, THIS subject and THIS quote.
//
// # The hole it closes
//
// A settlement resolves its deposit through our own UNIQUE provider-id columns
// whenever it can, and those are unforgeable by construction: a row holds the
// session id we created. But a `payment_intent.*` event whose intent we have not
// bound yet carries no id we know, so the command falls back to the
// `tokamak_deposit_id` METADATA and reads the deposit directly. Everything after
// that fallback compared the payload against the row it had just selected using
// the payload — so the checks that remained were amount, currency and livemode,
// and all three are values an attacker chooses.
//
// Concretely: another product on the same Stripe account — or a webhook secret
// paired with an API key from a DIFFERENT account, which the boot band check
// cannot detect because a band is not an account identity — can put our deposit
// id in its own object's metadata, charge the matching amount in the matching
// currency in the matching band, and have us credit a payment we will never
// receive.
//
// # Why an HMAC and not a lookup
//
// There is nothing to look up. The premise of the fallback is that we hold no
// provider id for this object, so the only evidence available is what the object
// itself carries — and evidence a caller can write is not evidence. An HMAC over
// the tuple, keyed by a server secret, is a value only this service can produce
// and any holder of the secret can check, with no round trip and no new table.
//
// The tuple is (deposit id, subject id, gross minor, quote version). Every
// member is immutable on the deposit, so the tag is DETERMINISTIC — which is
// required, not merely convenient: a Stripe idempotency key is bound to the
// request BODY, so a re-drive of a crashed session create must produce a
// byte-identical body, and a random or time-dependent tag would make every
// recovery fail with an idempotency error.
//
// Including the gross and the quote version is what makes the tag say more than
// "this deposit exists": a tag minted for a $5 purchase does not authenticate a
// $500 one, and a tag minted under one fee schedule does not authenticate a
// re-quote under another.
//
// # It is a SECOND line, never the first
//
// A verified binding does not by itself authorise a credit. The metadata-only
// path also re-reads the object through the configured Stripe credential — which
// is what proves the money is in OUR account rather than in a lookalike one —
// and only then applies the ordinary exact-equality verification. The binding
// answers "was this object created by us for this deposit"; the re-read answers
// "is the money really here"; neither answers the other.

// DepositBindingVersion namespaces the tag so a future change to the tuple is a
// new version rather than a silent reinterpretation of old tags.
const DepositBindingVersion = "v1"

// BindingMetadataKey is the provider-metadata key the tag travels in.
const BindingMetadataKey = "tokamak_binding"

// minBindingSecretLen is the floor for a binding secret. 32 characters, the same
// floor the service tokens use: below that a secret is guessable, and on this
// surface the secret is the only thing standing between a foreign object and a
// credit.
const minBindingSecretLen = 32

// DepositBinding is the tuple a tag authenticates. Every field comes from the
// deposit row, never from a payload.
type DepositBinding struct {
	DepositID  string
	SubjectID  string
	GrossMinor int64
	// QuoteVersion is the fee schedule the quote came from. It is the "quote
	// version" the review asked for: re-rating a deposit under a different
	// schedule is exactly what LG-27's snapshot forbids, and a tag that ignored
	// the schedule would authenticate a re-quote.
	QuoteVersion string
}

// Message is the canonical, length-prefixed encoding the HMAC covers.
//
// Length-prefixed rather than delimiter-joined for the reason
// [HashPurchaseRequest] gives: a delimiter lets two different field splits
// produce one string, which for a MAC means one tag authenticating two tuples.
func (b DepositBinding) Message() string {
	var sb strings.Builder
	write := func(s string) {
		sb.WriteString(strconv.Itoa(len(s)))
		sb.WriteByte(':')
		sb.WriteString(s)
	}
	write(DepositBindingVersion)
	write(b.DepositID)
	write(b.SubjectID)
	write(strconv.FormatInt(b.GrossMinor, 10))
	write(b.QuoteVersion)
	return sb.String()
}

// DepositBinder mints and verifies binding tags.
//
// The zero value is DISABLED and says so, which is what a deployment with no
// configured secret gets: metadata-only recovery is refused, and every other
// path — resolution through our own unique provider ids, the reconcile read —
// keeps working. That is the same presence-gates-the-surface shape the webhook
// secret has, applied to a narrower surface: no secret, no metadata-only
// recovery, rather than no deposits at all.
type DepositBinder struct {
	// secrets[0] mints; every entry verifies. A list rather than one value so a
	// rotation can be deployed in two steps — add the new secret second, promote
	// it to first, drop the old one — instead of atomically, which is not a thing
	// a fleet can do.
	secrets [][]byte
}

// NewDepositBinder builds a binder from the configured secrets. An empty list is
// a disabled binder and NOT an error; a short secret is an error, because a
// secret nobody can rely on is worse than none at all (it looks configured).
func NewDepositBinder(secrets []string) (DepositBinder, error) {
	var out DepositBinder
	for _, raw := range secrets {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if len(s) < minBindingSecretLen {
			return DepositBinder{}, errors.New(
				"billing: a deposit binding secret must be at least " +
					strconv.Itoa(minBindingSecretLen) + " characters")
		}
		out.secrets = append(out.secrets, []byte(s))
	}
	return out, nil
}

// Enabled reports whether a tag can be minted and verified.
func (b DepositBinder) Enabled() bool { return len(b.secrets) > 0 }

// Sign returns the tag for a binding, or "" when the binder is disabled.
//
// An empty tag is written to the provider as an absent metadata key rather than
// as an empty value, so a deployment that later enables binding can tell "minted
// before binding existed" from "minted with a tag".
func (b DepositBinder) Sign(binding DepositBinding) string {
	if !b.Enabled() {
		return ""
	}
	mac := hmac.New(sha256.New, b.secrets[0])
	mac.Write([]byte(binding.Message()))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks a presented tag against every configured secret, in constant
// time per candidate.
//
// It fails closed on a disabled binder and on an empty presented tag. The second
// case is the one that matters: an object carrying no tag at all is exactly what
// a foreign product's object looks like, and "absent" must not read as "not
// required" the way an absent provider id legitimately does elsewhere.
func (b DepositBinder) Verify(binding DepositBinding, presented string) bool {
	if !b.Enabled() || presented == "" {
		return false
	}
	want, err := hex.DecodeString(presented)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	msg := []byte(binding.Message())
	for _, secret := range b.secrets {
		mac := hmac.New(sha256.New, secret)
		mac.Write(msg)
		if hmac.Equal(mac.Sum(nil), want) {
			return true
		}
	}
	return false
}

// BindingOf is the tuple for a deposit, so the mint site and the verify site
// cannot disagree about which fields go in.
func BindingOf(d Deposit) DepositBinding {
	return DepositBinding{
		DepositID:    d.DepositID,
		SubjectID:    d.SubjectID,
		GrossMinor:   d.Quote.GrossMinor,
		QuoteVersion: d.Quote.ScheduleID,
	}
}

// ErrUnboundProviderObject is the refusal a metadata-only recovery gets when it
// cannot prove the object is ours.
//
// It is TERMINAL: the payload will carry the same (missing or wrong) tag on every
// redelivery, so retrying is not a recovery path. It pages, because the two ways
// to reach it are a genuine cross-product attempt and a misconfigured secret,
// and both need a human — the first immediately, the second before the next
// legitimate late payment is refused.
func ErrUnboundProviderObject(depositID, detail string) *ProtocolError {
	return &ProtocolError{
		Code: CodeVerificationFailed, Status: http.StatusConflict,
		Message: "refusing to credit deposit " + depositID +
			" from provider metadata alone: " + detail,
		Rule: "B3-binding", Alert: billingcontract.AlertPage, Terminal: true,
	}
}
