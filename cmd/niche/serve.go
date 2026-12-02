package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	endpoint          = "127.0.0.1:9000"
	siloDataDir       = "/data/silo"
	stateDir          = "/data/.niche"
	defaultRootFile   = stateDir + "/root-password"
	defaultWriterFile = stateDir + "/writer-password"
	rootPasswordEnv   = "NICHE_ROOT_PASSWORD"
	writerPasswordEnv = "NICHE_WRITER_PASSWORD"
	readyFile         = "/run/niche/ready"
	rootUser          = "minio"
	writerUser        = "writer"
	startupTimeout    = time.Minute
	shutdownTimeout   = 8 * time.Second
)

func serve(ctx context.Context) error {
	if err := os.Remove(readyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear readiness: %w", err)
	}
	defer func() { _ = os.Remove(readyFile) }()

	priority := 40
	if value := os.Getenv("NICHE_CACHE_PRIORITY"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return errors.New("NICHE_CACHE_PRIORITY must be a non-negative integer")
		}
		priority = parsed
	}
	rootPassword, err := loadPassword(rootPasswordEnv, defaultRootFile, true)
	if err != nil {
		return err
	}
	writerPassword, err := loadPassword(writerPasswordEnv, defaultWriterFile, true)
	if err != nil {
		return err
	}
	if mkdirErr := os.MkdirAll(siloDataDir, 0o700); mkdirErr != nil {
		return fmt.Errorf("create Silo data directory: %w", mkdirErr)
	}

	serverContext, stopServer := context.WithCancelCause(ctx)
	server := exec.CommandContext(serverContext, "silo", "server", "--address", ":9000", siloDataDir)
	// Silo needs the root password, but not niche's original password variables.
	serverEnv := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, rootPasswordEnv+"=") || strings.HasPrefix(entry, writerPasswordEnv+"=")
	})
	server.Env = append(serverEnv,
		"MINIO_ROOT_USER="+rootUser,
		"MINIO_ROOT_PASSWORD="+rootPassword,
		"MINIO_BROWSER=off",
	)
	server.Stdout = os.Stdout
	server.Stderr = os.Stderr
	server.Cancel = func() error { return server.Process.Signal(syscall.SIGTERM) }
	server.WaitDelay = shutdownTimeout
	if startErr := server.Start(); startErr != nil {
		stopServer(nil)
		return fmt.Errorf("start Silo: %w", startErr)
	}
	stopped := make(chan struct{})
	go func() {
		if waitErr := server.Wait(); waitErr != nil {
			stopServer(fmt.Errorf("silo exited: %w", waitErr))
		} else {
			stopServer(errors.New("silo exited unexpectedly"))
		}
		close(stopped)
	}()
	defer func() {
		stopServer(nil)
		<-stopped
	}()

	startupContext, cancelStartup := context.WithTimeout(serverContext, startupTimeout)
	err = waitForSilo(startupContext)
	if err == nil {
		err = bootstrap(startupContext, rootPassword, writerPassword, priority)
	}
	cancelStartup()
	if ctx.Err() != nil {
		return nil
	}
	if cause := context.Cause(serverContext); cause != nil {
		return cause
	}
	if err != nil {
		return fmt.Errorf("bootstrap cache: %w", err)
	}
	if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
		return fmt.Errorf("mark cache ready: %w", err)
	}
	fmt.Println("niche: cache ready")
	<-stopped
	if ctx.Err() != nil {
		return nil
	}
	return context.Cause(serverContext)
}

func waitForSilo(ctx context.Context) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for !siloReady(ctx) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Silo readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	return nil
}

func siloReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint+"/minio/health/cluster", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func cacheReady(ctx context.Context) bool {
	_, err := os.Stat(readyFile)
	return err == nil && siloReady(ctx)
}

func loadPassword(envName, defaultPath string, generateIfMissing bool) (string, error) {
	password := os.Getenv(envName)
	fileEnvName := envName + "_FILE"
	path := os.Getenv(fileEnvName)
	switch {
	case password != "" && path != "":
		return "", fmt.Errorf("%s and %s are mutually exclusive", envName, fileEnvName)
	case password != "":
		return validatePassword(password, envName)
	case path != "":
		return readPassword(path)
	}
	password, err := readPassword(defaultPath)
	if !generateIfMissing || !errors.Is(err, os.ErrNotExist) {
		return password, err
	}
	return generatePassword(defaultPath)
}

func generatePassword(path string) (string, error) {
	if mkdirErr := os.MkdirAll(stateDir, 0o700); mkdirErr != nil {
		return "", fmt.Errorf("create state directory: %w", mkdirErr)
	}
	file, err := os.CreateTemp(stateDir, ".password-*")
	if err != nil {
		return "", fmt.Errorf("create password file: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	password := rand.Text() + rand.Text()
	_, writeErr := fmt.Fprintln(file, password)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return "", fmt.Errorf("save password: %w", err)
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("publish password file: %w", err)
	}
	return readPassword(path)
}

func readPassword(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(contents), "\n"), "\r")
	return validatePassword(password, filepath.Clean(path))
}

func validatePassword(password, source string) (string, error) {
	if len(password) < 8 || len(password) > 128 || strings.ContainsAny(password, "\x00\n\r") {
		return "", fmt.Errorf("%s must contain a single password of 8–128 bytes", source)
	}
	return password, nil
}
