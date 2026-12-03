package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	madmin "github.com/minio/madmin-go/v3"
)

const (
	iamSnapshotPath = stateDir + "/iam.zip"
	iamLockPath     = stateDir + "/iam.lock"
	iamDirtyPath    = stateDir + "/iam-dirty"
	iamRestorePath  = siloDataDir + "/.niche-iam-restore"
)

func prepareIAMRestore() (bool, error) {
	pending, err := pathExists(iamRestorePath)
	if err != nil {
		return false, err
	}
	if !pending {
		entries, readErr := os.ReadDir(siloDataDir)
		if readErr != nil {
			return false, fmt.Errorf("inspect Silo data directory: %w", readErr)
		}
		if len(entries) != 0 {
			return false, nil
		}
	}

	dirty, err := pathExists(iamDirtyPath)
	if err != nil {
		return false, err
	}
	if dirty {
		return false, errors.New("IAM snapshot may be stale; restart niche with the original Silo data before backing up state")
	}
	found, err := pathExists(iamSnapshotPath)
	if err != nil {
		return false, err
	}
	if !found {
		if pending {
			return false, errors.New("pending IAM restore is missing its snapshot")
		}
		return false, nil
	}
	// Record the restore before Silo writes anything so an interrupted import can be retried.
	return true, writeIAMMarker(iamRestorePath)
}

func importIAMSnapshot(ctx context.Context, admin *madmin.AdminClient) error {
	file, err := os.Open(iamSnapshotPath)
	if err != nil {
		return fmt.Errorf("open IAM snapshot: %w", err)
	}
	defer func() { _ = file.Close() }()
	result, err := admin.ImportIAMV2(ctx, file)
	if err != nil {
		return fmt.Errorf("import IAM snapshot: %w", err)
	}
	skipped, failed := result.Skipped, result.Failed
	if len(skipped.Policies)+len(skipped.Users)+len(skipped.Groups)+len(skipped.ServiceAccounts)+
		len(skipped.UserPolicies)+len(skipped.GroupPolicies)+len(skipped.STSPolicies)+
		len(failed.Policies)+len(failed.Users)+len(failed.Groups)+len(failed.ServiceAccounts)+
		len(failed.UserPolicies)+len(failed.GroupPolicies)+len(failed.STSPolicies) != 0 {
		return errors.New("import IAM snapshot: Silo skipped or failed to restore IAM entries")
	}
	return nil
}

func saveIAMSnapshot(ctx context.Context, admin *madmin.AdminClient) error {
	if err := exportIAMSnapshot(ctx, admin); err != nil {
		return fmt.Errorf("save IAM snapshot: %w", err)
	}
	return removeIAMMarker(iamDirtyPath)
}

func exportIAMSnapshot(ctx context.Context, admin *madmin.AdminClient) error {
	body, err := admin.ExportIAM(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	file, err := os.CreateTemp(stateDir, ".iam-*") // 0600: the archive contains secrets.
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	if _, err := io.Copy(file, body); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), iamSnapshotPath); err != nil {
		return err
	}
	return syncIAMDirectory(stateDir)
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func writeIAMMarker(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	if err := errors.Join(syncErr, file.Close()); err != nil {
		return err
	}
	return syncIAMDirectory(filepath.Dir(path))
}

func removeIAMMarker(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncIAMDirectory(filepath.Dir(path))
}

func syncIAMDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
