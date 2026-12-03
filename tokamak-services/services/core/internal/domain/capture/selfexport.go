package capture

import (
	"context"
	"errors"
	"strconv"
	"time"
)

// A member's own export (scope self): every member of an organization whose
// administrators switched member_self_export on may export the requests they
// sent themselves, with the same formats and filters as an administrator.
// The subject is the caller, set here and never read from a request body; the
// exporter then reads only that user's records, so another person's steps in
// a shared session are never written.

var (
	// ErrSelfExportDisabled: the organization does not let members export
	// their own data (feature off, mode not full, or the switch off).
	ErrSelfExportDisabled = errors.New("capture: members cannot export their own data in this organization")
	// ErrExportInProgress: the member already has an export queued or running.
	ErrExportInProgress = errors.New("capture: an export of yours is already queued or running")
	// ErrNotMember: the caller is not (or no longer) a member of the
	// organization their credential names.
	ErrNotMember = errors.New("capture: not a member of this organization")
)

// MemberChecker answers whether a user is a live member of an organization.
// The self routes are authenticated but carry no permission check at the
// gateway, so core confirms the membership itself; a repository without it
// refuses every self request (fails closed).
type MemberChecker interface {
	IsMember(ctx context.Context, orgID, userID uint) (bool, error)
}

// requireMember fails closed unless userID is a live member of orgID.
func (s *Service) requireMember(ctx context.Context, orgID, userID uint) error {
	if orgID == 0 || userID == 0 {
		return ErrNotMember
	}
	mc, ok := s.repo.(MemberChecker)
	if !ok || mc == nil {
		return ErrNotMember
	}
	member, err := mc.IsMember(ctx, orgID, userID)
	if err != nil {
		return err
	}
	if !member {
		return ErrNotMember
	}
	return nil
}

// MaxActiveSelfExports is how many queued-or-running exports one member may
// hold at a time.
const MaxActiveSelfExports = 1

// SelfCounts is what one member has recorded in a window.
type SelfCounts struct {
	Sessions       int64 `json:"sessions"`
	Records        int64 `json:"records"`
	ContentRecords int64 `json:"content_records"`
	ActiveExports  int64 `json:"active_exports"`
}

// SelfSummary is the member-facing state of data capture in the caller's
// active organization.
type SelfSummary struct {
	// Enabled: the organization's data_capture feature is on.
	Enabled bool `json:"enabled"`
	// Mode is what is recorded (off, metadata_only, full).
	Mode Mode `json:"mode"`
	// MemberExport: the administrators allow members' own exports.
	MemberExport bool `json:"member_export"`
	// CanExport: MemberExport and mode full — what the Export button needs.
	CanExport     bool        `json:"can_export"`
	RetentionDays int         `json:"retention_days"`
	Redact        bool        `json:"redact"`
	From          time.Time   `json:"from"`
	To            time.Time   `json:"to"`
	Counts        *SelfCounts `json:"counts"`
}

// subjectOf is the stored form of a member's user id.
func subjectOf(userID uint) string { return strconv.FormatUint(uint64(userID), 10) }

// selfExportAllowed reports whether members may export their own data now.
func (s *Service) selfExportAllowed(ctx context.Context, orgID uint) error {
	st, on, err := s.Settings(ctx, orgID)
	if err != nil {
		return err
	}
	if !on || st.Mode != ModeFull || !st.MemberSelfExport {
		return ErrSelfExportDisabled
	}
	return nil
}

// selfRequest validates a member's export request and pins it to the caller.
// user_ids may only name the caller, and annotations (session summaries that
// can describe other people's steps) are an administrator's option.
func selfRequest(req ExportRequest, userID uint) (ExportRequest, error) {
	if err := req.Validate(); err != nil {
		return ExportRequest{}, err
	}
	me := subjectOf(userID)
	for _, u := range req.UserIDs {
		if u != me {
			return ExportRequest{}, invalid("user_ids: a member exports only their own requests")
		}
	}
	if req.Annotations {
		return ExportRequest{}, invalid("annotations are available to organization administrators only")
	}
	req.UserIDs = []string{}
	req.SubjectUserID = me
	return req, nil
}

// requireOwnSessions refuses session_keys naming a session the caller wrote
// no record in.
func (s *Service) requireOwnSessions(ctx context.Context, orgID uint, req ExportRequest) error {
	if len(req.SessionKeys) == 0 {
		return nil
	}
	br, err := s.browse()
	if err != nil {
		return err
	}
	foreign, err := br.ForeignSessionKeys(ctx, orgID, req.SubjectUserID, req.SessionKeys)
	if err != nil {
		return err
	}
	if len(foreign) > 0 {
		return invalid("session_keys: a member exports only sessions they sent requests in")
	}
	return nil
}

// SelfSummary returns the caller's view of capture in their organization:
// whether it records, whether they may export, and their own counts.
func (s *Service) SelfSummary(ctx context.Context, orgID, userID uint, from, to time.Time) (SelfSummary, error) {
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return SelfSummary{}, err
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, -30)
	}
	if !to.After(from) {
		return SelfSummary{}, invalid("to must be after from")
	}
	out := SelfSummary{From: from, To: to, Mode: ModeOff}
	if !s.Available() {
		return out, nil
	}
	st, on, err := s.Settings(ctx, orgID)
	if err != nil {
		return SelfSummary{}, err
	}
	out.Enabled, out.Mode, out.MemberExport = on, st.Mode, st.MemberSelfExport
	out.RetentionDays, out.Redact = st.RetentionDays, st.Redact
	out.CanExport = on && st.Mode == ModeFull && st.MemberSelfExport
	if !on {
		out.Mode = ModeOff
		return out, nil
	}
	br, err := s.browse()
	if err != nil {
		return SelfSummary{}, err
	}
	counts, err := br.SelfCounts(ctx, orgID, subjectOf(userID), from, to)
	if err != nil {
		return SelfSummary{}, err
	}
	out.Counts = &counts
	return out, nil
}

// PreviewSelfExport counts what the caller's own export would select.
func (s *Service) PreviewSelfExport(ctx context.Context, orgID, userID uint, req ExportRequest) (ExportPreview, error) {
	if !s.Available() {
		return ExportPreview{}, ErrSelfExportDisabled
	}
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return ExportPreview{}, err
	}
	if err := s.selfExportAllowed(ctx, orgID); err != nil {
		return ExportPreview{}, err
	}
	req, err := selfRequest(req, userID)
	if err != nil {
		return ExportPreview{}, err
	}
	if err := s.requireOwnSessions(ctx, orgID, req); err != nil {
		return ExportPreview{}, err
	}
	return s.PreviewExport(ctx, orgID, req)
}

// CreateSelfExport queues the caller's own export.
func (s *Service) CreateSelfExport(ctx context.Context, orgID, userID uint, req ExportRequest) (Export, error) {
	if !s.Available() {
		return Export{}, ErrSelfExportDisabled
	}
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return Export{}, err
	}
	br, err := s.browse()
	if err != nil {
		return Export{}, err
	}
	if err := s.selfExportAllowed(ctx, orgID); err != nil {
		return Export{}, err
	}
	req, err = selfRequest(req, userID)
	if err != nil {
		return Export{}, err
	}
	if err := s.requireOwnSessions(ctx, orgID, req); err != nil {
		return Export{}, err
	}
	by := userID
	e, err := s.newExport(ctx, orgID, req, &by)
	if err != nil {
		return Export{}, err
	}
	queued, err := br.CreateSelfExport(ctx, e)
	if err != nil {
		return Export{}, err
	}
	if !queued {
		return Export{}, ErrExportInProgress
	}
	return e, nil
}

// SelfExports lists the caller's own exports. It answers even when the
// switch is off, so a member still sees and downloads what they exported.
func (s *Service) SelfExports(ctx context.Context, orgID, userID uint) ([]Export, error) {
	if !s.Available() {
		return nil, ErrSelfExportDisabled
	}
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return nil, err
	}
	br, err := s.browse()
	if err != nil {
		return nil, err
	}
	return br.SelfExports(ctx, orgID, subjectOf(userID), 50)
}

// SelfExportWithLinks returns one of the caller's own exports with download
// links. Anything else — another member's export, an administrator's — is
// not found, never forbidden, so ids do not confirm what exists.
func (s *Service) SelfExportWithLinks(ctx context.Context, orgID, userID uint, id string, ttl time.Duration) (Export, error) {
	e, err := s.selfExport(ctx, orgID, userID, id)
	if err != nil {
		return Export{}, err
	}
	return s.withLinks(ctx, orgID, e, ttl), nil
}

// selfExport loads one of the caller's own exports; anything else is not found.
func (s *Service) selfExport(ctx context.Context, orgID, userID uint, id string) (Export, error) {
	if !s.Available() {
		return Export{}, ErrSelfExportDisabled
	}
	if err := s.requireMember(ctx, orgID, userID); err != nil {
		return Export{}, err
	}
	br, err := s.browse()
	if err != nil {
		return Export{}, err
	}
	e, err := br.Export(ctx, orgID, id)
	if err != nil {
		return Export{}, err
	}
	if e.Scope != ExportScopeSelf || e.SubjectUserID != subjectOf(userID) {
		return Export{}, ErrNotFound
	}
	return e, nil
}

// selfExportStillAllowed re-checks, when the worker picks a member's own
// export up, what CreateSelfExport checked when it was queued: the subject
// is still a member and the organization still lets members export in full
// mode. An administrator who switches member exports off, lowers the mode or
// removes the member stops the queued export instead of letting it write.
func (s *Service) selfExportStillAllowed(ctx context.Context, e *Export) error {
	subject := e.Request.SubjectUserID
	if subject == "" {
		return nil
	}
	uid, err := strconv.ParseUint(subject, 10, 64)
	if err != nil || uid == 0 {
		return ErrNotMember
	}
	if err := s.requireMember(ctx, e.OrganizationID, uint(uid)); err != nil {
		return err
	}
	return s.selfExportAllowed(ctx, e.OrganizationID)
}

// ownSession limits a session's facts to the subject's own records. shared
// says, from live records, whether anyone else wrote to the session. A
// session wholly theirs keeps its folded row (its totals recomputed when the
// fold has not caught up); one another person also wrote to loses its title (the first prompt, maybe someone else's) and its
// labels, reward and note (judgements of the whole session, other people's
// steps included), and its totals and window are recomputed from the
// subject's records.
func ownSession(se SessionRow, recs []Row, subject string, shared bool) SessionRow {
	if !shared && se.UserID == subject && se.RecordCount == len(recs) {
		return se
	}
	out := se
	out.UserID, out.UserEmail, out.UserName, out.CostUSD = subject, "", "", nil
	out.RecordCount, out.PromptTokens, out.CompletionTokens = len(recs), 0, 0
	if shared {
		out.Title = ""
		out.Labels, out.Resolved, out.Reward, out.LabelSource, out.Note, out.LabelTime = []string{}, nil, nil, nil, nil, nil
	}
	tags, models := map[string]bool{}, map[string]bool{}
	out.Tags, out.Models = []string{}, []string{}
	for i, r := range recs {
		if i == 0 {
			out.FirstAt, out.UserEmail, out.UserName, out.ClientName = r.CreatedAt, r.UserEmail, r.UserName, r.ClientName
		}
		out.LastAt = r.CreatedAt
		out.PromptTokens += int64(r.PromptTokens)
		out.CompletionTokens += int64(r.CompletionTokens)
		for _, t := range r.Tags {
			if !tags[t] {
				tags[t] = true
				out.Tags = append(out.Tags, t)
			}
		}
		if m := r.ModelRequested; m != "" && !models[m] {
			models[m] = true
			out.Models = append(out.Models, m)
		}
	}
	return out
}

// exportScope is the scope an export row reports (rows written before the
// column existed are the organization's).
func exportScope(e *Export) string {
	if e.Scope == "" {
		return ExportScopeOrg
	}
	return e.Scope
}
