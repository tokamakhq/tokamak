package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws"
)

var errArchiveStorageDisabled = errors.New("archive storage is not configured; set ARCHIVE_S3_* to enable archival")

// ArchiveS3Config holds configuration for the archive S3 storage.
type ArchiveS3Config struct {
	Endpoint     string
	Region       string
	Bucket       string
	AccessKeyID  string
	SecretKey    string
	UsePathStyle bool
	PresignTTL   time.Duration
}

// ArchiveS3Storage handles uploads and downloads to S3 for request/response archival.
type ArchiveS3Storage struct {
	bucket     string
	client     *s3.Client
	presigner  *s3.PresignClient
	presignTTL time.Duration
	log        zerolog.Logger
	disabled   bool
}

// NewArchiveS3Storage creates a new S3 storage for archival payloads.
func NewArchiveS3Storage(ctx context.Context, cfg *ArchiveS3Config, log zerolog.Logger) (*ArchiveS3Storage, error) {
	logger := log.With().Str("component", "archive-s3-storage").Logger()
	storage := &ArchiveS3Storage{
		bucket:     strings.TrimSpace(cfg.Bucket),
		presignTTL: cfg.PresignTTL,
		log:        logger,
	}

	if storage.presignTTL <= 0 {
		storage.presignTTL = time.Hour
	}

	accessKey := strings.TrimSpace(cfg.AccessKeyID)
	secretKey := strings.TrimSpace(cfg.SecretKey)
	if storage.bucket == "" || accessKey == "" || secretKey == "" {
		logger.Warn().Msg("ARCHIVE_S3_BUCKET or credentials are not set; archival uploads will be disabled")
		storage.disabled = true
		return storage, nil
	}

	//nolint:staticcheck // legacy endpoint resolver kept: BaseEndpoint would change custom-endpoint signing and routing for S3-compatible stores
	resolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
		if cfg.Endpoint != "" {
			return aws.Endpoint{
				URL:           cfg.Endpoint,
				PartitionID:   "aws",
				SigningRegion: cfg.Region,
			}, nil
		}
		return aws.Endpoint{}, &aws.EndpointNotFoundError{}
	})

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
		awsconfig.WithEndpointResolverWithOptions(resolver), //nolint:staticcheck // pairs with the legacy resolver above
	)
	if err != nil {
		return nil, fmt.Errorf("load aws config for archive storage: %w", err)
	}
	// Trace S3 calls via the AWS SDK middleware (keeps the SDK's own tuned
	// HTTP client). No-op tracer when OTEL is off.
	otelaws.AppendMiddlewares(&awsCfg.APIOptions)

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.UsePathStyle
	})

	storage.client = client
	storage.presigner = s3.NewPresignClient(client)
	return storage, nil
}

// Upload uploads a payload to S3.
func (s *ArchiveS3Storage) Upload(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if s.disabled {
		return errArchiveStorageDisabled
	}
	input := &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(key),
		Body:        body,
		ContentType: aws.String(contentType),
	}
	if _, err := s.client.PutObject(ctx, input); err != nil {
		return err
	}
	return nil
}

// Download retrieves a payload from S3.
func (s *ArchiveS3Storage) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	if s.disabled {
		return nil, errArchiveStorageDisabled
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, err
	}
	return out.Body, nil
}

// GeneratePresignedURL creates a pre-signed GET URL for an S3 object.
func (s *ArchiveS3Storage) GeneratePresignedURL(ctx context.Context, key string) (string, error) {
	if s.disabled {
		return "", errArchiveStorageDisabled
	}
	req, err := s.presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(s.presignTTL))
	if err != nil {
		return "", fmt.Errorf("presign archive URL: %w", err)
	}
	return req.URL, nil
}
