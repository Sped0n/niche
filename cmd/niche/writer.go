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

	switch command {
	case "create":
		return createWriter(ctx, admin, key)
	case "revoke":
		if err := admin.DeleteServiceAccount(ctx, key); err != nil {
			return fmt.Errorf("revoke writer key %q: %w", key, err)
		}
	case "list":
		accounts, err := admin.ListServiceAccounts(ctx, writerUser)
		if err != nil {
			return fmt.Errorf("list writer keys: %w", err)
		}
		keys := make([]string, 0, len(accounts.Accounts))
		for _, account := range accounts.Accounts {
			keys = append(keys, account.AccessKey)
		}
		slices.Sort(keys)
		return json.NewEncoder(os.Stdout).Encode(keys)
	}
	return nil
}

func createWriter(ctx context.Context, admin *madmin.AdminClient, key string) error {
	credentials, err := admin.AddServiceAccount(ctx, madmin.AddServiceAccountReq{
		TargetUser: writerUser,
		AccessKey:  key,
		SecretKey:  rand.Text(),
		Policy:     json.RawMessage(writerPolicyDocument),
	})
	if err != nil {
		return fmt.Errorf("create writer key %q: %w", key, err)
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}{credentials.AccessKey, credentials.SecretKey})
}
