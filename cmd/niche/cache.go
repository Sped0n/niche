package main

import (
	"context"
	"fmt"
	"strings"

	madmin "github.com/minio/madmin-go/v3"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	bucket       = "default"
	cacheInfoKey = "nix-cache-info"
	writerPolicy = "niche-writer"
	publicPolicy = `{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::` + bucket + `/*"}]
}`
	writerPolicyDocument = `{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": ["s3:GetBucketLocation", "s3:ListBucket", "s3:ListBucketMultipartUploads"], "Resource": "arn:aws:s3:::` + bucket + `"},
    {"Effect": "Allow", "Action": ["s3:AbortMultipartUpload", "s3:GetObject", "s3:ListMultipartUploadParts", "s3:PutObject"], "Resource": "arn:aws:s3:::` + bucket + `/*"}
  ]
}`
)

func s3Client(user, password string) (*minio.Client, error) {
	return minio.New(siloEndpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(user, password, ""),
		BucketLookup: minio.BucketLookupPath,
	})
}

func initializeCache(ctx context.Context, rootPassword, writerPassword string, priority int, restoreIAM bool) error {
	admin, err := adminClient(rootUser, rootPassword)
	if err != nil {
		return err
	}
	if restoreIAM {
		if importErr := importIAMSnapshot(ctx, admin); importErr != nil {
			return importErr
		}
	}
	client, err := s3Client(rootUser, rootPassword)
	if err != nil {
		return err
	}
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("check cache bucket: %w", err)
	}
	if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			return fmt.Errorf("create cache bucket: %w", err)
		}
	}
	info := fmt.Sprintf("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: %d\n", priority)
	if _, err := client.PutObject(ctx, bucket, cacheInfoKey, strings.NewReader(info), int64(len(info)), minio.PutObjectOptions{
		ContentType: "text/plain",
	}); err != nil {
		return fmt.Errorf("write %s: %w", cacheInfoKey, err)
	}
	if err := configureWriter(ctx, admin, writerPassword); err != nil {
		return err
	}
	if err := client.SetBucketPolicy(ctx, bucket, publicPolicy); err != nil {
		return fmt.Errorf("allow anonymous cache reads: %w", err)
	}
	if err := saveIAMSnapshot(ctx, admin); err != nil {
		return err
	}
	if restoreIAM {
		return removeIAMMarker(iamRestorePath)
	}
	return nil
}

func adminClient(user, password string) (*madmin.AdminClient, error) {
	return madmin.NewWithOptions(siloEndpoint, &madmin.Options{
		Creds: credentials.NewStaticV4(user, password, ""),
	})
}

func configureWriter(ctx context.Context, admin *madmin.AdminClient, writerPassword string) error {
	if _, lookupErr := admin.GetUserInfo(ctx, writerUser); lookupErr != nil {
		if madmin.ToErrorResponse(lookupErr).Code != "XMinioAdminNoSuchUser" {
			return fmt.Errorf("check writer account: %w", lookupErr)
		}
		if addErr := admin.AddUser(ctx, writerUser, writerPassword); addErr != nil {
			return fmt.Errorf("create writer account: %w", addErr)
		}
	}
	if policyErr := admin.AddCannedPolicy(ctx, writerPolicy, []byte(writerPolicyDocument)); policyErr != nil {
		return fmt.Errorf("save writer policy: %w", policyErr)
	}
	_, err := admin.AttachPolicy(ctx, madmin.PolicyAssociationReq{
		User: writerUser, Policies: []string{writerPolicy},
	})
	if err != nil && madmin.ToErrorResponse(err).Code != "XMinioAdminPolicyChangeAlreadyApplied" {
		return fmt.Errorf("attach writer policy: %w", err)
	}
	writer, err := s3Client(writerUser, writerPassword)
	if err != nil {
		return err
	}
	// HeadBucket requires the writer's bucket permission; public object reads don't grant it.
	exists, err := writer.BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("verify writer (existing passwords are not overwritten): %w", err)
	}
	if !exists {
		return fmt.Errorf("verify writer: cache bucket %q does not exist", bucket)
	}
	return nil
}

type objectUsage struct {
	objects int64
	bytes   int64
}

type bucketUsage struct {
	nars     objectUsage
	narinfos objectUsage
	other    objectUsage
}

func (usage bucketUsage) total() objectUsage {
	return objectUsage{
		objects: usage.nars.objects + usage.narinfos.objects + usage.other.objects,
		bytes:   usage.nars.bytes + usage.narinfos.bytes + usage.other.bytes,
	}
}

func cacheUsage(ctx context.Context, client *minio.Client) (bucketUsage, error) {
	var usage bucketUsage
	for object := range client.ListObjectsIter(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return bucketUsage{}, fmt.Errorf("scan cache usage: %w", object.Err)
		}
		category := &usage.other
		switch {
		case isNarInfoKey(object.Key):
			category = &usage.narinfos
		case narKeyPattern.MatchString(object.Key):
			category = &usage.nars
		}
		category.objects++
		category.bytes += object.Size
	}
	return usage, ctx.Err()
}
