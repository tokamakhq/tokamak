package outcome

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"
)

type noticeRepo struct {
	GitHubRepository
	notices []GitHubNotice
}

func (r *noticeRepo) NoticeGitHub(_ context.Context, n GitHubNotice) error {
	r.notices = append(r.notices, n)
	return nil
}
func TestGitHubSignedNoticeAndMinimalMetadata(t *testing.T) {
	r := &noticeRepo{}
	secret := strings.Repeat("x", 32)
	s := NewGitHubService(r, nil, secret, map[int64]int64{9: 6})
	body := []byte(`{"installation":{"id":9},"repository":{"full_name":"acme/router"},"pull_request":{"number":7,"body":"private text is never stored"}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	sig := fmt.Sprintf("sha256=%x", mac.Sum(nil))
	id := "448a1b96-e742-4ffc-91fd-d9811333743f"
	if err := s.Receive(context.Background(), "pull_request_review", id, sig, body); err != nil {
		t.Fatal(err)
	}
	if len(r.notices) != 1 || len(r.notices[0].PRs) != 1 || r.notices[0].PRs[0] != 7 {
		t.Fatal(r.notices)
	}
	if err := s.Receive(context.Background(), "pull_request", id, sig, append(body, ' ')); err == nil {
		t.Fatal("tampered body accepted")
	}
	if len(r.notices) != 1 {
		t.Fatal("invalid signature reached storage")
	}
}
func TestGitHubAcceptanceRequiresSameHeadCIGreenAndObservation(t *testing.T) {
	now := time.Now()
	merged := now.Add(-14 * 24 * time.Hour)
	p := GitHubSnapshot{State: "closed", MergedAt: &merged, CIGreen: true}
	if GitHubAcceptance(p, false, now) != "accepted" || GitHubAcceptance(p, true, now) != "reverted" {
		t.Fatal("mature acceptance")
	}
	if GitHubAcceptance(p, false, now.Add(-time.Second)) != "pending" {
		t.Fatal("early acceptance")
	}
	p.CIGreen = false
	if GitHubAcceptance(p, false, now) != "pending" {
		t.Fatal("missing CI accepted")
	}
	p.MergedAt = nil
	if GitHubAcceptance(p, false, now) != "rejected" {
		t.Fatal("unmerged close")
	}
}
func TestGitHubRunMarkers(t *testing.T) {
	ids := GitHubRunIDs("<!-- tokamak-run: 448a1b96-e742-4ffc-91fd-d9811333743f -->\nTokamak-Run: 448a1b96-e742-4ffc-91fd-d9811333743f\n")
	if len(ids) != 1 {
		t.Fatal(ids)
	}
}
