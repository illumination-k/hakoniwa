// Package azureblob stores objects on Azure Blob Storage. Store implements
// both hakoniwa.ObjectStore and objstate.Bucket.
//
// Azure cannot bind a SHA-256 or a length to a shared-key SAS. Presigned
// uploads are therefore NOT restricted to the announced content: a holder of
// the URL can upload anything, once. Head never reports a SHA-256 for the same
// reason. What remains is that an upload never replaces a blob, that Head
// reveals a wrong size before the commit, and that the SHA-256 in the manifest
// reveals wrong content on restore.
package azureblob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/statestore/objstate"
)

// Config locates the container. Signing SAS URLs needs the account key.
type Config struct {
	// ContainerURL is like https://<account>.blob.core.windows.net/<container>.
	ContainerURL string
	AccountName  string
	AccountKey   string
}

// Store is a container on Azure Blob Storage.
type Store struct {
	container *container.Client
	// credential and containerName are for signing SAS URLs (see presign).
	credential    *sas.SharedKeyCredential
	containerName string
	// containerURL is cfg.ContainerURL without a trailing slash; presigned
	// URLs are built from it.
	containerURL string
}

var (
	_ hakoniwa.ObjectStore = (*Store)(nil)
	_ objstate.Bucket      = (*Store)(nil)
)

// New returns a Store for cfg. It does not contact the storage.
func New(cfg Config) (*Store, error) {
	credential, err := container.NewSharedKeyCredential(cfg.AccountName, cfg.AccountKey)
	if err != nil {
		return nil, fmt.Errorf("azureblob: credential: %w", err)
	}
	client, err := container.NewClientWithSharedKeyCredential(cfg.ContainerURL, credential, nil)
	if err != nil {
		return nil, fmt.Errorf("azureblob: client: %w", err)
	}
	name, err := containerName(cfg.ContainerURL, cfg.AccountName)
	if err != nil {
		return nil, err
	}
	return &Store{
		container:     client,
		credential:    credential,
		containerName: name,
		containerURL:  strings.TrimSuffix(cfg.ContainerURL, "/"),
	}, nil
}

// containerName extracts the container name from a container URL. Azure's own
// endpoints are host-style (https://<account>.blob.core.windows.net/<container>);
// emulators and compatible endpoints are path-style
// (http://<host>/<account>/<container>). The account name in the config says
// which form it is.
func containerName(containerURL, accountName string) (string, error) {
	parsed, err := url.Parse(containerURL)
	if err != nil {
		return "", fmt.Errorf("azureblob: container url: %w", err)
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	switch {
	case len(segments) >= 2 && segments[0] == accountName:
		return segments[1], nil
	case segments[0] != "":
		return segments[0], nil
	default:
		return "", fmt.Errorf("azureblob: container url %q has no container name", containerURL)
	}
}

// Create implements objstate.Bucket.
func (s *Store) Create(ctx context.Context, key string, body []byte) error {
	_, err := s.container.NewBlockBlobClient(key).Upload(ctx, streaming.NopCloser(bytes.NewReader(body)), &blockblob.UploadOptions{
		AccessConditions: &blob.AccessConditions{
			ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)},
		},
	})
	return wrap("create", key, err)
}

// Get implements objstate.Bucket.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.container.NewBlobClient(key).DownloadStream(ctx, nil)
	if err != nil {
		return nil, wrap("get", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	return body, wrap("get", key, err)
}

// Head implements hakoniwa.ObjectStore.
func (s *Store) Head(ctx context.Context, key string) (*hakoniwa.ObjectInfo, error) {
	out, err := s.container.NewBlobClient(key).GetProperties(ctx, nil)
	if err != nil {
		return nil, wrap("head", key, err)
	}
	return &hakoniwa.ObjectInfo{Key: key, Size: deref(out.ContentLength), LastModified: deref(out.LastModified)}, nil
}

// List implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) List(ctx context.Context, prefix string) ([]hakoniwa.ObjectInfo, error) {
	var infos []hakoniwa.ObjectInfo
	pages := s.container.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{Prefix: &prefix})
	for pages.More() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, wrap("list", prefix, err)
		}
		for _, item := range page.Segment.BlobItems {
			infos = append(infos, hakoniwa.ObjectInfo{
				Key:          deref(item.Name),
				Size:         deref(item.Properties.ContentLength),
				LastModified: deref(item.Properties.LastModified),
			})
		}
	}
	return infos, nil
}

// ListDirs implements objstate.Bucket.
func (s *Store) ListDirs(ctx context.Context, prefix string) ([]string, error) {
	var dirs []string
	pages := s.container.NewListBlobsHierarchyPager("/", &container.ListBlobsHierarchyOptions{Prefix: &prefix})
	for pages.More() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, wrap("list", prefix, err)
		}
		for _, p := range page.Segment.BlobPrefixes {
			dirs = append(dirs, deref(p.Name))
		}
	}
	return dirs, nil
}

// Delete implements hakoniwa.ObjectStore and objstate.Bucket.
func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.container.NewBlobClient(key).Delete(ctx, nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil
	}
	return wrap("delete", key, err)
}

// serviceVersion is sent with uploads. Without it, the version of the SAS
// decides how the service treats the request.
const serviceVersion = "2024-11-04"

// PresignPut implements hakoniwa.ObjectStore, except that the storage does not
// enforce the content (see the package comment). The SAS only permits creating
// the blob, so an upload cannot be replaced after it was checked with Head.
func (s *Store) PresignPut(_ context.Context, key string, _ []byte, size int64, ttl time.Duration) (*hakoniwa.PresignedRequest, error) {
	// Nothing enforces the size, but this is a mistake with any storage.
	if size <= 0 {
		return nil, fmt.Errorf("azureblob: presign put %s: size %d is not positive", key, size)
	}
	url, err := s.presign(key, sas.BlobPermissions{Create: true}, ttl)
	if err != nil {
		return nil, wrap("presign put", key, err)
	}
	headers := http.Header{}
	headers.Set("X-Ms-Blob-Type", "BlockBlob")
	headers.Set("X-Ms-Version", serviceVersion)
	return &hakoniwa.PresignedRequest{URL: url, SignedHeaders: headers}, nil
}

// PresignGet implements hakoniwa.ObjectStore.
func (s *Store) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	url, err := s.presign(key, sas.BlobPermissions{Read: true}, ttl)
	return url, wrap("presign get", key, err)
}

// presign signs a blob SAS from the configured names instead of letting the
// SDK parse them out of the blob URL (blob.Client.GetSASURL). That parse
// assumes a host-style URL: with a path-style container URL under a DNS name
// (an emulator in a cluster, say) it takes the first DNS label as the account
// name, and the resulting SAS names a resource the service never sees, so
// every upload is refused with AuthorizationFailure. The direct operations
// are not affected: they sign with the credential's account name.
func (s *Store) presign(key string, permissions sas.BlobPermissions, ttl time.Duration) (string, error) {
	values := sas.BlobSignatureValues{
		Version:       sas.Version,
		ContainerName: s.containerName,
		BlobName:      key,
		Permissions:   permissions.String(),
		ExpiryTime:    time.Now().Add(ttl).UTC(),
	}
	query, err := values.SignWithSharedKey(s.credential)
	if err != nil {
		return "", err
	}
	return s.containerURL + "/" + url.PathEscape(key) + "?" + query.Encode(), nil
}

// wrap adds context to err and maps it to the hakoniwa sentinel errors.
func wrap(op, key string, err error) error {
	switch {
	case err == nil:
		return nil
	case bloberror.HasCode(err, bloberror.BlobNotFound):
		err = errors.Join(hakoniwa.ErrNotFound, err)
	case bloberror.HasCode(err, bloberror.BlobAlreadyExists, bloberror.ConditionNotMet):
		err = errors.Join(hakoniwa.ErrConflict, err)
	}
	return fmt.Errorf("azureblob: %s %s: %w", op, key, err)
}

// deref returns the zero value for fields the service left out.
func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
