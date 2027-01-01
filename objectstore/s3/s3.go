// Package s3 stores objects on S3-compatible storage. Store implements both
// hakoniwa.ObjectStore and objstate.Bucket.
package s3

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// Config locates the bucket. Credentials come from the default AWS chain
// (environment, shared config, workload identity).
type Config struct {
	Bucket string
	// Region defaults to what the AWS chain provides.
	Region string
	// Endpoint is the storage URL for S3-compatible services. Empty means AWS.
	Endpoint string
	// PresignEndpoint is the storage URL as seen by whoever uses presigned
	// URLs, if it differs from Endpoint.
	PresignEndpoint string
	// UsePathStyle puts the bucket in the path instead of the host name, as
	// most self-hosted services require.
	UsePathStyle bool
}

// Store is a bucket on S3-compatible storage.
type Store struct {
	client  *awss3.Client
	presign *awss3.PresignClient
	bucket  string
}

var (
	_ hakoniwa.ObjectStore = (*Store)(nil)
	_ objstate.Bucket      = (*Store)(nil)
)

// New returns a Store for cfg. It does not contact the storage.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket is required")
	}
	var loadOptions []func(*config.LoadOptions) error
	if cfg.Region != "" {
		loadOptions = append(loadOptions, config.WithRegion(cfg.Region))
	}
	awsConfig, err := config.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("s3: load configuration: %w", err)
	}
	newClient := func(endpoint string) *awss3.Client {
		return awss3.NewFromConfig(awsConfig, func(o *awss3.Options) {
			if endpoint != "" {
				o.BaseEndpoint = aws.String(endpoint)
			}
			o.UsePathStyle = cfg.UsePathStyle
			// The SDK otherwise adds a CRC32 of the (empty) body to presigned
			// uploads, and trailing checksums many compatible services reject.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		})
	}
	presignEndpoint := cfg.PresignEndpoint
	if presignEndpoint == "" {
		presignEndpoint = cfg.Endpoint
	}
	return &Store{
		client:  newClient(cfg.Endpoint),
		presign: awss3.NewPresignClient(newClient(presignEndpoint)),
		bucket:  cfg.Bucket,
	}, nil
}

// Create implements objstate.Bucket.
func (s *Store) Create(ctx context.Context, key string, body []byte) error {
	_, err := s.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         &key,
		Body:        bytes.NewReader(body),
		IfNoneMatch: aws.String("*"),
	})
	return wrap("create", key, err)
}

// Get implements objstate.Bucket.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &awss3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, wrap("get", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	return body, wrap("get", key, err)
}

// Head implements hakoniwa.ObjectStore.
func (s *Store) Head(ctx context.Context, key string) (*hakoniwa.ObjectInfo, error) {
	out, err := s.client.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket:       &s.bucket,
		Key:          &key,
		ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil {
		return nil, wrap("head", key, err)
	}
	info := &hakoniwa.ObjectInfo{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		LastModified: aws.ToTime(out.LastModified),
	}
	if out.ChecksumSHA256 != nil {
		info.SHA256, err = base64.StdEncoding.DecodeString(*out.ChecksumSHA256)
		if err != nil {
			return nil, fmt.Errorf("s3: head %s: decode checksum: %w", key, err)
		}
	}
	return info, nil
}

// List implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	var infos []hakoniwa.ObjectInfo
	pages := awss3.NewListObjectsV2Paginator(s.client, &awss3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, wrap("list", prefix, err)
		}
		for i := range page.Contents {
			o := &page.Contents[i]
			infos = append(infos, hakoniwa.ObjectInfo{
				Key:          aws.ToString(o.Key),
				Size:         aws.ToInt64(o.Size),
				LastModified: aws.ToTime(o.LastModified),
			})
		}
	}
	return infos, nil
}

// ListDirs implements objstate.Bucket.
func (s *Store) ListDirs(ctx context.Context, prefix string) ([]string, error) {
	var dirs []string
	pages := awss3.NewListObjectsV2Paginator(s.client, &awss3.ListObjectsV2Input{
		Bucket:    &s.bucket,
		Prefix:    &prefix,
		Delimiter: aws.String("/"),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, wrap("list", prefix, err)
		}
		for _, p := range page.CommonPrefixes {
			dirs = append(dirs, aws.ToString(p.Prefix))
		}
	}
	return dirs, nil
}

// Delete implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err = wrap("delete", key, err); errors.Is(err, hakoniwa.ErrNotFound) {
		return nil
	}
	return err
}

// PresignPut implements hakoniwa.ObjectStore. The checksum and the length are
// part of the signature, so the storage rejects any other content.
func (s *Store) PresignPut(ctx context.Context, key string, sha256 []byte, size int64, ttl time.Duration) (*hakoniwa.PresignedRequest, error) {
	// The signer leaves out a zero length, which would lift the restriction.
	if size <= 0 {
		return nil, fmt.Errorf("s3: presign put %s: size %d is not positive", key, size)
	}
	req, err := s.presign.PresignPutObject(ctx, &awss3.PutObjectInput{
		Bucket:         &s.bucket,
		Key:            &key,
		ContentLength:  &size,
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sha256)),
	}, awss3.WithPresignExpires(ttl))
	if err != nil {
		return nil, wrap("presign put", key, err)
	}
	headers := req.SignedHeader.Clone()
	headers.Del("Host")
	return &hakoniwa.PresignedRequest{URL: req.URL, SignedHeaders: headers}, nil
}

// PresignGet implements hakoniwa.ObjectStore.
func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s.presign.PresignGetObject(ctx, &awss3.GetObjectInput{Bucket: &s.bucket, Key: &key}, awss3.WithPresignExpires(ttl))
	if err != nil {
		return "", wrap("presign get", key, err)
	}
	return req.URL, nil
}

// wrap adds context to err and maps it to the hakoniwa sentinel errors.
func wrap(op, key string, err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		switch apiErr.ErrorCode() {
		// HEAD responses have no body, so the SDK reports a bare NotFound.
		case "NoSuchKey", "NotFound":
			err = errors.Join(hakoniwa.ErrNotFound, err)
		// 412 means the key exists; 409 means a concurrent conditional write
		// to the key was in progress.
		case "PreconditionFailed", "ConditionalRequestConflict":
			err = errors.Join(hakoniwa.ErrConflict, err)
		}
	}
	return fmt.Errorf("s3: %s %s: %w", op, key, err)
}
