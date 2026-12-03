package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	madmin "github.com/minio/madmin-go/v3"
)

func writerCommand(ctx context.Context, args []string) error {
	const usage = "niche writer list | create <access-key> | revoke <access-key>"
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println("Usage:", usage)
		return nil
	}
	var command, key string
	switch {
	case len(args) == 1 && args[0] == "list":
		command = args[0]
	case len(args) == 2 && (args[0] == "create" || args[0] == "revoke") && args[1] != "":
		command, key = args[0], args[1]
	default:
		return fmt.Errorf("usage: %s", usage)
	}

	if !cacheReady(ctx) {
		return errors.New("cache is not ready")
	}
	password, err := loadPassword(writerPasswordEnv, defaultWriterFile, false)
	if err != nil {
		return err
	}
	// Silo enforces ownership at the admin API boundary; this client never has root credentials.
	admin, err := adminClient(writerUser, password)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if command == "list" {
		accounts, listErr := admin.ListServiceAccounts(ctx, writerUser)
		if listErr != nil {
			return fmt.Errorf("list writer keys: %w", listErr)
		}
		keys := make([]string, 0, len(accounts.Accounts))
		for _, account := range accounts.Accounts {
			keys = append(keys, account.AccessKey)
		}
		slices.Sort(keys)
		return json.NewEncoder(os.Stdout).Encode(keys)
	}

	// Serialize the mutation and snapshot across concurrent CLI processes.
	lock, err := lockPath(iamLockPath, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	rootPassword, err := loadPassword(rootPasswordEnv, defaultRootFile, false)
	if err != nil {
		return err
	}
	root, err := adminClient(rootUser, rootPassword)
	if err != nil {
		return err
	}
	if markerErr := writeIAMMarker(iamDirtyPath); markerErr != nil {
		return fmt.Errorf("mark IAM snapshot as stale: %w", markerErr)
	}

	var credentials madmin.Credentials
	if command == "create" {
		credentials, err = admin.AddServiceAccount(ctx, madmin.AddServiceAccountReq{
			TargetUser: writerUser,
			AccessKey:  key,
			SecretKey:  rand.Text(),
			Policy:     json.RawMessage(writerPolicyDocument),
		})
	} else {
		err = admin.DeleteServiceAccount(ctx, key)
	}
	// A failed request can still have changed Silo, so refresh the snapshot either way.
	if snapshotErr := saveIAMSnapshot(ctx, root); snapshotErr != nil {
		return errors.Join(err, fmt.Errorf("%s writer key %q may have changed Silo; check writer list: %w", command, key, snapshotErr))
	}
	if err != nil {
		return fmt.Errorf("%s writer key %q: %w", command, key, err)
	}
	if command == "revoke" {
		return nil
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}{credentials.AccessKey, credentials.SecretKey})
}
