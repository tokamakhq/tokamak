package notificationwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

var ErrUnavailable = errors.New("webhooks are not configured")
var ErrInvalid = errors.New("invalid webhook configuration")

type Settings struct {
	OrganizationID uint   `json:"organization_id"`
	URL            string `json:"url"`
	Enabled        bool   `json:"enabled"`
	Configured     bool   `json:"configured"`
	Revision       string `json:"revision,omitempty"`
	Ciphertext     string `json:"-"`
	KeyID          string `json:"-"`
}

type Input struct {
	URL     string `json:"url"`
	Secret  string `json:"secret"`
	Enabled bool   `json:"enabled"`
}

type Job struct {
	ID       int64
	Attempts int
	Lease    time.Time
	Settings Settings
	Revision string
	Payload  json.RawMessage
}

type Repository interface {
	Get(context.Context, uint) (Settings, error)
	Save(context.Context, Settings) error
	Claim(context.Context, time.Time) ([]Job, error)
	Finish(context.Context, Job, string, string, time.Time) error
	ListForRekey(context.Context, string) ([]Settings, error)
	Rekey(context.Context, Settings, string, string) error
}

type Cipher interface {
	CurrentKeyID() string
	Encrypt(string, string) (string, string, error)
	Decrypt(string, string, string) (string, error)
}

type Sender interface {
	Validate(string) error
	Send(context.Context, string, string, string, []byte, time.Time) error
}

type Service struct {
	repo   Repository
	cipher Cipher
	sender Sender
}

func New(repo Repository, cipher Cipher, sender Sender) *Service {
	return &Service{repo: repo, cipher: cipher, sender: sender}
}

func (service *Service) Get(ctx context.Context, orgID uint) (Settings, error) {
	if service == nil {
		return Settings{}, ErrUnavailable
	}
	return service.repo.Get(ctx, orgID)
}

func (service *Service) Save(ctx context.Context, orgID uint, input Input) (Settings, error) {
	if service == nil {
		return Settings{}, ErrUnavailable
	}
	if orgID == 0 || service.sender.Validate(input.URL) != nil || len(input.Secret) < 32 || len(input.Secret) > 256 {
		return Settings{}, ErrInvalid
	}
	settings := Settings{OrganizationID: orgID, URL: input.URL, Enabled: input.Enabled, Configured: true, Revision: uuid.NewString()}
	ciphertext, keyID, err := service.cipher.Encrypt(input.Secret, aad(settings))
	if err != nil {
		return Settings{}, errors.New("webhook secret encryption failed")
	}
	settings.Ciphertext, settings.KeyID = ciphertext, keyID
	if err := service.repo.Save(ctx, settings); err != nil {
		return Settings{}, err
	}
	return settings, nil
}

func aad(settings Settings) string {
	return fmt.Sprintf("notification-webhook:%d:%s", settings.OrganizationID, settings.Revision)
}

func (service *Service) DispatchOnce(ctx context.Context) (int, error) {
	if service == nil {
		return 0, nil
	}
	jobs, err := service.repo.Claim(ctx, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	for _, job := range jobs {
		status, detail := "sent", ""
		if !job.Settings.Enabled || job.Settings.Revision != job.Revision {
			status, detail = "skipped", "endpoint disabled or replaced"
		} else {
			secret, err := service.cipher.Decrypt(job.Settings.KeyID, job.Settings.Ciphertext, aad(job.Settings))
			if err != nil {
				status, detail = "failed", "webhook secret unavailable"
			} else if err := service.sender.Send(ctx, job.Settings.URL, secret, fmt.Sprintf("tokamak-webhook-%d", job.ID), job.Payload, time.Now().UTC()); err != nil {
				status, detail = "failed", "webhook delivery failed"
			}
		}
		if err := service.repo.Finish(ctx, job, status, detail, time.Now().UTC()); err != nil {
			return 0, err
		}
	}
	return len(jobs), nil
}

func (service *Service) Rekey(ctx context.Context) error {
	if service == nil {
		return nil
	}
	rows, err := service.repo.ListForRekey(ctx, service.cipher.CurrentKeyID())
	if err != nil {
		return err
	}
	var failures error
	for _, row := range rows {
		secret, err := service.cipher.Decrypt(row.KeyID, row.Ciphertext, aad(row))
		if err != nil {
			failures = errors.Join(failures, errors.New("webhook secret cannot be rekeyed"))
			continue
		}
		ciphertext, keyID, err := service.cipher.Encrypt(secret, aad(row))
		if err != nil {
			failures = errors.Join(failures, errors.New("webhook rekey encryption failed"))
			continue
		}
		failures = errors.Join(failures, service.repo.Rekey(ctx, row, ciphertext, keyID))
	}
	return failures
}
