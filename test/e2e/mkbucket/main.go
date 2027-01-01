// Command mkbucket creates the bucket and the container that the e2e tests
// use, unless they exist. It waits for the storage to come up.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func main() {
	endpoint := flag.String("s3-endpoint", "", "create -s3-bucket there, with the credentials in AWS_*")
	bucket := flag.String("s3-bucket", "hakoniwa", "")
	containerURL := flag.String("azure-container-url", "", "create this container, with the credentials in AZURE_ACCOUNT_*")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var errs []error
	if *endpoint != "" {
		errs = append(errs, retry(ctx, func() error { return createBucket(ctx, *endpoint, *bucket) }))
	}
	if *containerURL != "" {
		errs = append(errs, retry(ctx, func() error { return createContainer(ctx, *containerURL) }))
	}
	if err := errors.Join(errs...); err != nil {
		fmt.Fprintln(os.Stderr, "mkbucket:", err)
		os.Exit(1) //nolint:gocritic // nothing is left to cancel
	}
}

func retry(ctx context.Context, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func createBucket(ctx context.Context, endpoint, bucket string) error {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	if err != nil {
		return err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket})
	if _, ok := errors.AsType[*types.BucketAlreadyOwnedByYou](err); ok {
		return nil
	}
	return err
}

func createContainer(ctx context.Context, url string) error {
	credential, err := container.NewSharedKeyCredential(os.Getenv("AZURE_ACCOUNT_NAME"), os.Getenv("AZURE_ACCOUNT_KEY"))
	if err != nil {
		return err
	}
	client, err := container.NewClientWithSharedKeyCredential(url, credential, nil)
	if err != nil {
		return err
	}
	if _, err = client.Create(ctx, nil); bloberror.HasCode(err, bloberror.ContainerAlreadyExists) {
		return nil
	}
	return err
}
