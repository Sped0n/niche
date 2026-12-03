package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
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
	publicAddress     = ":9000"
	publicEndpoint    = "127.0.0.1" + publicAddress
	siloEndpoint      = "127.0.0.1:9001"
	siloDataDir       = "/data/silo"
	stateDir          = "/data/.niche"
	defaultRootFile   = stateDir + "/root-password"
	defaultWriterFile = stateDir + "/writer-password"
	rootPasswordEnv   = "NICHE_ROOT_PASSWORD"
	writerPasswordEnv = "NICHE_WRITER_PASSWORD"
	rootUser          = "minio"
	writerUser        = "writer"
	startupTimeout    = time.Minute
	shutdownTimeout   = 8 * time.Second
)

func serve(ctx context.Context) error {
	gcMaxBytes, err := readGCMaxBytes()
	if err != nil {
		return err
	}
	trustedKey, err := parseTrustedPublicKey(os.Getenv("NICHE_TRUSTED_PUBLIC_KEY"))
	if err != nil {
		return err
	}
	if mkdirErr := os.MkdirAll(stateDir, 0o700); mkdirErr != nil {
		return fmt.Errorf("create state directory: %w", mkdirErr)
	}
	stateLock, err := lockPath(filepath.Join(stateDir, "serve.lock"), os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer func() { _ = stateLock.Close() }()
	if mkdirErr := os.MkdirAll(siloDataDir, 0o700); mkdirErr != nil {
		return fmt.Errorf("create Silo data directory: %w", mkdirErr)
	}
	// Separate mounts can otherwise let two instances share a cache with different state.
	cacheLock, err := lockPath(siloDataDir, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { _ = cacheLock.Close() }()
	if removeErr := os.Remove(gcReportPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("clear GC report: %w", removeErr)
	}

	priority := 40
	if value := os.Getenv("NICHE_CACHE_PRIORITY"); value != "" {
		parsed, parseErr := strconv.Atoi(value)
		if parseErr != nil || parsed < 0 {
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
	restoreIAM, err := prepareIAMRestore()
	if err != nil {
		return err
	}

	serverContext, stopServer := context.WithCancelCause(ctx)
	server := exec.CommandContext(serverContext, "silo", "server", "--address", siloEndpoint, "--console-address", "127.0.0.1:9002", siloDataDir)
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
		err = initializeCache(startupContext, rootPassword, writerPassword, priority, restoreIAM)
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
	var gc *cacheGC
	if gcMaxBytes > 0 {
		client, clientErr := s3Client(rootUser, rootPassword)
		if clientErr != nil {
			return clientErr
		}
		checkContext, cancelCheck := context.WithTimeout(serverContext, 10*time.Second)
		versioning, versioningErr := client.GetBucketVersioning(checkContext, bucket)
		cancelCheck()
		if versioningErr != nil {
			return fmt.Errorf("check bucket versioning for GC: %w", versioningErr)
		}
		if versioning.Status != "" {
			return errors.New("cache GC requires an unversioned bucket")
		}
		gc = &cacheGC{client: client, maxBytes: gcMaxBytes}
	}
	listener, err := net.Listen("tcp", publicAddress)
	if err != nil {
		return fmt.Errorf("listen for cache clients: %w", err)
	}
	frontend := &http.Server{
		Handler:           newCacheProxy(serverContext, gc, trustedKey),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return serverContext },
	}
	go func() {
		if serveErr := frontend.Serve(listener); !errors.Is(serveErr, http.ErrServerClosed) {
			stopServer(fmt.Errorf("serve cache proxy: %w", serveErr))
		}
	}()
	if gc != nil {
		gcStopped := make(chan struct{})
		go func() {
			defer close(gcStopped)
			gc.run(serverContext)
		}()
		defer func() { <-gcStopped }()
	}
	fmt.Println("niche: cache ready")
	<-serverContext.Done()
	_ = frontend.Close()
	if ctx.Err() != nil {
		return nil
	}
	return context.Cause(serverContext)
}

func lockPath(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock path %s: %w", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return file, nil
}

func waitForSilo(ctx context.Context) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for !siloReady(ctx, siloEndpoint) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Silo readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	return nil
}

func siloReady(ctx context.Context, endpoint string) bool {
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
	return siloReady(ctx, publicEndpoint)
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
