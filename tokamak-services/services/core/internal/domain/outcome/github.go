package outcome

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type GitHubMapping struct {
	ID             int64    `json:"installation_id"`
	OrganizationID int64    `json:"organization_id"`
	ApprovedBy     int64    `json:"approved_by"`
	ReporterNS     string   `json:"reporter_ns"`
	RequiredChecks []string `json:"required_checks"`
}
type GitHubJob struct {
	InstallationID int64
	Repository     string
	PRNumber       int64
	Revision       int64
}
type GitHubNotice struct {
	DeliveryID     string
	Digest         string
	InstallationID int64
	Repository     string
	PRs            []int64
	Reverts        []string
	Deleted        bool
}
type GitHubSnapshot struct {
	HeadSHA          string
	MergeSHA         string
	State            string
	MergedAt         *time.Time
	CIGreen          bool
	ReviewRounds     int
	ChangesRequested int
	RunIDs           []string
}
type GitHubCheck struct {
	RunIDs     []string
	ExternalID string
	HeadSHA    string
	Summary    string
	ID         int64
}
type GitHubEvidence struct {
	InstallationID int64      `json:"installation_id"`
	Repository     string     `json:"repository"`
	PRNumber       int64      `json:"pr_number"`
	HeadSHA        string     `json:"head_sha"`
	State          string     `json:"state"`
	CIGreen        bool       `json:"ci_green"`
	MergedAt       *time.Time `json:"merged_at"`
	RevertedAt     *time.Time `json:"reverted_at"`
	RefreshedAt    *time.Time `json:"refreshed_at"`
	OutcomeID      *int64     `json:"outcome_id"`
}
type GitHubClient interface {
	Snapshot(context.Context, GitHubMapping, GitHubJob) (GitHubSnapshot, error)
	Check(context.Context, GitHubMapping, GitHubJob, GitHubCheck) (int64, error)
}
type GitHubRepository interface {
	MapGitHub(context.Context, GitHubMapping) error
	GitHubMappings(context.Context, int64) ([]GitHubMapping, error)
	GitHubEvidence(context.Context, int64) ([]GitHubEvidence, error)
	NoticeGitHub(context.Context, GitHubNotice) error
	GitHubJobs(context.Context) ([]GitHubJob, error)
	GitHubMapping(context.Context, int64) (GitHubMapping, error)
	SaveGitHub(context.Context, GitHubJob, GitHubSnapshot, time.Time) (GitHubCheck, error)
	FinishGitHub(context.Context, GitHubJob, int64, error) error
}
type GitHubService struct {
	repo     GitHubRepository
	client   GitHubClient
	secret   []byte
	approved map[int64]int64
	now      func() time.Time
}

func NewGitHubService(repo GitHubRepository, client GitHubClient, secret string, approved map[int64]int64) *GitHubService {
	return &GitHubService{repo: repo, client: client, secret: []byte(secret), approved: approved, now: time.Now}
}
func (s *Service) ConfigureGitHub(client GitHubClient, secret string, approved map[int64]int64) {
	s.GitHub = NewGitHubService(s.repo.(GitHubRepository), client, secret, approved)
}
func (s *GitHubService) Map(ctx context.Context, a Actor, m GitHubMapping) error {
	if m.ID <= 0 || s.approved[m.ID] != a.OrganizationID || a.UserID <= 0 {
		return validation(ctx, "installation requires operator approval for this organization", "76364c02-c949-4651-b44a-310711509f54")
	}
	if !reporterNamespaceShape.MatchString(m.ReporterNS) || len(m.RequiredChecks) == 0 || len(m.RequiredChecks) > 20 {
		return validation(ctx, "permitted reporter and 1-20 required CI check names are required", "34158202-73c8-4809-92ae-a5a1dcfd3a41")
	}
	for _, name := range m.RequiredChecks {
		if len(strings.TrimSpace(name)) == 0 || len(name) > 128 || name == "Tokamak cost" {
			return validation(ctx, "invalid required check name", "dbf7eb22-d9a5-4a2d-9977-bf1441c5f8e2")
		}
	}
	m.OrganizationID = a.OrganizationID
	m.ApprovedBy = a.UserID
	return s.repo.MapGitHub(ctx, m)
}
func (s *GitHubService) Mappings(ctx context.Context, org int64) ([]GitHubMapping, error) {
	return s.repo.GitHubMappings(ctx, org)
}
func (s *GitHubService) Evidence(ctx context.Context, org int64) ([]GitHubEvidence, error) {
	return s.repo.GitHubEvidence(ctx, org)
}

var reporterNamespaceShape = regexp.MustCompile(`^(user:[1-9][0-9]*|key:[0-9a-f-]{36})$`)
var repositoryShape = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var revertShape = regexp.MustCompile(`(?mi)^This reverts commit ([a-f0-9]{40})\.?$`)
var runMarker = regexp.MustCompile(`(?mi)(?:^Tokamak-Run: +|<!-- +tokamak-run: +)([a-f0-9-]{36})`)

func GitHubRunIDs(metadata string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, m := range runMarker.FindAllStringSubmatch(metadata, 101) {
		if id, err := uuid.Parse(m[1]); err == nil && !seen[id.String()] {
			out = append(out, id.String())
			seen[id.String()] = true
		}
	}
	return out
}
func (s *GitHubService) Receive(ctx context.Context, event, delivery, signature string, body []byte) error {
	if len(s.secret) < 32 || len(body) > 2<<20 {
		return validation(ctx, "GitHub webhook unavailable or too large", "4f77aebc-277a-4ee0-99ba-e0ef442ea480")
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(body)
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil || !strings.HasPrefix(signature, "sha256=") || !hmac.Equal(got, mac.Sum(nil)) {
		return validation(ctx, "invalid GitHub signature", "a3cb2782-e5d9-4773-bd28-4b35768ed127")
	}
	if _, err := uuid.Parse(delivery); err != nil {
		return validation(ctx, "invalid delivery id", "3c0ff6ee-b71a-4582-a514-2a1a90862f57")
	}
	var p struct {
		Action       string
		Number       int64
		Installation struct{ ID int64 }
		Repository   struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		}
		PullRequest struct{ Number int64 } `json:"pull_request"`
		Ref         string
		Commits     []struct{ Message string }
		CheckSuite  struct {
			PullRequests []struct{ Number int64 } `json:"pull_requests"`
		} `json:"check_suite"`
		WorkflowRun struct {
			PullRequests []struct{ Number int64 } `json:"pull_requests"`
		} `json:"workflow_run"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return validation(ctx, "invalid webhook JSON", "e1422786-ad34-4b44-900b-966a239e7ce3")
	}
	n := GitHubNotice{DeliveryID: delivery, Digest: fmt.Sprintf("%x", sha256.Sum256(body)), InstallationID: p.Installation.ID, Repository: p.Repository.FullName}
	switch event {
	case "installation":
		n.Deleted = p.Action == "deleted" || p.Action == "suspend"
		if !n.Deleted {
			return nil
		}
	case "pull_request", "pull_request_review":
		if p.Number == 0 {
			p.Number = p.PullRequest.Number
		}
		if p.Number > 0 {
			n.PRs = []int64{p.Number}
		}
	case "check_suite":
		for _, pr := range p.CheckSuite.PullRequests {
			n.PRs = append(n.PRs, pr.Number)
		}
	case "workflow_run":
		for _, pr := range p.WorkflowRun.PullRequests {
			n.PRs = append(n.PRs, pr.Number)
		}
	case "push":
		if p.Ref != "refs/heads/"+p.Repository.DefaultBranch {
			return nil
		}
		for _, c := range p.Commits {
			for _, m := range revertShape.FindAllStringSubmatch(c.Message, 100) {
				n.Reverts = append(n.Reverts, m[1])
			}
		}
	default:
		return nil
	}
	if !n.Deleted && (!repositoryShape.MatchString(n.Repository) || len(n.Repository) > 256) {
		return validation(ctx, "invalid repository", "a29bf907-6db1-4d16-974b-c8d95369d801")
	}
	if !n.Deleted && s.approved[n.InstallationID] <= 0 {
		return nil
	}
	return s.repo.NoticeGitHub(ctx, n)
}
func GitHubAcceptance(p GitHubSnapshot, reverted bool, now time.Time) string {
	if reverted {
		return "reverted"
	}
	if p.State == "closed" && p.MergedAt == nil {
		return "rejected"
	}
	if p.MergedAt != nil && p.CIGreen && !now.Before(p.MergedAt.Add(14*24*time.Hour)) {
		return "accepted"
	}
	return "pending"
}
func (s *GitHubService) Reconcile(ctx context.Context) error {
	jobs, err := s.repo.GitHubJobs(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		m, err := s.repo.GitHubMapping(ctx, j.InstallationID)
		if err != nil {
			continue
		}
		if s.approved[m.ID] != m.OrganizationID {
			continue
		}
		p, err := s.client.Snapshot(ctx, m, j)
		var id int64
		if err == nil {
			var check GitHubCheck
			check, err = s.repo.SaveGitHub(ctx, j, p, s.now())
			if err == nil && check.Summary != "" {
				id, err = s.client.Check(ctx, m, j, check)
			}
		}
		if finish := s.repo.FinishGitHub(ctx, j, id, err); finish != nil {
			return finish
		}
	}
	return nil
}
